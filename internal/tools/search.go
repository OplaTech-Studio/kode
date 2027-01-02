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
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/gitignore"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	maxGlobMatches      = 200
	maxGrepMatches      = 200
	maxGrepFileSize     = 4 << 20 // 4 MiB
	maxGrepLineDisplay  = 300
	grepBinarySniffSize = 4096
	maxUnsearchedShown  = 5

	// Why grep did not search a file.
	notRegular  = "not a regular file"
	binaryFile  = "binary"
	notReadable = "unreadable"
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
		Description: "Find workspace files matching a glob pattern (**, *, ?). Files git ignores are listed only if nothing else matches.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {
      "type": "string",
      "description": "Glob pattern such as '**/*.go' or 'internal/*/config*.go'."
    },
    "path": {
      "type": "string",
      "description": "Optional directory to search, relative to the workspace."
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

func (t *globTool) check(ctx context.Context, raw json.RawMessage) (args globArgs, pattern, startDir string, denied *CallOutput) {
	if args, denied = DecodeToolArgs[globArgs](raw, "glob"); denied != nil {
		return args, "", "", denied
	}
	if pattern, denied = t.state.searchGlob("glob pattern", args.Pattern); denied != nil {
		return args, "", "", denied
	}
	if pattern == "" {
		return args, "", "", &CallOutput{Content: "glob: pattern is required", IsError: true}
	}
	startDir, denied = t.state.searchStart(ctx, "glob", args.Path)
	return args, pattern, startDir, denied
}

// Deny implements Denier.
func (t *globTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, _, _, denied := t.check(ctx, raw)
	return denied
}

func (t *globTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, pattern, startDir, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}

	// Files git ignores, such as installed packages, would push the rest out of
	// the list, so they are searched only when nothing else matches.
	walked, matches, walkFailure := t.matching(ctx, startDir, pattern, false)
	if walkFailure == nil && len(matches) == 0 && len(walked.ignored) > 0 {
		walked, matches, walkFailure = t.matching(ctx, startDir, pattern, true)
	}
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	if walkFailure != nil {
		return *walkFailure, nil
	}
	totalMatched := len(matches)
	matches = matches[:min(totalMatched, maxGlobMatches)]

	if totalMatched == 0 {
		if hint, ok := bracesMatchedNothing("glob pattern", args.Pattern, walked); ok {
			return hint, nil
		}
		return CallOutput{
			Content: "no files matched pattern " + args.Pattern + walked.note(),
			Summary: "0 files",
		}, nil
	}

	var b strings.Builder
	b.WriteString(strings.Join(matches, "\n"))
	if totalMatched > len(matches) {
		_, _ = fmt.Fprintf(&b, "\n... (%d more matching files omitted)", totalMatched-len(matches))
	}
	b.WriteString(walked.note())
	unit := "files"
	if totalMatched == 1 {
		unit = "file"
	}
	return CallOutput{
		Content: b.String(),
		Summary: fmt.Sprintf("%d %s", totalMatched, unit),
	}, nil
}

// matching walks startDir and returns the files the pattern fits, seen from
// there or from the workspace root.
func (t *globTool) matching(ctx context.Context, startDir, pattern string, withIgnored bool) (walkedFiles, []string, *CallOutput) {
	walked, failure := t.state.listWorkspaceFiles(ctx, startDir, "glob", withIgnored)
	var matches []string
	for _, name := range walked.files {
		if ctx.Err() != nil {
			break
		}
		fromStart := strings.TrimPrefix(name, filepath.ToSlash(startDir)+"/")
		if matchDoublestar(pattern, fromStart) || matchDoublestar(pattern, name) {
			matches = append(matches, name)
		}
	}
	return walked, matches, failure
}

func (t *grepTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "grep",
		Description: "Search workspace files for lines matching a regular expression. Files git ignores are skipped unless path names them.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "pattern": {
      "type": "string",
      "description": "Go/RE2 regular expression."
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
      "description": "Ignore case."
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

func (t *grepTool) check(ctx context.Context, raw json.RawMessage) (args grepArgs, includeGlob, subPath string, denied *CallOutput) {
	if args, denied = DecodeToolArgs[grepArgs](raw, "grep"); denied != nil {
		return args, "", "", denied
	}
	if args.Pattern == "" {
		return args, "", "", &CallOutput{Content: "grep: pattern is required", IsError: true}
	}
	if includeGlob, denied = t.state.searchGlob("grep include", args.Include); denied != nil {
		return args, "", "", denied
	}
	subPath, denied = t.state.searchStart(ctx, "grep", args.Path)
	return args, includeGlob, subPath, denied
}

// Deny implements Denier.
func (t *grepTool) Deny(ctx context.Context, raw json.RawMessage) *CallOutput {
	_, _, _, denied := t.check(ctx, raw)
	return denied
}

func (t *grepTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	args, includeGlob, subPath, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	re, reErr := compileGrepRegex(args.Pattern, args.CaseInsensitive)
	if reErr != nil {
		return *reErr, nil
	}

	walked, named, failure := t.grepTargets(ctx, subPath)
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	if failure != nil {
		return *failure, nil
	}

	included := walked.files
	if includeGlob != "" {
		included = slices.DeleteFunc(slices.Clone(included), func(relSlash string) bool {
			return !matchDoublestar(includeGlob, relSlash) && !matchDoublestar(includeGlob, path.Base(relSlash))
		})
	}
	matches, totalMatches, unsearched := t.grepFiles(ctx, included, t.grepReader(ctx), re)
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	for _, u := range unsearched {
		if named || u.why != binaryFile {
			walked.unsearched = append(walked.unsearched, u.name+" ("+u.why+")")
		}
	}

	if totalMatches == 0 {
		content := "no matches found for pattern " + args.Pattern
		if includeGlob != "" && len(included) == 0 {
			if hint, ok := bracesMatchedNothing("grep include", args.Include, walked); ok {
				return hint, nil
			}
			content = "no files to search matching include " + args.Include
		}
		return CallOutput{Content: content + walked.note() + walked.ignoredNote(), Summary: "0 matches"}, nil
	}

	var b strings.Builder
	b.WriteString(pathsOnce(strings.Join(matches, "\n"), 1))
	if totalMatches > len(matches) {
		_, _ = fmt.Fprintf(&b, "\n... (%d more matches omitted; narrow path or include filter)", totalMatches-len(matches))
	}
	b.WriteString(walked.note())
	return CallOutput{
		Content: b.String(),
		Summary: fmt.Sprintf("%d matches", totalMatches),
	}, nil
}

// grepTargets lists what grep reads: the files below a directory, or the one
// file the call names, for which named is true.
func (t *grepTool) grepTargets(ctx context.Context, subPath string) (walked walkedFiles, named bool, failure *CallOutput) {
	root, below := t.state.at(subPath)
	info, err := root.Stat(below)
	if err != nil {
		return walkedFiles{}, false, &CallOutput{Content: fmt.Sprintf("grep %s: %v", subPath, err), IsError: true}
	}
	if !info.IsDir() {
		return walkedFiles{files: []string{filepath.ToSlash(subPath)}}, true, nil
	}
	walked, failure = t.state.listWorkspaceFiles(ctx, subPath, "grep", false)
	return walked, false, failure
}

// grepResult is what grep found in one file, or why it did not search it.
type grepResult struct {
	name, why string
	lines     []string // the first maxGrepMatches
	total     int
}

// InParallel calls do with each number below n, workers of them at the same time, and
// returns when all that began are done. It begins no more once ctx has ended.
func InParallel(ctx context.Context, n, workers int, do func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(workers, n) {
		wg.Go(func() {
			defer crash.Recover()
			for i := int(next.Add(1)) - 1; i < n && ctx.Err() == nil; i = int(next.Add(1)) - 1 {
				do(i)
			}
		})
	}
	wg.Wait()
}

// grepReader returns the text of a file that grep has listed, or why it does not search it.
type grepReader func(relSlash string) (data []byte, why string)

// grepReader reads what lies where the files were listed. Between that and the last of them are
// seconds, in which a command left running can put a link to the keys of a home in the place of
// one, so there each is looked at again.
func (t *grepTool) grepReader(ctx context.Context) grepReader {
	s, auth := t.state, AgentFromContext(ctx, t.state.defaultAuth, t.state.defaultTracker).Authorizer
	inHome := len(HomeSecretsBelow(s.ws)) > 0
	return func(relSlash string) ([]byte, string) {
		name := filepath.FromSlash(relSlash)
		root, rel := s.at(name)
		isIt := func(fs.FileInfo) bool { return true }
		if inHome {
			target := s.workspaceTarget(name, relSlash)
			if target.denied != nil || target.unlinked != rel && auth.HomeSecret(target.resolved.Abs) {
				return nil, notReadable
			}
			isIt = func(opened fs.FileInfo) bool { return pathguard.LiesAt(target.root, target.unlinked, opened) }
		}
		return readGrepTarget(root, rel, isIt, func() bool {
			loc, err := s.locate(name)
			return err != nil || loc.InKodeHome
		})
	}
}

// grepFiles searches files, a few at a time, as most of it is waiting for the system, and
// gives what it found in their order: the first maxGrepMatches lines, how many there are,
// and the files that it did not search.
func (t *grepTool) grepFiles(ctx context.Context, files []string, read grepReader, re *regexp.Regexp) (lines []string, total int, unsearched []grepResult) {
	workers := max(2, runtime.GOMAXPROCS(0))
	// So many files at most have lines held that are not shown.
	for some := range slices.Chunk(files, 8*workers) {
		found := make([]grepResult, len(some))
		InParallel(ctx, len(some), workers, func(i int) { found[i] = grepSingleFile(some[i], read, re) })
		if ctx.Err() != nil {
			return nil, 0, nil
		}
		for _, f := range found {
			total += f.total
			lines = append(lines, f.lines[:min(len(f.lines), maxGrepMatches-len(lines))]...)
			if f.why != "" {
				unsearched = append(unsearched, f)
			}
		}
	}
	return lines, total, unsearched
}

// grepSingleFile collects the matching lines of one file, whether their accents are
// letters of their own, as in text and names out of macOS, or not.
func grepSingleFile(relSlash string, read grepReader, re *regexp.Regexp) (found grepResult) {
	found.name = relSlash
	var data []byte
	data, found.why = read(relSlash)
	if found.why != "" {
		return found
	}
	decomposed := !norm.NFC.IsNormal(data)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(nil, maxGrepFileSize+1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		at := re.FindStringIndex(line)
		if at == nil && decomposed {
			composed := norm.NFC.String(line)
			if at = re.FindStringIndex(composed); at != nil && len(line) > maxGrepLineDisplay {
				line = composed // which at is a place in
			}
		}
		if at != nil {
			if found.total++; found.total <= maxGrepMatches {
				found.lines = append(found.lines, fmt.Sprintf("%s:%d:%s", relSlash, lineNo, grepExcerpt(line, at)))
			}
		}
	}
	if !utf8.Valid(data) && strings.ContainsFunc(re.String(), func(r rune) bool { return r > unicode.MaxASCII }) {
		found.why = "not UTF-8, so accented letters in it do not match"
	}
	return found
}

// grepExcerpt cuts a long line to a part that shows the match at: read_file
// sends the model to grep for what it leaves out of such a line.
func grepExcerpt(line string, at []int) string {
	if len(line) <= maxGrepLineDisplay {
		return line
	}
	before := ""
	if start := at[0] - maxGrepLineDisplay/4; at[1] > maxGrepLineDisplay && start > 0 {
		line = textutil.TailUTF8(line, len(line)-start)
		before = "..."
	}
	shown := textutil.TruncateUTF8(line, maxGrepLineDisplay)
	if len(shown) < len(line) {
		shown += "..."
	}
	return before + shown
}

// readGrepTarget returns the text of a file grep can search, or why it cannot.
func readGrepTarget(root *os.Root, relOS string, isIt func(opened fs.FileInfo) bool, isKodes func() bool) (data []byte, why string) {
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, notReadable
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !isIt(info) {
		return nil, notReadable
	}
	if !info.Mode().IsRegular() {
		return nil, notRegular
	}
	if pathguard.HasSecondName(info) && isKodes() {
		return nil, "a file of ~/.kode"
	}
	// One byte past the limit tells a file that is too large from one that
	// just fits, whatever size it reported.
	data, err = io.ReadAll(io.LimitReader(f, maxGrepFileSize+1))
	switch {
	case err != nil:
		return nil, notReadable
	case len(data) > maxGrepFileSize:
		return nil, fmt.Sprintf("over %d MiB", maxGrepFileSize>>20)
	// A byte order mark says it is text, which the pattern cannot match as
	// bytes, so unlike a binary it is worth naming.
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}), bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		return nil, "UTF-16 text"
	case bytes.HasPrefix(data, pdfMagic): // a text to the user, too
		return nil, "a PDF, whose text read_file shows"
	case bytes.IndexByte(data[:min(len(data), grepBinarySniffSize)], 0) >= 0:
		return nil, binaryFile
	}
	return data, ""
}

// searchStart resolves a search path to where it really lands, so files below
// a linked directory are walked and checked under their own names, and applies
// the calling agent's read rules to it.
func (s *sharedFSState) searchStart(ctx context.Context, toolName, raw string) (string, *CallOutput) {
	start, denied := s.resolveSearchSubpath(raw)
	if denied != nil || start == "." {
		return start, denied
	}
	loc, denied := s.checkReadable(start)
	if denied != nil {
		return "", denied
	}
	named := start
	if target, ok := s.fileName(loc.Abs); ok {
		start = target
	}
	auth := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker).Authorizer
	for _, name := range []string{named, start} { // a rule may name the link or where it leads
		if dec, reason := auth.CheckRead(filepath.ToSlash(name)); dec == agent.DecisionDeny {
			return "", &CallOutput{Content: toolName + ": " + reason, IsError: true}
		}
	}
	if auth.HomeSecret(loc.Abs) {
		return "", &CallOutput{Content: fmt.Sprintf("%s: %s is not searched, as %s", toolName, named, secretsThere), IsError: true}
	}
	return start, nil
}

func (s *sharedFSState) resolveSearchSubpath(raw string) (string, *CallOutput) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." {
		return ".", nil
	}
	cleaned, ok := s.fileName(trimmed)
	switch {
	case !ok:
		return "", &CallOutput{Content: fmt.Sprintf("%s is outside the project, %s", raw, s.ws.WorktreeRoot), IsError: true}
	case cleaned == ".":
		return cleaned, nil
	}
	loc, denied := s.checkReadable(cleaned)
	if denied != nil {
		return "", denied
	}
	if loc.InGitMetadata || hasGitComponent(cleaned) {
		return "", &CallOutput{Content: "searching .git metadata is blocked" + gitByCommand, IsError: true}
	}
	if !loc.InWorktree {
		return "", &CallOutput{Content: fmt.Sprintf("%s leads outside the project, %s", raw, s.ws.WorktreeRoot), IsError: true}
	}
	return cleaned, nil
}

func compileGrepRegex(pattern string, caseInsensitive bool) (*regexp.Regexp, *CallOutput) {
	expr := norm.NFC.String(pattern)
	if caseInsensitive && !strings.HasPrefix(expr, "(?i)") {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, &CallOutput{Content: "invalid grep regex: " + err.Error(), IsError: true}
	}
	return re, nil
}

// walkedFiles is what a workspace search covers and what it had to leave out.
type walkedFiles struct {
	files      []string
	unsearched []string // "path (why)"
	denied     int      // files and directories the read rules refuse
	ignored    []string // files and directories git ignores
	private    []string // those of homeSecrets that are there

	homeSecrets HomePlaces
}

// secretsThere is why a search does not go to a place, and what to do instead.
const secretsThere = "the home of the user has credentials or private data there; read_file asks them for one file"

// HomePlaces are places of a workspace by their path in it, in small letters, as some file
// systems know no others.
type HomePlaces map[string]bool

// Has reports whether slashRel is one of them, and not whether it lies below one.
func (p HomePlaces) Has(slashRel string) bool { return len(p) > 0 && p[strings.ToLower(slashRel)] }

// Holds reports whether slashRel is one of them or lies below one. That is the question for a
// file that no walk has come to, as the index and kode server may have some from before.
func (p HomePlaces) Holds(slashRel string) bool {
	for at := slashRel; len(p) > 0 && at != "." && at != "/"; at = path.Dir(at) {
		if p.Has(at) {
			return true
		}
	}
	return false
}

// HomeSecretsBelow is where the user's home has credentials, histories and private data of
// other programs, seen from a workspace that holds them, and nothing for another one. A
// terminal opens in the home, so people start kode there and ask for "the file with the
// password of the wifi": no search goes into these places. agent.Authorizer.HomeSecret says
// it of one path, by identity; a search of many files goes by the names.
func HomeSecretsBelow(ws config.WorkspacePaths) HomePlaces {
	below := HomePlaces{}
	add := func(place string) bool {
		at, ok := pathguard.LexicalRel(ws.WorktreeRoot, place)
		if ok = ok && at != "."; ok {
			below[strings.ToLower(filepath.ToSlash(at))] = true
		}
		return ok
	}
	for _, rel := range config.HomeSecrets {
		place := filepath.Join(ws.UserHomeDir, filepath.FromSlash(rel))
		if filepath.IsAbs(place) && add(place) {
			add(sandbox.CanonicalOrClean(place)) // where it leads when it is a link
		}
	}
	return below
}

// note tells the model what a search left out, so that an empty result is not
// read as "it does not exist". It gives no names for denied paths, and is ""
// when nothing was left out.
func (w walkedFiles) note() string {
	note := ""
	if n := len(w.unsearched); n > 0 {
		note = "\n(not searched: " + firstNames(w.unsearched) + ")"
	}
	if w.denied > 0 {
		note += fmt.Sprintf("\n(left out by deny rules: %d paths)", w.denied)
	}
	if len(w.private) > 0 {
		note += "\n(not searched: " + firstNames(w.private) + "; " + secretsThere + ")"
	}
	return note
}

// ignoredNote names what a search without a match skipped because git ignores it.
func (w walkedFiles) ignoredNote() string {
	if len(w.ignored) == 0 {
		return ""
	}
	return "\n(skipped, as git ignores them: " + firstNames(w.ignored) + "; to search one, give it as path)"
}

func firstNames(names []string) string {
	list := strings.Join(names[:min(len(names), maxUnsearchedShown)], ", ")
	if more := len(names) - maxUnsearchedShown; more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return list
}

// ignoreRules returns what git ignores below startRel of root, or nil where a
// search leaves nothing out: startRel is itself ignored, so it was asked for.
func (s *sharedFSState) ignoreRules(root *os.Root, startRel string) *gitignore.Stack {
	ws := s.ws
	if root != s.wsRoot {
		ws.ProjectRoot = "" // an added directory has its own .git/info/exclude
	}
	global, repo := config.GitExcludeRules(ws)
	rules := gitignore.New(root, global, repo)
	if rules.EnterBelow(filepath.ToSlash(startRel)) {
		return nil
	}
	return rules
}

func (s *sharedFSState) listWorkspaceFiles(ctx context.Context, startRel, toolName string, withIgnored bool) (walkedFiles, *CallOutput) {
	walked, err := s.walkWorkspaceFiles(ctx, startRel, withIgnored)
	if err != nil {
		return walkedFiles{}, &CallOutput{Content: toolName + ": " + err.Error(), IsError: true}
	}
	return walked, nil
}

// walkWorkspaceFiles lists the files below startRel. Those git ignores are left
// out unless withIgnored is set or startRel is ignored itself.
func (s *sharedFSState) walkWorkspaceFiles(ctx context.Context, startRel string, withIgnored bool) (walkedFiles, error) {
	root, walkRoot := s.at(startRel)
	added := ""
	if d := s.addedDirOf(startRel); d != nil {
		added = d.dir
	}

	var rules *gitignore.Stack
	if !withIgnored {
		rules = s.ignoreRules(root, walkRoot)
	}

	auth := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker).Authorizer.Walking()
	out := walkedFiles{homeSecrets: HomeSecretsBelow(s.ws)}
	err := fs.WalkDir(root.FS(), filepath.ToSlash(walkRoot), func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		inRoot, relOS, isTop := p, filepath.FromSlash(p), p == "."
		if added != "" {
			p = path.Join(filepath.ToSlash(added), p)
		}
		if walkErr != nil {
			if d != nil && d.IsDir() {
				out.unsearched = append(out.unsearched, p+"/ (unreadable)")
				return fs.SkipDir
			}
			return walkErr
		}
		if isTop {
			return nil
		}
		if s.skipEntry(auth, p, d, &out) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if inRoot != filepath.ToSlash(walkRoot) && out.skipUnasked(rules, inRoot, p, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}

		// Verify target via *os.Root Stat so symlinks pointing outside WorkspaceRoot are rejected by the kernel.
		if isRegularFileInRoot(root, relOS, d) {
			out.files = append(out.files, p)
		}
		return nil
	})
	if err != nil {
		return walkedFiles{}, err
	}
	slices.Sort(out.files)
	return out, nil
}

// skipUnasked reports whether a search goes past the path inRoot unless it is sent there,
// as git ignores it or the user's home has secrets in it, and notes it under its name in the
// workspace. It enters a directory that is not ignored.
func (w *walkedFiles) skipUnasked(rules *gitignore.Stack, inRoot, name string, isDir bool) bool {
	switch {
	case w.homeSecrets.Has(name):
		w.private = append(w.private, name)
		return true
	case rules == nil:
		return false
	case !rules.Ignored(inRoot, isDir):
		if isDir {
			rules.Enter(inRoot)
		}
		return false
	case isDir:
		name += "/"
	}
	w.ignored = append(w.ignored, name)
	return true
}

// skipEntry reports entries grep and glob must leave out: the ones no search
// may enter, and the ones auth's read rules refuse, which it counts.
func (s *sharedFSState) skipEntry(auth *agent.Authorizer, slashRel string, d fs.DirEntry, out *walkedFiles) bool {
	// WalkDir does not descend into symlinked directories, so only a real
	// directory or a symlink can lead into ~/.kode or .git; plain files
	// inherit their directory's verdict.
	isLink := d.Type()&fs.ModeSymlink != 0
	if (d.IsDir() || isLink) && s.searchHidden(slashRel, d.Name()) {
		if isLink {
			s.noteOutwardLink(auth, slashRel, out)
		}
		return true
	}
	if dec, _ := auth.CheckRead(slashRel); dec == agent.DecisionDeny {
		out.denied++
		return true
	}
	if !isLink {
		return false
	}
	// A link is also refused when the rules deny where it leads.
	loc, err := s.locate(filepath.FromSlash(slashRel))
	if err == nil && auth.HomeSecret(loc.Abs) {
		out.private = append(out.private, slashRel)
		return true
	}
	if err != nil || s.resolvedReadDeny(auth, loc) != "" {
		out.denied++
		return true
	}
	return false
}

// noteOutwardLink reports a link the search does not follow because it leads
// out of the workspace, so an empty result is not read as "it does not exist".
func (s *sharedFSState) noteOutwardLink(auth *agent.Authorizer, slashRel string, out *walkedFiles) {
	loc, err := s.locate(filepath.FromSlash(slashRel))
	if err != nil || loc.InWorktree || loc.InKodeHome || loc.InGitMetadata {
		return
	}
	if dec, _ := auth.CheckRead(slashRel); dec == agent.DecisionDeny || s.resolvedReadDeny(auth, loc) != "" {
		out.denied++
		return
	}
	out.unsearched = append(out.unsearched, slashRel+" (link leading outside the workspace)")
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
	if _, below := s.at(slashRel); strings.EqualFold(below, WorktreesDir) {
		return true
	}
	loc, err := s.locate(filepath.FromSlash(slashRel))
	return err != nil || loc.InKodeHome || loc.InGitMetadata || !loc.InWorktree
}

func isRegularFileInRoot(root *os.Root, relOS string, d fs.DirEntry) bool {
	if d.Type().IsRegular() {
		return true // without asking the system for each file once more
	}
	info, err := root.Stat(relOS)
	return err == nil && info.Mode().IsRegular()
}

func normalizeSlashGlob(raw string) string {
	g := filepath.ToSlash(strings.TrimSpace(raw))
	g = strings.TrimPrefix(g, "./")
	g = strings.TrimPrefix(g, "/")
	return g
}

// searchGlob prepares a file pattern for matching against workspace-relative
// paths. One that could never match is refused with the reason, so that it does
// not look like a file that does not exist.
func (s *sharedFSState) searchGlob(label, raw string) (string, *CallOutput) {
	pattern := strings.TrimSpace(raw)
	refuse := func(why string) (string, *CallOutput) {
		return "", &CallOutput{Content: fmt.Sprintf("%s %s %s", label, raw, why), IsError: true}
	}
	if filepath.IsAbs(pattern) {
		if rel, ok := s.worktreeRel(pattern); ok {
			pattern = rel
		} else if d := s.addedDirOf(pattern); d != nil {
			return refuse("is a full path; set path to " + d.dir + " and give a pattern relative to it")
		} else if !s.rootedAtWorkspace(pattern) {
			return refuse("is outside the workspace; use a pattern relative to its root, such as src/*.go")
		}
	}
	pattern = normalizeSlashGlob(pattern)
	segs := textutil.PathSegments(pattern)
	for _, seg := range segs {
		// Brackets that pair up can be a name, as in "[user-]".
		if _, err := path.Match(seg, ""); err != nil && strings.Count(seg, "[") != strings.Count(seg, "]") {
			return refuse("is not a valid glob")
		}
	}
	// Empty and "." segments are gone here; ".." is what remains invalid.
	if len(segs) > 0 && !fs.ValidPath(strings.Join(segs, "/")) {
		return refuse("is not a path inside the workspace")
	}
	return pattern, nil
}

// rootedAtWorkspace reports a pattern such as /src/*.go, whose leading slash
// means the workspace root: it starts with a wildcard or a workspace entry.
func (s *sharedFSState) rootedAtWorkspace(pattern string) bool {
	segs := textutil.PathSegments(filepath.ToSlash(pattern))
	if len(segs) == 0 {
		return false
	}
	if strings.ContainsAny(segs[0], "*?[") {
		return true
	}
	_, err := s.wsRoot.Lstat(segs[0])
	return err == nil
}

// bracesMatchedNothing explains a pattern with braces that matched no file.
// Braces are part of a file name here, not a list of alternatives.
func bracesMatchedNothing(label, raw string, walked walkedFiles) (CallOutput, bool) {
	if !strings.Contains(raw, "{") {
		return CallOutput{}, false
	}
	why := " matched no file: braces are matched literally, so make one call per alternative"
	return CallOutput{Content: label + " " + raw + why + walked.note(), IsError: true}, true
}

// matchDoublestar matches a path against a pattern with "**". macOS gives names out of
// Finder and most of its apps with each accent as a letter of its own, which no model and
// no keyboard writes.
func matchDoublestar(pattern, candidate string) bool {
	pattern, candidate = norm.NFC.String(pattern), norm.NFC.String(candidate)
	return textutil.MatchSegments(textutil.PathSegments(pattern), textutil.PathSegments(candidate), matchSegment)
}

// matchSegment matches one path segment against one pattern segment, whose
// brackets are also read as written: routing frameworks name files "[id].tsx",
// which as a glob means one of those letters.
func matchSegment(pat, name string) bool {
	if m, err := path.Match(pat, name); pat == name || err == nil && m {
		return true
	}
	m, err := path.Match(strings.ReplaceAll(pat, "[", `\[`), name)
	return err == nil && m
}
