package codeindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/gitignore"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	maxDirOutlineFiles    = 40
	maxSnippetLines       = 28
	maxSnippetBytesPerHit = 1600
	maxSnippetLineBytes   = 200
	// maxToolOutputBytes bounds one read_outline or semantic_search result,
	// as read_file bounds its own.
	maxToolOutputBytes = 32 * 1024
)

// Provider supplies the Phase 5 code-indexing tools (read_outline, semantic_search).
type Provider struct {
	indexer   *Indexer
	onWarning func(string)
}

// NewProvider wraps idx as a tools.Provider ready for Registry.RegisterProvider.
// onWarning, when non-nil, receives each semantic_search warning (an embeddings
// failure, for example) so the user can be told as well as the model.
func NewProvider(idx *Indexer, onWarning func(string)) *Provider {
	return &Provider{indexer: idx, onWarning: onWarning}
}

// Tools returns the read_outline and semantic_search tools.
func (p *Provider) Tools(_ context.Context) ([]tools.Tool, error) {
	return []tools.Tool{
		&readOutlineTool{idx: p.indexer},
		&semanticSearchTool{idx: p.indexer, onWarning: p.onWarning},
	}, nil
}

type readOutlineArgs struct {
	Path string `json:"path"`
}

type readOutlineTool struct {
	idx *Indexer
}

func (t *readOutlineTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "read_outline",
		Description: "Outline of a workspace file or directory: its types, functions and methods with their line ranges, far shorter than the files.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "path": {
      "type": "string",
      "description": "Relative file or directory path inside the workspace."
    }
  },
  "required": ["path"]
}`),
	}
}

func (t *readOutlineTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a readOutlineArgs
	_ = json.Unmarshal(raw, &a)
	return tools.RiskReadOnly, "read_outline " + strings.TrimSpace(a.Path)
}

// place is a path of the workspace that the agent may read, in the index that
// has it.
type place struct {
	idx             *Indexer
	relOS, slashRel string
}

func (t *readOutlineTool) check(ctx context.Context, raw json.RawMessage) (args readOutlineArgs, at place, denied *tools.CallOutput) {
	if args, denied = tools.DecodeToolArgs[readOutlineArgs](raw, "read_outline"); denied != nil {
		return args, at, denied
	}
	var path string
	at.idx, path = t.idx.owner(args.Path)
	at.relOS, at.slashRel, denied = at.idx.resolveSafeWorkspaceRel(ctx, path)
	return args, at, denied
}

// Deny implements tools.Denier.
func (t *readOutlineTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *readOutlineTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, at, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	relOS, slashRel := at.relOS, at.slashRel
	t = &readOutlineTool{idx: at.idx}

	info, statOut := statInRoot(t.idx.wsRoot, relOS, args.Path)
	if statOut != nil {
		return *statOut, nil
	}

	if info.IsDir() {
		return t.outlineDirectory(ctx, t.idx.resolveDirSymlink(relOS, slashRel))
	}
	if !info.Mode().IsRegular() {
		return tools.CallOutput{
			Content: fmt.Sprintf("read_outline %s: not a regular file", slashRel),
			IsError: true,
		}, nil
	}
	if info.Size() > defaultMaxIndexedFileBytes {
		return tools.CallOutput{
			Content: fmt.Sprintf("read_outline %s: file exceeds 1 MiB limit; use read_file with start_line/end_line", slashRel),
			IsError: true,
		}, nil
	}

	return t.outlineSingleFile(ctx, relOS, slashRel)
}

func (t *readOutlineTool) outlineSingleFile(ctx context.Context, relOS, slashRel string) (tools.CallOutput, error) {
	data, readOut := openAndReadNonBlocking(t.idx.wsRoot, relOS, slashRel)
	if readOut != nil {
		return *readOut, nil
	}

	parsed, err := t.outline(ctx, slashRel, data)
	if err != nil {
		return tools.CallOutput{}, err
	}

	body := capOutput(FormatOutline(quotePath(t.idx.name(slashRel)), parsed))
	if t.idx.subdirRules != nil {
		relDir := filepath.ToSlash(filepath.Dir(relOS))
		if relDir == "." {
			relDir = ""
		}
		if relDir != "" {
			if extra := strings.TrimSpace(t.idx.subdirRules(ctx, relDir)); extra != "" {
				body += "\n\n<subdir_rules path=\"" + relDir + "\">\n" + extra + "\n</subdir_rules>"
			}
		}
	}

	return tools.CallOutput{
		Content: body,
		Summary: fmt.Sprintf("%d symbols, %d lines", len(parsed.Symbols), parsed.LineCount),
	}, nil
}

// outline parses data, or reuses the indexed outline when the index has a
// copy with the same SHA-256.
func (t *readOutlineTool) outline(ctx context.Context, slashRel string, data []byte) (ParsedFile, error) {
	if t.idx.hasSynced.Load() && t.idx.store != nil {
		sum := sha256.Sum256(data)
		cached, ok, err := t.idx.store.LookupCachedOutline(ctx, slashRel, hex.EncodeToString(sum[:]))
		if err == nil && ok {
			return cached, nil
		}
	}
	return ParseFile(ctx, t.idx.selfExecutable, slashRel, data)
}

// capOutput keeps a tool result under maxToolOutputBytes, cutting at a line end.
func capOutput(body string) string {
	if len(body) <= maxToolOutputBytes {
		return body
	}
	cut := strings.LastIndexByte(body[:maxToolOutputBytes], '\n')
	if cut < 0 {
		cut = len(textutil.TruncateUTF8(body, maxToolOutputBytes))
	}
	return body[:cut] + "\n  ... (outline truncated at 32 KB; pass a narrower path or use read_file with start_line/end_line)"
}

func (t *readOutlineTool) outlineDirectory(ctx context.Context, slashDir string) (tools.CallOutput, error) {
	guards, guardOut := t.idx.guardsOrOutput("read_outline")
	if guardOut != nil {
		return *guardOut, nil
	}
	matched, note, err := t.filesUnderDir(ctx, guards, slashDir)
	if err != nil {
		return tools.CallOutput{}, err
	}
	if len(matched) == 0 {
		return tools.CallOutput{
			Content: "no indexable source files in " + t.idx.name(slashDir) + note,
			Summary: "0 files",
		}, nil
	}

	d := &dirOutline{
		t:       t,
		guards:  guards,
		dir:     slashDir,
		matched: matched,
		note:    note,
	}
	if err := d.write(ctx); err != nil {
		return tools.CallOutput{}, err
	}
	return d.output(), nil
}

// filesUnderDir lists the indexable files of slashDir from the workspace walk. note says
// what may be missing among them, "" when nothing is.
func (t *readOutlineTool) filesUnderDir(ctx context.Context, guards []*pathguard.Guard, slashDir string) (found []string, note string, err error) {
	walked, err := walkCandidates(ctx, t.idx.wsRoot, guards, gitignore.New(t.idx.wsRoot, config.GitExcludeRules(t.idx.ws)), t.idx.toolDenied(ctx), t.idx.maxFiles, defaultMaxIndexedFileBytes)
	if err != nil {
		return nil, "", err
	}
	candidates := make([]string, len(walked.files))
	for i, f := range walked.files {
		candidates[i] = f.rel
	}
	note = t.idx.unseenNote(walked.unseen, dirPrefix(slashDir), nil)
	if walked.truncatedAt > 0 {
		note += fmt.Sprintf("\n[note: the repository has more than the %d files that kode looks through, so files can be missing here; glob finds them]", walked.truncatedAt)
	}
	return underDir(candidates, dirPrefix(slashDir)), note, nil
}

// dirPrefix is the path prefix the files of slashDir share; "" for the
// worktree root.
func dirPrefix(slashDir string) string {
	if slashDir == "." || slashDir == "" {
		return ""
	}
	return slashDir + "/"
}

// underDir returns the candidate paths under prefix, or all of them when prefix
// is "".
func underDir(candidates []string, prefix string) []string {
	var matched []string
	for _, c := range candidates {
		if prefix == "" || strings.HasPrefix(c, prefix) {
			matched = append(matched, c)
		}
	}
	return matched
}

// dirOutline writes the body of a directory read_outline: a header, one line
// per file it shows and the note of what was left out.
type dirOutline struct {
	t         *readOutlineTool
	guards    []*pathguard.Guard
	dir       string
	matched   []string
	shown     int
	note      string // what the walk left out
	totalSyms int
	b         strings.Builder
}

// write writes the header, one line per shown file and the note of the files
// past the cap, skipping binary or unreadable entries before applying the cap.
func (d *dirOutline) write(ctx context.Context) error {
	var body strings.Builder
	omitted := 0
	for i, rel := range d.matched {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.shown == maxDirOutlineFiles {
			omitted = len(d.matched) - i
			break
		}
		if pathguard.CheckAll(d.guards, filepath.FromSlash(rel)) != nil {
			continue
		}
		ok, err := d.writeFile(ctx, &body, rel)
		if err != nil {
			return err
		}
		if ok {
			d.shown++
		}
	}
	if d.shown == 0 {
		d.b.WriteString("no indexable source files in " + d.t.idx.name(d.dir) + d.note)
		return nil
	}
	total := d.shown + omitted
	fileUnit := "files"
	if total == 1 {
		fileUnit = "file"
	}
	_, _ = fmt.Fprintf(&d.b, "directory outline: %s (%d %s)", quotePath(d.t.idx.name(d.dir)), total, fileUnit)
	d.b.WriteString(body.String())
	if omitted > 0 {
		_, _ = fmt.Fprintf(&d.b, "\n  ... (%d more files omitted; pass a narrower subdirectory)", omitted)
	}
	d.b.WriteString(d.note)
	return nil
}

// writeFile adds one file's line, returning false when it is not a readable text file.
func (d *dirOutline) writeFile(ctx context.Context, dst *strings.Builder, rel string) (bool, error) {
	raw, ok := readRegularViaRoot(d.t.idx.wsRoot, rel, defaultMaxIndexedFileBytes)
	if !ok {
		return false, nil
	}
	parsed, err := d.t.outline(ctx, rel, raw)
	if err != nil {
		return false, err
	}
	d.totalSyms += len(parsed.Symbols)
	_, _ = fmt.Fprintf(dst, "\n  %s (%d lines, %d symbols%s)", quotePath(d.t.idx.name(rel)), parsed.LineCount, len(parsed.Symbols), symbolPreview(parsed.Symbols))
	return true, nil
}

// symbolPreview names the first symbols of a file for its outline line: up to
// six, non-top-level ones only after four names, and the count of the rest.
func symbolPreview(syms []SymbolOutline) string {
	names := make([]string, 0, min(6, len(syms)))
	for _, sym := range syms {
		if !sym.TopLevel && len(names) >= 4 {
			continue
		}
		names = append(names, sym.Name)
		if len(names) >= 6 {
			break
		}
	}
	if len(names) == 0 {
		return ""
	}
	summary := ": " + strings.Join(names, ", ")
	if len(syms) > len(names) {
		summary += fmt.Sprintf(" (+%d more)", len(syms)-len(names))
	}
	return summary
}

// output is the tool result for the directory outline.
func (d *dirOutline) output() tools.CallOutput {
	if d.shown == 0 {
		return tools.CallOutput{Content: d.b.String(), Summary: "0 files"}
	}
	shownUnit := "files"
	if d.shown == 1 {
		shownUnit = "file"
	}
	symUnit := "symbols"
	if d.totalSyms == 1 {
		symUnit = "symbol"
	}
	return tools.CallOutput{
		Content: capOutput(d.b.String()),
		Summary: fmt.Sprintf("%d %s, %d %s", d.shown, shownUnit, d.totalSyms, symUnit),
	}
}

type semanticSearchArgs struct {
	Query string `json:"query"`
	Path  string `json:"path,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

type semanticSearchTool struct {
	idx       *Indexer
	onWarning func(string)
}

func (t *semanticSearchTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "semantic_search",
		Description: "Search the code of the workspace by meaning or by name.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "Natural language description, symbol name, or code keywords to find."
    },
    "path": {
      "type": "string",
      "description": "Optional relative subdirectory prefix inside the workspace to narrow search."
    },
    "limit": {
      "type": "integer",
      "description": "Maximum ranked chunks to return (default: 8, max: 20)."
    }
  },
  "required": ["query"]
}`),
	}
}

func (t *semanticSearchTool) Risk(raw json.RawMessage) (tools.RiskLevel, string) {
	var a semanticSearchArgs
	_ = json.Unmarshal(raw, &a)
	q := strings.TrimSpace(a.Query)
	if len(q) > 72 {
		q = textutil.TruncateUTF8(q, 72) + "..."
	}
	return tools.RiskReadOnly, "semantic_search: " + q
}

func (t *semanticSearchTool) check(ctx context.Context, raw json.RawMessage) (args semanticSearchArgs, at place, denied *tools.CallOutput) {
	if args, denied = tools.DecodeToolArgs[semanticSearchArgs](raw, "semantic_search"); denied != nil {
		return args, at, denied
	}
	if args.Query = strings.TrimSpace(args.Query); args.Query == "" {
		return args, at, &tools.CallOutput{Content: "semantic_search: query is required", IsError: true}
	}
	var path string
	if at.idx, path = t.idx.owner(args.Path); strings.TrimSpace(path) != "" {
		at.relOS, at.slashRel, denied = at.idx.resolveSafeWorkspaceRel(ctx, path)
	}
	return args, at, denied
}

// Deny implements tools.Denier.
func (t *semanticSearchTool) Deny(ctx context.Context, raw json.RawMessage) *tools.CallOutput {
	_, _, denied := t.check(ctx, raw)
	return denied
}

func (t *semanticSearchTool) Execute(ctx context.Context, raw json.RawMessage) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	args, at, denied := t.check(ctx, raw)
	if denied != nil {
		return *denied, nil
	}
	idx, query := at.idx, args.Query
	pathPrefix := at.slashRel
	if pathPrefix == "." {
		pathPrefix = ""
	}

	resp, err := idx.Search(ctx, SearchRequest{
		Query:      query,
		PathPrefix: pathPrefix,
		Limit:      args.Limit,
		Exclude:    idx.toolDenied(ctx),
	})
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return searchFailureOutput(err), nil
	}

	for i := range resp.Hits {
		resp.Hits[i].RelPath = idx.name(resp.Hits[i].RelPath)
	}
	if resp.Warning != "" && t.onWarning != nil {
		t.onWarning(resp.Warning)
	}
	return tools.CallOutput{
		Content: formatSearchResponse(query, resp, resp.TruncatedAt),
		Summary: fmt.Sprintf("%d results", len(resp.Hits)),
	}, nil
}

// denyFunc reports the worktree-relative paths auth's read rules refuse.
func denyFunc(auth *agent.Authorizer) func(slashRel string) bool {
	auth = auth.Walking()
	return func(slashRel string) bool {
		dec, _ := auth.CheckRead(slashRel)
		return dec == agent.DecisionDeny
	}
}

// denied is denyFunc for what this index calls slashRel, and for what it never holds of the
// home of the user.
func (idx *Indexer) denied(auth *agent.Authorizer) func(slashRel string) bool {
	deny, private := denyFunc(auth), tools.HomeSecretsBelow(idx.ws)
	return func(slashRel string) bool { return private.Holds(slashRel) || deny(idx.name(slashRel)) }
}

// name is what the tools call the file slashRel.
func (idx *Indexer) name(slashRel string) string {
	if !idx.absoluteNames {
		return slashRel
	}
	return filepath.ToSlash(filepath.Join(idx.ws.WorktreeRoot, slashRel))
}

// owner returns the index that rawPath belongs to, and rawPath for it: one that
// leads to an added directory from the worktree becomes absolute.
func (idx *Indexer) owner(rawPath string) (*Indexer, string) {
	p := strings.TrimSpace(rawPath)
	if p == "" || filepath.IsLocal(p) {
		return idx, rawPath
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(idx.ws.WorktreeRoot, p)
	}
	for _, a := range idx.added {
		_, ok := pathguard.LexicalRel(a.ws.WorktreeRoot, filepath.Clean(p))
		if !ok {
			_, ok = a.canonicalRel(p)
		}
		if ok {
			return a, p
		}
	}
	return idx, rawPath
}

// toolDenied is denied for the agent making the call, whose rules can be
// narrower than the session's.
func (idx *Indexer) toolDenied(ctx context.Context) func(slashRel string) bool {
	return idx.denied(tools.AgentFromContext(ctx, idx.authorizer, nil).Authorizer)
}

func (idx *Indexer) resolveSafeWorkspaceRel(ctx context.Context, rawPath string) (relOS string, slashRel string, denied *tools.CallOutput) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", "", &tools.CallOutput{Content: "path is required", IsError: true}
	}

	guards, guardOut := idx.guardsOrOutput("")
	if guardOut != nil {
		return "", "", guardOut
	}

	candidate := trimmed
	if filepath.IsAbs(candidate) {
		rel, ok := pathguard.LexicalRel(filepath.Clean(idx.ws.WorktreeRoot), filepath.Clean(candidate))
		if !ok {
			// The path may spell the worktree through an alias such as
			// /var -> /private/var on macOS; compare the canonical forms.
			rel, ok = idx.canonicalRel(candidate)
		}
		if !ok {
			return "", "", &tools.CallOutput{
				Content: fmt.Sprintf("path %s is outside workspace root", rawPath),
				IsError: true,
			}
		}
		candidate = rel
	}

	cleaned := filepath.Clean(candidate)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", &tools.CallOutput{
			Content: fmt.Sprintf("path %s escapes workspace root", rawPath),
			IsError: true,
		}
	}

	slash := filepath.ToSlash(cleaned)
	if hasBlockedInternalSegment(slash) {
		return "", "", &tools.CallOutput{
			Content: "access to .git or sub-agent worktrees is blocked",
			IsError: true,
		}
	}
	if cleaned != "." && pathguard.CheckAll(guards, cleaned) != nil {
		return "", "", &tools.CallOutput{
			Content: "access to protected path (~/.kode, .git, or outside workspace) is blocked",
			IsError: true,
		}
	}
	// The path is checked as typed and where its links lead, as read_file does.
	auth := tools.AgentFromContext(ctx, idx.authorizer, nil).Authorizer
	for _, p := range []string{slash, idx.resolveDirSymlink(cleaned, slash)} {
		if dec, reason := auth.CheckRead(idx.name(p)); dec == agent.DecisionDeny {
			return "", "", &tools.CallOutput{Content: reason, IsError: true}
		}
	}
	if auth.HomeSecret(filepath.Join(idx.ws.WorktreeRoot, cleaned)) {
		return "", "", &tools.CallOutput{
			Content: "the home of the user has credentials or private data in " + slash + "; read_file asks them for one file",
			IsError: true,
		}
	}
	return cleaned, slash, nil
}

// canonicalRel resolves symlinks in abs and in the worktree root and returns
// abs relative to the worktree when it lands inside. Callers still run the
// path guards on the result.
func (idx *Indexer) canonicalRel(abs string) (string, bool) {
	canonAbs, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	canonWT, err := filepath.EvalSymlinks(idx.ws.WorktreeRoot)
	if err != nil {
		return "", false
	}
	return pathguard.LexicalRel(canonWT, canonAbs)
}

// resolveDirSymlink maps a directory reached through a symlink to its real
// worktree path, since the file walk does not follow symlinks. The guards
// already accepted relOS; a target in a blocked segment keeps the original
// path, which then lists nothing.
func (idx *Indexer) resolveDirSymlink(relOS, slashRel string) string {
	rel, ok := idx.canonicalRel(filepath.Join(idx.ws.WorktreeRoot, relOS))
	if !ok {
		return slashRel
	}
	target := filepath.ToSlash(rel)
	if hasBlockedInternalSegment(target) {
		return slashRel
	}
	return target
}

func hasBlockedInternalSegment(slash string) bool {
	for seg := range strings.SplitSeq(slash, "/") {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	lower := strings.ToLower(slash)
	return lower == tools.WorktreesDir || strings.HasPrefix(lower, tools.WorktreesDir+"/")
}

func statInRoot(root *os.Root, relOS, display string) (os.FileInfo, *tools.CallOutput) {
	info, err := root.Stat(relOS)
	if err != nil {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("stat %s: %v", display, err),
			IsError: true,
		}
	}
	return info, nil
}

func openAndReadNonBlocking(root *os.Root, relOS, display string) ([]byte, *tools.CallOutput) {
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("open %s: %v", display, err),
			IsError: true,
		}
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, defaultMaxIndexedFileBytes+1))
	if err != nil {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("read %s: %v", display, err),
			IsError: true,
		}
	}
	if int64(len(data)) > defaultMaxIndexedFileBytes {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("%s exceeds 1 MiB outline limit", display),
			IsError: true,
		}
	}
	sniff := data[:min(len(data), binaryCheckBytes)]
	if bytes.IndexByte(sniff, 0) >= 0 {
		return nil, &tools.CallOutput{
			Content: fmt.Sprintf("%s appears to be a binary file", display),
			IsError: true,
		}
	}
	return data, nil
}

func formatSearchResponse(query string, resp SearchResponse, truncatedAt int) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "semantic_search: %q (%d results across %d indexed files)",
		query, len(resp.Hits), resp.IndexedFiles)
	if truncatedAt > 0 {
		_, _ = fmt.Fprintf(&b, "\n[note: the repository exceeds the %d-file index cap; later files are not indexed, use grep for them]", truncatedAt)
	}
	b.WriteString(resp.unseen)
	if resp.Warning != "" {
		// A warning can carry a server's error body: keep it to one line.
		_, _ = fmt.Fprintf(&b, "\n[note: %s]", oneLineField(resp.Warning, 1024))
	}
	if resp.LeftOut > 0 {
		_, _ = fmt.Fprintf(&b, "\n[note: %d indexed files are left out by deny rules]", resp.LeftOut)
	}
	if len(resp.Hits) == 0 {
		b.WriteString("\n  (no matching symbols or chunks found)")
		return b.String()
	}

	for i, hit := range resp.Hits {
		symLabel := ""
		if name := oneLineField(hit.SymbolName, maxRemoteSymbolBytes); name != "" {
			if kind := oneLineField(hit.SymbolKind, maxRemoteSymbolBytes); kind != "" {
				symLabel = fmt.Sprintf(" [%s %s]", kind, name)
			} else {
				symLabel = fmt.Sprintf(" [%s]", name)
			}
		}
		channels := make([]string, 0, len(hit.Channels))
		for _, c := range hit.Channels {
			channels = append(channels, oneLineField(c, maxRemoteChannelBytes))
		}
		via := strings.Join(channels, "+")
		if hit.Remote {
			via = "kode server " + via
		}
		_, _ = fmt.Fprintf(&b, "\n\n%d. %s:%d-%d%s (rrf=%.4f via %s)\n",
			i+1, quotePath(hit.RelPath), hit.StartLine, hit.EndLine, symLabel, hit.Score, via)
		b.WriteString(formatHitSnippet(hit.Content, hit.StartLine))
	}
	return capOutput(b.String())
}

func formatHitSnippet(content string, startLine int) string {
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	written := 0
	for idx, l := range lines {
		if idx >= maxSnippetLines || b.Len() >= maxSnippetBytesPerHit {
			break
		}
		if idx > 0 {
			b.WriteByte('\n')
		}
		shown := textutil.TruncateUTF8(l, maxSnippetLineBytes)
		if len(shown) < len(l) {
			shown += "…"
		}
		_, _ = fmt.Fprintf(&b, "   %4d | %s", startLine+idx, shown)
		written++
	}
	if rest := len(lines) - written; rest > 0 {
		_, _ = fmt.Fprintf(&b, "\n   ... (%d more lines; use read_file for full block)", rest)
	}
	return b.String()
}

// quotePath shows a path as a Go-quoted string when it holds control, format
// (bidi) or other non-printing characters, so a crafted file name cannot fake
// lines in tool output.
func quotePath(p string) string {
	if unprintablePath(p) {
		return strconv.Quote(p)
	}
	return p
}

func (idx *Indexer) guardsOrOutput(prefix string) ([]*pathguard.Guard, *tools.CallOutput) {
	guards, err := pathguard.NewGuards(idx.ws.WorktreeRoot, idx.ws.HomeDir, idx.ws.UserHomeDir)
	if err != nil {
		msg := err.Error()
		if prefix != "" {
			msg = prefix + ": " + msg
		}
		return nil, &tools.CallOutput{Content: msg, IsError: true}
	}
	return guards, nil
}

func searchFailureOutput(err error) tools.CallOutput {
	return tools.CallOutput{
		Content: "semantic_search failed: " + err.Error(),
		IsError: true,
	}
}
