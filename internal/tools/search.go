package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const (
	maxGlobMatches      = 200
	maxGrepMatches      = 200
	maxGrepFileSize     = 4 << 20 // 4 MiB
	maxGrepLineDisplay  = 300
	grepBinarySniffSize = 4096
)

type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
}

type grepArgs struct {
	Pattern         string `json:"pattern"`
	Path            string `json:"path,omitempty"`
	Include         string `json:"include,omitempty"`
	CaseInsensitive bool   `json:"case_insensitive,omitempty"`
}

type globTool struct {
	state *sharedFSState
}

type grepTool struct {
	state *sharedFSState
}

func newGlobTool(st *sharedFSState) Tool { return &globTool{state: st} }
func newGrepTool(st *sharedFSState) Tool { return &grepTool{state: st} }

func (t *globTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "glob",
		Description: "Find regular files inside the workspace matching a glob pattern (supports **, *, ?).",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {
      "type": "string",
      "description": "Glob pattern such as '**/*.go' or 'internal/*/config*.go'."
    },
    "path": {
      "type": "string",
      "description": "Optional relative subdirectory within workspace to restrict the search."
    }
  },
  "required": ["pattern"]
}`),
	}
}

func (t *globTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a globArgs
	_ = json.Unmarshal(raw, &a)
	return RiskReadOnly, "glob " + strings.TrimSpace(a.Pattern)
}

func (t *globTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, argErr := decodeToolArgs[globArgs](raw, "glob")
	if argErr != nil {
		return *argErr, nil
	}
	pattern := normalizeSlashGlob(args.Pattern)
	if pattern == "" {
		return CallOutput{Content: "glob: pattern is required", IsError: true}, nil
	}

	startDir, pathErr := t.state.resolveSearchSubpath(args.Path)
	if pathErr != nil {
		return *pathErr, nil
	}

	files, walkFailure := t.state.listWorkspaceFiles(ctx, startDir, "glob")
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	if walkFailure != nil {
		return *walkFailure, nil
	}

	matches := make([]string, 0, min(len(files), maxGlobMatches))
	totalMatched := 0
	for _, relSlash := range files {
		if err := ctx.Err(); err != nil {
			return CallOutput{}, err
		}
		relToStart := relSlash
		if startDir != "." {
			prefix := filepath.ToSlash(startDir) + "/"
			relToStart = strings.TrimPrefix(relSlash, prefix)
		}
		if matchDoublestar(pattern, relToStart) || matchDoublestar(pattern, relSlash) {
			totalMatched++
			if len(matches) < maxGlobMatches {
				matches = append(matches, relSlash)
			}
		}
	}

	if totalMatched == 0 {
		return CallOutput{
			Content: "no files matched pattern " + args.Pattern,
			Summary: "0 files",
		}, nil
	}

	var b strings.Builder
	b.WriteString(strings.Join(matches, "\n"))
	if totalMatched > len(matches) {
		_, _ = fmt.Fprintf(&b, "\n... (%d more matching files omitted)", totalMatched-len(matches))
	}
	unit := "files"
	if totalMatched == 1 {
		unit = "file"
	}
	return CallOutput{
		Content: b.String(),
		Summary: fmt.Sprintf("%d %s", totalMatched, unit),
	}, nil
}

func (t *grepTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "grep",
		Description: "Search regular workspace files for lines matching a regular expression, strictly confined to *os.Root.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {
      "type": "string",
      "description": "Go/RE2 regular expression pattern to search for."
    },
    "path": {
      "type": "string",
      "description": "Optional relative file or directory within workspace."
    },
    "include": {
      "type": "string",
      "description": "Optional filename glob filter such as '*.go' or '**/*.ts'."
    },
    "case_insensitive": {
      "type": "boolean",
      "description": "Match case-insensitively when true."
    }
  },
  "required": ["pattern"]
}`),
	}
}

func (t *grepTool) Risk(raw json.RawMessage) (RiskLevel, string) {
	var a grepArgs
	_ = json.Unmarshal(raw, &a)
	return RiskReadOnly, "grep " + strings.TrimSpace(a.Pattern)
}

func (t *grepTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, argErr := decodeToolArgs[grepArgs](raw, "grep")
	if argErr != nil {
		return *argErr, nil
	}
	if args.Pattern == "" {
		return CallOutput{Content: "grep: pattern is required", IsError: true}, nil
	}

	re, reErr := compileGrepRegex(args.Pattern, args.CaseInsensitive)
	if reErr != nil {
		return *reErr, nil
	}

	subPath, pathErr := t.state.resolveSearchSubpath(args.Path)
	if pathErr != nil {
		return *pathErr, nil
	}

	info, statOut := statWorkspaceEntry(t.state.wsRoot, subPath)
	if statOut != nil {
		return *statOut, nil
	}

	var candidateFiles []string
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			candidateFiles = []string{filepath.ToSlash(subPath)}
		}
	} else {
		walked, walkFailure := t.state.listWorkspaceFiles(ctx, subPath, "grep")
		if err := ctx.Err(); err != nil {
			return CallOutput{}, err
		}
		if walkFailure != nil {
			return *walkFailure, nil
		}
		candidateFiles = walked
	}

	includeGlob := normalizeSlashGlob(args.Include)
	matches := make([]string, 0, 32)
	totalMatches := 0

	for _, relSlash := range candidateFiles {
		if err := ctx.Err(); err != nil {
			return CallOutput{}, err
		}
		if includeGlob != "" {
			if !matchDoublestar(includeGlob, relSlash) && !matchDoublestar(includeGlob, path.Base(relSlash)) {
				continue
			}
		}
		t.grepSingleFile(relSlash, re, &matches, &totalMatches)
	}

	if totalMatches == 0 {
		return CallOutput{
			Content: "no matches found for pattern " + args.Pattern,
			Summary: "0 matches",
		}, nil
	}

	var b strings.Builder
	b.WriteString(strings.Join(matches, "\n"))
	if totalMatches > len(matches) {
		_, _ = fmt.Fprintf(&b, "\n... (%d more matches omitted; narrow path or include filter)", totalMatches-len(matches))
	}
	return CallOutput{
		Content: b.String(),
		Summary: fmt.Sprintf("%d matches", totalMatches),
	}, nil
}

func (t *grepTool) grepSingleFile(relSlash string, re *regexp.Regexp, matches *[]string, totalMatches *int) {
	relOS := filepath.FromSlash(relSlash)
	f, err := t.state.wsRoot.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxGrepFileSize {
		return
	}

	data, err := io.ReadAll(io.LimitReader(f, maxGrepFileSize))
	if err != nil {
		return
	}
	sniff := data[:min(len(data), grepBinarySniffSize)]
	if bytes.IndexByte(sniff, 0) >= 0 {
		return
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), maxGrepFileSize+1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if re.MatchString(line) {
			*totalMatches++
			if len(*matches) < maxGrepMatches {
				display := line
				if len(display) > maxGrepLineDisplay {
					display = display[:maxGrepLineDisplay] + "..."
				}
				*matches = append(*matches, fmt.Sprintf("%s:%d:%s", relSlash, lineNo, display))
			}
		}
	}
}

func (s *sharedFSState) resolveSearchSubpath(raw string) (string, *CallOutput) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." {
		return ".", nil
	}
	if filepath.IsAbs(trimmed) {
		rel, ok := s.worktreeRel(trimmed)
		if !ok {
			return "", &CallOutput{
				Content: fmt.Sprintf("search path %s is outside workspace root", raw),
				IsError: true,
			}
		}
		trimmed = rel
	}

	cleaned := filepath.Clean(trimmed)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", &CallOutput{Content: fmt.Sprintf("search path %s escapes workspace root", raw), IsError: true}
	}
	if cleaned == "." {
		return cleaned, nil
	}
	loc, denied := s.checkReadable(cleaned)
	if denied != nil {
		return "", denied
	}
	if loc.InGitMetadata || hasGitComponent(cleaned) {
		return "", &CallOutput{Content: "searching .git metadata is blocked", IsError: true}
	}
	if !loc.InWorktree {
		return "", &CallOutput{Content: fmt.Sprintf("search path %s escapes workspace root", raw), IsError: true}
	}
	return cleaned, nil
}

func compileGrepRegex(pattern string, caseInsensitive bool) (*regexp.Regexp, *CallOutput) {
	expr := pattern
	if caseInsensitive && !strings.HasPrefix(expr, "(?i)") {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, &CallOutput{Content: "invalid grep regex: " + err.Error(), IsError: true}
	}
	return re, nil
}

func statWorkspaceEntry(root *os.Root, subPath string) (os.FileInfo, *CallOutput) {
	info, err := root.Stat(subPath)
	if err != nil {
		return nil, &CallOutput{Content: fmt.Sprintf("grep %s: %v", subPath, err), IsError: true}
	}
	return info, nil
}

func (s *sharedFSState) listWorkspaceFiles(ctx context.Context, startRel, toolName string) ([]string, *CallOutput) {
	files, err := s.walkWorkspaceFiles(ctx, startRel)
	if err != nil {
		return nil, &CallOutput{Content: toolName + ": " + err.Error(), IsError: true}
	}
	return files, nil
}

func (s *sharedFSState) walkWorkspaceFiles(ctx context.Context, startRel string) ([]string, error) {
	rootFS := s.wsRoot.FS()
	walkRoot := filepath.ToSlash(startRel)
	if walkRoot == "" {
		walkRoot = "."
	}

	var files []string
	err := fs.WalkDir(rootFS, walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return walkErr
		}
		if p == "." {
			return nil
		}
		// WalkDir does not descend into symlinked directories, so only a real
		// directory or a symlink can lead into ~/.kode or .git; plain files
		// inherit their directory's verdict.
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			if s.searchHidden(p, d.Name()) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}

		relOS := filepath.FromSlash(p)

		// Verify target via *os.Root Stat so symlinks pointing outside WorkspaceRoot are rejected by the kernel.
		if isRegularFileInRoot(s.wsRoot, relOS) {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}

// WorktreesDir is where kode puts sub-agent git worktrees, relative to
// the repository root (as Claude Code uses .claude/worktrees).
const WorktreesDir = ".kode/worktrees"

// searchHidden reports entries grep and glob must not enter or list: kode home,
// git metadata (any letter case), and symlinks leading out of the worktree.
func (s *sharedFSState) searchHidden(slashRel, name string) bool {
	if strings.EqualFold(name, ".git") {
		return true
	}
	// Sub-agent worktrees are full checkouts of the repository; listing them
	// would repeat every match.
	if strings.EqualFold(slashRel, WorktreesDir) {
		return true
	}
	loc, err := s.locate(filepath.FromSlash(slashRel))
	return err != nil || loc.InKodeHome || loc.InGitMetadata || !loc.InWorktree
}

func isRegularFileInRoot(root *os.Root, relOS string) bool {
	info, err := root.Stat(relOS)
	return err == nil && info.Mode().IsRegular()
}

func normalizeSlashGlob(raw string) string {
	g := filepath.ToSlash(strings.TrimSpace(raw))
	g = strings.TrimPrefix(g, "./")
	g = strings.TrimPrefix(g, "/")
	return g
}

func matchDoublestar(pattern, candidate string) bool {
	patSegs := splitPathSegments(pattern)
	candSegs := splitPathSegments(candidate)
	return matchSegments(patSegs, candSegs)
}

func splitPathSegments(p string) []string {
	if p == "" || p == "." {
		return nil
	}
	raw := strings.Split(p, "/")
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s != "" && s != "." {
			out = append(out, s)
		}
	}
	return out
}

// matchSegments matches path segments against pattern segments, where "**"
// spans zero or more segments. Results are memoized per (pattern, candidate)
// offset pair, so many "**" cost O(len(pat) * len(cand)^2) instead of
// exponential time.
func matchSegments(pat, cand []string) bool {
	memo := make([]int8, (len(pat)+1)*(len(cand)+1)) // 0 unknown, 1 match, -1 no match
	var match func(i, j int) bool
	match = func(i, j int) bool {
		key := i*(len(cand)+1) + j
		if memo[key] != 0 {
			return memo[key] > 0
		}
		var ok bool
		switch {
		case i == len(pat):
			ok = j == len(cand)
		case pat[i] == "**":
			for k := j; k <= len(cand) && !ok; k++ {
				ok = match(i+1, k)
			}
		case j < len(cand):
			m, err := path.Match(pat[i], cand[j])
			ok = err == nil && m && match(i+1, j+1)
		}
		memo[key] = -1
		if ok {
			memo[key] = 1
		}
		return ok
	}
	return match(0, 0)
}
