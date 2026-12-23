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

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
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
	notRegular = "not a regular file"
	binaryFile = "binary"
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
	pattern, refused := t.state.searchGlob("glob pattern", args.Pattern)
	if refused != nil {
		return *refused, nil
	}
	if pattern == "" {
		return CallOutput{Content: "glob: pattern is required", IsError: true}, nil
	}

	startDir, pathErr := t.state.searchStart(ctx, "glob", args.Path)
	if pathErr != nil {
		return *pathErr, nil
	}

	walked, walkFailure := t.state.listWorkspaceFiles(ctx, startDir, "glob")
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	if walkFailure != nil {
		return *walkFailure, nil
	}

	matches := make([]string, 0, min(len(walked.files), maxGlobMatches))
	totalMatched := 0
	for _, relSlash := range walked.files {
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

	includeGlob, refused := t.state.searchGlob("grep include", args.Include)
	if refused != nil {
		return *refused, nil
	}

	subPath, pathErr := t.state.searchStart(ctx, "grep", args.Path)
	if pathErr != nil {
		return *pathErr, nil
	}

	walked, named, failure := t.grepTargets(ctx, subPath)
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	if failure != nil {
		return *failure, nil
	}

	matches := make([]string, 0, 32)
	totalMatches := 0
	included := 0

	for _, relSlash := range walked.files {
		if err := ctx.Err(); err != nil {
			return CallOutput{}, err
		}
		if includeGlob != "" {
			if !matchDoublestar(includeGlob, relSlash) && !matchDoublestar(includeGlob, path.Base(relSlash)) {
				continue
			}
		}
		included++
		if why := t.grepSingleFile(relSlash, re, &matches, &totalMatches); why != "" && (named || why != binaryFile) {
			walked.unsearched = append(walked.unsearched, relSlash+" ("+why+")")
		}
	}

	if totalMatches == 0 {
		content := "no matches found for pattern " + args.Pattern
		if includeGlob != "" && included == 0 {
			if hint, ok := bracesMatchedNothing("grep include", args.Include, walked); ok {
				return hint, nil
			}
			content = "no files to search matching include " + args.Include
		}
		return CallOutput{Content: content + walked.note(), Summary: "0 matches"}, nil
	}

	var b strings.Builder
	b.WriteString(strings.Join(matches, "\n"))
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
	info, failure := statWorkspaceEntry(t.state.wsRoot, subPath)
	if failure != nil {
		return walkedFiles{}, false, failure
	}
	if !info.IsDir() {
		return walkedFiles{files: []string{filepath.ToSlash(subPath)}}, true, nil
	}
	walked, failure = t.state.listWorkspaceFiles(ctx, subPath, "grep")
	return walked, false, failure
}

// grepSingleFile collects the matching lines of one file. It returns why the
// file was not searched, or "".
func (t *grepTool) grepSingleFile(relSlash string, re *regexp.Regexp, matches *[]string, totalMatches *int) string {
	data, why := readGrepTarget(t.state.wsRoot, filepath.FromSlash(relSlash))
	if why != "" {
		return why
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), maxGrepFileSize+1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if at := re.FindStringIndex(line); at != nil {
			*totalMatches++
			if len(*matches) < maxGrepMatches {
				*matches = append(*matches, fmt.Sprintf("%s:%d:%s", relSlash, lineNo, grepExcerpt(line, at)))
			}
		}
	}
	return ""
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
func readGrepTarget(root *os.Root, relOS string) (data []byte, why string) {
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "unreadable"
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, "unreadable"
	}
	if !info.Mode().IsRegular() {
		return nil, notRegular
	}
	// One byte past the limit tells a file that is too large from one that
	// just fits, whatever size it reported.
	data, err = io.ReadAll(io.LimitReader(f, maxGrepFileSize+1))
	switch {
	case err != nil:
		return nil, "unreadable"
	case len(data) > maxGrepFileSize:
		return nil, fmt.Sprintf("over %d MiB", maxGrepFileSize>>20)
	// A byte order mark says it is text, which the pattern cannot match as
	// bytes, so unlike a binary it is worth naming.
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}), bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		return nil, "UTF-16 text"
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
	if target, ok := s.worktreeRel(loc.Abs); ok {
		start = target
	}
	auth := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker).Authorizer
	if dec, reason := auth.CheckRead(filepath.ToSlash(start)); dec == agent.DecisionDeny {
		return "", &CallOutput{Content: toolName + ": " + reason, IsError: true}
	}
	return start, nil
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

// walkedFiles is what a workspace search covers and what it had to leave out.
type walkedFiles struct {
	files      []string
	unsearched []string // "path (why)"
	denied     int      // files and directories the read rules refuse
}

// note tells the model what a search left out, so that an empty result is not
// read as "it does not exist". It gives no names for denied paths, and is ""
// when nothing was left out.
func (w walkedFiles) note() string {
	note := ""
	if n := len(w.unsearched); n > 0 {
		list := strings.Join(w.unsearched[:min(n, maxUnsearchedShown)], ", ")
		if n > maxUnsearchedShown {
			list += fmt.Sprintf(" and %d more", n-maxUnsearchedShown)
		}
		note = "\n(not searched: " + list + ")"
	}
	if w.denied > 0 {
		note += fmt.Sprintf("\n(left out by deny rules: %d paths)", w.denied)
	}
	return note
}

func (s *sharedFSState) listWorkspaceFiles(ctx context.Context, startRel, toolName string) (walkedFiles, *CallOutput) {
	walked, err := s.walkWorkspaceFiles(ctx, startRel)
	if err != nil {
		return walkedFiles{}, &CallOutput{Content: toolName + ": " + err.Error(), IsError: true}
	}
	return walked, nil
}

func (s *sharedFSState) walkWorkspaceFiles(ctx context.Context, startRel string) (walkedFiles, error) {
	rootFS := s.wsRoot.FS()
	walkRoot := filepath.ToSlash(startRel)
	if walkRoot == "" {
		walkRoot = "."
	}

	auth := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker).Authorizer
	var out walkedFiles
	err := fs.WalkDir(rootFS, walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if d != nil && d.IsDir() {
				out.unsearched = append(out.unsearched, p+"/ (unreadable)")
				return fs.SkipDir
			}
			return walkErr
		}
		if p == "." {
			return nil
		}
		if s.skipEntry(auth, p, d, &out) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}

		relOS := filepath.FromSlash(p)

		// Verify target via *os.Root Stat so symlinks pointing outside WorkspaceRoot are rejected by the kernel.
		if isRegularFileInRoot(s.wsRoot, relOS) {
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
		} else if !s.rootedAtWorkspace(pattern) {
			return refuse("is outside the workspace; use a pattern relative to its root, such as src/*.go")
		}
	}
	pattern = normalizeSlashGlob(pattern)
	segs := splitPathSegments(pattern)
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
	segs := splitPathSegments(filepath.ToSlash(pattern))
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
			ok = matchSegment(pat[i], cand[j]) && match(i+1, j+1)
		}
		memo[key] = -1
		if ok {
			memo[key] = 1
		}
		return ok
	}
	return match(0, 0)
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
