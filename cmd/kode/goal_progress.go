package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

const (
	goalSnapshotTimeout = 3 * time.Second
	maxGoalHashBytes    = 16 << 20
)

// everyRun matches the values that are others in each run of a check although nothing has
// changed: dates, wall-clock times, durations, PIDs, ephemeral ports, run counters,
// temp paths, addresses in memory and random names.
var everyRun = regexp.MustCompile(strings.Join([]string{
	`\d{4}[-/]\d\d[-/]\d\d(?:[T ]\d\d:\d\d(?::\d\d(?:[.,]\d+)?)?(?:Z|[+-]\d\d:?\d\d)?)?`,
	`\b\d{1,2}:\d\d:\d\d(?:[.,]\d+)?\b`,
	`\b\d{1,2}:\d\d[.,]\d+\b`,
	`(?:\d+h ?)?(?:\d+m(?:in)? ?)?\d+(?:\.\d+)? ?(?:[nuµμm]s|s|m|h|secs?|seconds?|mins?|minutes?|hours?|millis(?:econds?)?|msecs?|usecs?|nsecs?|microseconds?|nanoseconds?)\b`,
	`(?i:\b(?:pid|tid|uid|gid|port|seed|attempt|iteration|elapsed|duration|took|time)\s*[=:#]?\s*\d+(?:\.\d+)?\b)`,
	`(?i:\b(?:run|build|seq|req(?:uest)?|id)\s*[=:#]\s*\d+\b)`,
	`(?i:(?:\b(?:localhost|127\.0\.0\.1|0\.0\.0\.0)|\[::1\]):\d{2,5}\b)`,
	`(?i:(?:/tmp/|/var/folders/[^/\s]+/[^/\s]+/T/)[^/\s]*\d[^/\s]*)`,
	`(?i:\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f-]{22}\b)`,
	`(?i:\b0x[0-9a-f]+\b)`,
	`\d{9,}(?:\.\d+)?`,
	`(?i:\b[0-9a-f]{9,}\b)`,
}, "|"))

// clockHM strips HH:MM wall-clock times after full timestamps and durations have been
// stripped, preserving leading delimiters and leaving file:line:col untouched.
var clockHM = regexp.MustCompile(`(^|[\s\[(T])(?:[01]?\d|2[0-3]):[0-5]\d\b`)

func stripEveryRun(s string) string {
	return clockHM.ReplaceAllString(everyRun.ReplaceAllString(s, "~"), "${1}~")
}

type checkKind int

const (
	checkSame checkKind = iota
	checkNewNumber
	checkNewWords
)

// checkProgress sees whether a check that fails gets on, as "218 left" and then "205 left"
// does. It knows neither what its numbers count nor which way is the good one.
type checkProgress struct {
	// seen are the failures so far without their numbers, each with the lowest and the
	// highest number that stood in each place.
	seen map[[sha256.Size]byte][][2]float64
	last [sha256.Size]byte
	has  bool
}

// gotOn reports whether failure tells of anything new: other words than all before it, or a
// number that is lower or higher than ever in its place. One that only goes up and down is
// new less and less often, and so nothing keeps a goal at full speed for ever that gets
// nowhere.
func (p *checkProgress) gotOn(failure string) bool {
	kind, _ := p.judge(failure)
	return kind != checkSame
}

// judge classifies failure against all earlier failures seen by this goal, and reports
// whether its normalized words match the immediately preceding failure.
func (p *checkProgress) judge(failure string) (kind checkKind, sameLast bool) {
	type line struct{ words, text string }
	var lines []line
	for text := range strings.Lines(stripEveryRun(failure)) {
		lines = append(lines, line{anyNumber.ReplaceAllString(text, "0"), text})
	}
	// Tests that run side by side report in any order; breaking ties on text keeps
	// identical numbered lines in a deterministic order too.
	slices.SortStableFunc(lines, func(a, b line) int {
		return cmp.Or(cmp.Compare(a.words, b.words), cmp.Compare(a.text, b.text))
	})
	words := sha256.New()
	var numbers []float64
	for _, l := range lines {
		_, _ = words.Write([]byte(l.words))
		for _, digits := range anyNumber.FindAllString(l.text, -1) {
			n, _ := strconv.ParseFloat(digits, 64) // it is one
			numbers = append(numbers, n)
		}
	}
	key := [sha256.Size]byte(words.Sum(nil))
	sameLast = p.has && key == p.last
	p.last, p.has = key, true
	were, known := p.seen[key]
	if !known {
		if p.seen == nil {
			p.seen = map[[sha256.Size]byte][][2]float64{}
		}
		were = make([][2]float64, len(numbers))
		for i, n := range numbers {
			were[i] = [2]float64{n, n}
		}
		p.seen[key] = were
		return checkNewWords, false
	}
	isNew := false
	for i, n := range numbers {
		if i >= len(were) {
			break
		}
		isNew = isNew || n < were[i][0] || n > were[i][1]
		were[i] = [2]float64{min(n, were[i][0]), max(n, were[i][1])}
	}
	if isNew {
		return checkNewNumber, sameLast
	}
	return checkSame, sameLast
}

type fileState int

const (
	filesNone fileState = iota
	filesNew
	filesUnchanged
	filesReverted
)

// fileProgress tracks workspace file states visited during a goal so changing the same
// file back and forth is caught even when check output or read calls vary.
type fileProgress struct {
	seen  map[[sha256.Size]byte]bool
	last  [sha256.Size]byte
	has   bool
	paths map[string]bool // non-git fallback: paths touched by write tools in this goal
}

func (f *fileProgress) reset() {
	f.seen, f.last, f.has, f.paths = nil, [sha256.Size]byte{}, false, nil
}

// turnProgress tracks normalized tool activity of earlier goal turns so repeating or
// alternating turns without a check cannot run at full speed forever.
type turnProgress struct {
	seen map[[sha256.Size]byte]bool
}

func (t *turnProgress) reset() { t.seen = nil }

func (t *turnProgress) observe(history []llm.Message) (known, isNew bool) {
	if len(history) == 0 {
		return false, false
	}
	text, hasCalls := turnActivity("", history, func(s string) string {
		return anyNumber.ReplaceAllString(stripEveryRun(s), "0")
	})
	if !hasCalls {
		return false, false
	}
	sum := sha256.Sum256([]byte(text))
	if t.seen == nil {
		t.seen = map[[sha256.Size]byte]bool{}
	}
	isNew = !t.seen[sum]
	t.seen[sum] = true
	return true, isNew
}

// hasGitRepo reports whether dir holds a real git checkout (either a .git file of a
// worktree or a .git/HEAD file), skipping empty placeholder .git directories.
func hasGitRepo(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	if !info.IsDir() {
		return true
	}
	_, err = os.Lstat(filepath.Join(dir, ".git", "HEAD"))
	return err == nil
}

// seedFiles records the initial workspace digest before the next turn changes anything.
func (g *goalLoop) seedFiles(ctx context.Context) {
	if g.app == nil || g.app.WorkspaceRoot == nil {
		return
	}
	if !hasGitRepo(g.app.Workspace.WorktreeRoot) && len(g.files.paths) == 0 {
		return
	}
	sum := g.snapshotFiles(ctx)
	g.files.seen = map[[sha256.Size]byte]bool{sum: true}
	g.files.last, g.files.has = sum, true
}

func (g *goalLoop) measureFiles(ctx context.Context, history []llm.Message) fileState {
	if g.app == nil || g.app.WorkspaceRoot == nil {
		return filesNone
	}
	written := turnWritePaths(history, g.app.Workspace.WorktreeRoot)
	if len(written) > 0 {
		if g.files.paths == nil {
			g.files.paths = map[string]bool{}
		}
		for _, p := range written {
			g.files.paths[p] = true
		}
	}
	sum := g.snapshotFiles(ctx)
	wrote := len(written) > 0
	if !g.files.has {
		g.files.seen = map[[sha256.Size]byte]bool{sum: true}
		g.files.last, g.files.has = sum, true
		if wrote {
			return filesNew
		}
		return filesUnchanged
	}
	changed := sum != g.files.last
	isNew := !g.files.seen[sum]
	g.files.seen[sum] = true
	g.files.last = sum
	switch {
	case isNew:
		return filesNew
	case changed || wrote:
		return filesReverted
	default:
		return filesUnchanged
	}
}

func (g *goalLoop) snapshotFiles(ctx context.Context) [sha256.Size]byte {
	if hasGitRepo(g.app.Workspace.WorktreeRoot) {
		if sum, ok := g.gitWorkspaceHash(ctx); ok {
			return sum
		}
	}
	paths := slices.Sorted(maps.Keys(g.files.paths))
	return hashRootFiles(g.app.WorkspaceRoot, "", paths)
}

func (g *goalLoop) gitWorkspaceHash(ctx context.Context) ([sha256.Size]byte, bool) {
	cctx, cancel := context.WithTimeout(ctx, goalSnapshotTimeout)
	defer cancel()
	head, _ := g.app.runGit(cctx, "rev-parse", "--quiet", "--verify", "HEAD")
	res, err := g.app.rawGit(cctx, g.app.Workspace.WorktreeRoot, []string{
		"--literal-pathspecs", "status", gitPorcelain, "-z", "--untracked-files=all", ignoreSubmoduleFiles,
	}, nil)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	paths := parsePorcelainZPaths(string(res.Stdout))
	slices.Sort(paths)
	paths = slices.Compact(paths)
	return hashRootFiles(g.app.WorkspaceRoot, head, paths), true
}

func parsePorcelainZPaths(raw string) []string {
	var paths []string
	for entries := strings.Split(raw, "\x00"); len(entries) > 0; {
		entry := entries[0]
		entries = entries[1:]
		if len(entry) < 4 {
			continue
		}
		x, y, path := entry[0], entry[1], entry[3:]
		paths = append(paths, path)
		if (x == 'R' || x == 'C' || y == 'R' || y == 'C') && len(entries) > 0 {
			paths = append(paths, entries[0])
			entries = entries[1:]
		}
	}
	return paths
}

func hashRootFiles(root *os.Root, head string, paths []string) [sha256.Size]byte {
	h := sha256.New()
	_, _ = io.WriteString(h, "head:"+head+"\n")
	for _, rel := range paths {
		rel = filepath.ToSlash(filepath.Clean(rel))
		_, _ = io.WriteString(h, "path:"+rel+"\x00")
		f, err := root.Open(filepath.FromSlash(rel))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				_, _ = io.WriteString(h, "absent\x00")
			} else {
				_, _ = io.WriteString(h, "err\x00")
			}
			continue
		}
		info, statErr := f.Stat()
		switch {
		case statErr != nil:
			_, _ = io.WriteString(h, "err\x00")
		case info.IsDir():
			_, _ = io.WriteString(h, "dir\x00")
		default:
			_, _ = fmt.Fprintf(h, "file:%d:", info.Size())
			_, _ = io.CopyN(h, f, maxGoalHashBytes)
			_, _ = io.WriteString(h, "\x00")
		}
		_ = f.Close()
	}
	return [sha256.Size]byte(h.Sum(nil))
}

func turnWritePaths(history []llm.Message, worktreeRoot string) []string {
	at := len(history)
	for at > 0 && history[at-1].Role != llm.RoleUser {
		at--
	}
	var paths []string
	add := func(raw string) {
		if raw == "" {
			return
		}
		if filepath.IsAbs(raw) {
			if worktreeRoot == "" || !pathguard.LexicallyWithin(worktreeRoot, raw) {
				return
			}
			rel, err := filepath.Rel(worktreeRoot, raw)
			if err != nil {
				return
			}
			raw = rel
		}
		paths = append(paths, filepath.ToSlash(filepath.Clean(raw)))
	}
	for _, m := range history[at:] {
		for _, c := range m.ToolCalls {
			name, args := unwrapToolCall(c)
			switch name {
			case "edit_file", "write_file", "delete_file", "move_file", "notebook_edit", "lsp_edit":
				var in struct {
					Path    string `json:"path"`
					NewPath string `json:"new_path"`
				}
				if json.Unmarshal([]byte(args), &in) == nil {
					add(in.Path)
					add(in.NewPath)
				}
			}
		}
	}
	return paths
}

func unwrapToolCall(c llm.ToolCall) (name, args string) {
	if c.Name != "use_tool" {
		return c.Name, c.Arguments
	}
	var in struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal([]byte(c.Arguments), &in) == nil && in.Name != "" {
		return in.Name, string(in.Arguments)
	}
	return c.Name, c.Arguments
}

func stallReason(kind string, n int) string {
	switch kind {
	case "reverted":
		return fmt.Sprintf("the same files were changed back and forth in %d turns in a row", n)
	case "work":
		return fmt.Sprintf("the last %d turns saw nothing new", n)
	case "repeat":
		return fmt.Sprintf("the check repeated earlier failures in %d turns in a row", n)
	case "unchanged":
		return fmt.Sprintf("no files changed and the check failed with the same words in %d turns in a row", n)
	case "same":
		return fmt.Sprintf("the check failed in the same way after %d turns in a row", n)
	case "idle":
		return fmt.Sprintf("the model only answered and did nothing in %d turns in a row", n)
	default:
		return fmt.Sprintf("the goal made no new progress in %d turns in a row", n)
	}
}
