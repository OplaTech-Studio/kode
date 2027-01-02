package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	maxSymbolsShown = 200
	maxHoverBytes   = 4 << 10
	// methodNotFound is the JSON-RPC error of a server without the feature.
	methodNotFound = -32601
)

// QueryAction identifies an lsp_query operation.
type QueryAction string

const (
	QueryDefinition      QueryAction = "definition"
	QueryReferences      QueryAction = "references"
	QueryImplementation  QueryAction = "implementation"
	QueryHover           QueryAction = "hover"
	QueryCallHierarchy   QueryAction = "call_hierarchy"
	QueryDocumentSymbol  QueryAction = "document_symbol"
	QueryWorkspaceSymbol QueryAction = "workspace_symbol"
	QueryDiagnostics     QueryAction = "diagnostics"
)

// QueryRequest specifies a 1-based workspace LSP query.
type QueryRequest struct {
	Action QueryAction
	Path   string
	Line   int
	Column int
	// Name is what workspace_symbol looks for.
	Name string
	// Authorizer holds the read rules of the calling agent; nil has none.
	Authorizer *agent.Authorizer
}

type queryOperation struct {
	name QueryAction
	run  func(*Manager, context.Context, QueryRequest, openFile) (string, error)
}

// queryActions are the operations of lsp_query, in the order of its schema.
var queryActions = []queryOperation{
	{QueryDefinition, (*Manager).locations},
	{QueryReferences, (*Manager).locations},
	{QueryImplementation, (*Manager).locations},
	{QueryHover, (*Manager).hover},
	{QueryCallHierarchy, (*Manager).callHierarchy},
	{QueryDocumentSymbol, (*Manager).documentSymbols},
	{QueryWorkspaceSymbol, (*Manager).workspaceSymbols},
	{QueryDiagnostics, (*Manager).diagnostics},
	{editCodeAction, (*Manager).listCodeActions},
}

// position returns where in content the request points. The actions about a
// whole file or project point at its start, and a code action needs no column.
func (r QueryRequest) position(content string) (Position, error) {
	switch r.Action {
	case QueryDocumentSymbol, QueryWorkspaceSymbol, QueryDiagnostics:
		return Position{}, nil
	case editCodeAction:
		if r.Column == 0 {
			r.Column = 1
		}
	}
	return toLSPPosition(content, r.Line, r.Column)
}

func queryActionNames() []string {
	var names []string
	for _, a := range queryActions {
		names = append(names, string(a.name))
	}
	return names
}

// openFile is a workspace file as its language server has it now.
type openFile struct {
	client  *Client
	server  string // its binary, for messages
	lang    string
	rel     string // slash-separated
	uri     string
	content string
	ticket  docTicket
	pos     Position // what the request points at
	disk    map[string]codeindex.FileStamp
}

// at is the parameters of a request about the position of the file.
func (f openFile) at() map[string]any {
	return map[string]any{"textDocument": map[string]any{"uri": f.uri}, "position": f.pos}
}

// Query answers a read-only question about a confined workspace file.
func (m *Manager) Query(ctx context.Context, req QueryRequest) (string, error) {
	if m == nil {
		return "", errors.New("lsp manager is not initialized")
	}
	i := slices.IndexFunc(queryActions, func(a queryOperation) bool { return a.name == req.Action })
	if i < 0 {
		return "", fmt.Errorf("unknown lsp_query action %q (want %s)", req.Action, strings.Join(queryActionNames(), ", "))
	}
	if req.Action == QueryWorkspaceSymbol && strings.TrimSpace(req.Name) == "" {
		return "", errors.New("workspace_symbol needs query, the name to look for")
	}
	var out string
	err := m.onFile(ctx, req, func(ctx context.Context, f openFile) error {
		var err error
		out, err = queryActions[i].run(m, ctx, req, f)
		return err
	})
	if ue, ok := errors.AsType[*unavailableError](err); ok {
		return ue.msg, nil
	}
	return out, err
}

// readable resolves a path of the workspace that auth lets the agent read.
func (m *Manager) readable(path string, auth *agent.Authorizer) (relOS, slashRel string, err error) {
	if relOS, slashRel, err = m.resolveConfinedPath(path); err != nil {
		return "", "", err
	}
	if reason := m.hidden(auth, filepath.Join(m.canonWorktree, relOS)); reason != "" {
		return "", "", errors.New(reason)
	}
	return relOS, slashRel, nil
}

// onFile calls do once the language server of the file in req runs and has the
// file as it is on disk. The context of do ends after callWait.
func (m *Manager) onFile(ctx context.Context, req QueryRequest, do func(context.Context, openFile) error) error {
	relOS, slashRel, err := m.readable(req.Path, req.Authorizer)
	if err != nil {
		return err
	}
	lang, langID, ok := m.classify(slashRel)
	if !ok {
		return fmt.Errorf("no LSP support registered for %s", slashRel)
	}
	initial, err := readTextViaRoot(m.wsRoot, relOS, slashRel)
	if err != nil {
		return err
	}
	// Bad arguments fail before a server is started for them.
	if _, err := req.position(initial); err != nil {
		return err
	}

	f := openFile{lang: lang, rel: slashRel, uri: m.fileURI(slashRel)}
	if f.client, f.server, err = m.getOrStart(ctx, lang); err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, m.callWait)
	defer cancel()
	if f.disk, err = m.syncDisk(opCtx, f.client, lang, f.uri); err != nil {
		return fmt.Errorf("lsp: tell %s which files changed on disk: %w", f.server, err)
	}
	if err := m.sendFile(opCtx, &f, relOS, langID); err != nil {
		return err
	}
	if f.pos, err = req.position(f.content); err != nil {
		return err
	}

	err = do(opCtx, f)
	if re, ok := errors.AsType[*rpcError](err); ok && re.Code == methodNotFound {
		return fmt.Errorf("%s does not support %s", f.server, req.Action)
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("%s did not answer %s within %s", f.server, req.Action, m.callWait)
	}
	return err
}

// sendFile reads f and sends it to the server, both under the document lock, so
// the server never receives older content than a concurrent post-edit sync
// already sent.
func (m *Manager) sendFile(ctx context.Context, f *openFile, relOS, langID string) error {
	unlock, err := m.lockDoc(ctx, f.uri)
	if err != nil {
		return err
	}
	defer unlock()
	if f.content, err = readTextViaRoot(m.wsRoot, relOS, f.rel); err != nil {
		return err
	}
	if f.ticket, _, err = f.client.syncDocument(ctx, f.uri, langID, f.content); err != nil {
		return fmt.Errorf("lsp sync %s: %w", f.rel, err)
	}
	return nil
}

// hidden applies auth's read rules to a file by its path and to where its links
// lead. It returns the deny reason or "".
func (m *Manager) hidden(auth *agent.Authorizer, abs string) string {
	if rel, ok := pathguard.LexicalRel(m.canonWorktree, abs); ok {
		_, reason := auth.CheckReadThroughLinks(m.canonWorktree, filepath.ToSlash(rel))
		return reason
	}
	_, reason := auth.CheckRead(abs)
	return reason
}

// hiddenURI is hidden for a location a server gave.
func (m *Manager) hiddenURI(auth *agent.Authorizer, uri string) bool {
	p, ok := m.uriPath(uri)
	return ok && m.hidden(auth, p) != ""
}

// uriPath returns the file of a file URI with its links resolved.
func (m *Manager) uriPath(uri string) (string, bool) {
	p, ok := URIToPath(uri)
	if !ok {
		return "", false
	}
	p = filepath.Clean(p)
	if eval, err := filepath.EvalSymlinks(p); err == nil {
		p = eval
	}
	return p, true
}

// place shows where a location is: a path of the workspace is relative to it.
func (m *Manager) place(uri string, at Position) string {
	shown := uri
	if p, ok := m.uriPath(uri); ok {
		if rel, inside := pathguard.LexicalRel(m.canonWorktree, p); inside {
			p = rel
		}
		shown = filepath.ToSlash(p)
	}
	return fmt.Sprintf("%s:%d:%d", sanitizeOneLine(shown), at.Line+1, at.Character+1)
}

// listed is a heading and at most limit of the lines under it.
func listed(heading string, lines []string, limit int) string {
	shown := lines[:min(len(lines), limit)]
	out := heading + "\n  " + strings.Join(shown, "\n  ")
	if more := len(lines) - len(shown); more > 0 {
		out += fmt.Sprintf("\n  ... (%d more omitted)", more)
	}
	return out
}

func (m *Manager) diagnostics(ctx context.Context, _ QueryRequest, f openFile) (string, error) {
	// Unchanged content was not resent, but its diagnostics may still be
	// on the way (a post-edit wait that timed out); waitDiagnostics returns
	// at once when they are already here.
	diags, have := f.client.waitDiagnostics(ctx, f.uri, f.ticket, m.diagWait)
	if !have {
		return m.pendingNote(f.server), nil
	}
	if formatted, _ := formatPostEditDiagnostics(f.server, f.rel, diags); formatted != "" {
		return formatted, nil
	}
	return fmt.Sprintf("lsp (%s): 0 diagnostics in %s", f.server, f.rel), nil
}

func (m *Manager) locations(ctx context.Context, req QueryRequest, f openFile) (string, error) {
	params := f.at()
	if req.Action == QueryReferences {
		params["context"] = map[string]any{"includeDeclaration": true}
	}
	locs, err := f.client.locations(ctx, "textDocument/"+string(req.Action), params)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, loc := range locs {
		if m.hiddenURI(req.Authorizer, loc.URI) {
			continue
		}
		lines = append(lines, m.place(loc.URI, loc.Range.Start))
	}
	heading := fmt.Sprintf("lsp %s for %s:%d:%d", req.Action, f.rel, req.Line, req.Column)
	if len(lines) == 0 {
		return heading + ": no locations found", nil
	}
	return listed(fmt.Sprintf("%s (%d results):", heading, len(lines)), lines, maxLocationsShown), nil
}

// hover shows the type and documentation of a symbol, which quote the file that
// declares it: the read rules must allow that file too.
func (m *Manager) hover(ctx context.Context, req QueryRequest, f openFile) (string, error) {
	declared, err := f.client.locations(ctx, "textDocument/definition", f.at())
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", errors.New("cannot check whether the symbol is declared in a hidden file: definition lookup failed")
	}
	for _, loc := range declared {
		if m.hiddenURI(req.Authorizer, loc.URI) {
			return "", errors.New("the symbol is declared in a file the permission rules hide")
		}
	}
	var reply struct {
		Contents json.RawMessage `json:"contents"`
	}
	if err := f.client.Call(ctx, "textDocument/hover", f.at(), &reply); err != nil {
		return "", err
	}
	text := strings.TrimSpace(printable(markedText(reply.Contents)))
	if text == "" {
		return fmt.Sprintf("lsp hover for %s:%d:%d: nothing known", f.rel, req.Line, req.Column), nil
	}
	if cut := textutil.TruncateUTF8(text, maxHoverBytes); cut != text {
		text = cut + "\n... (cut)"
	}
	return text, nil
}

// markedText joins the contents of a hover: a string, an object with a value,
// or a list of both.
func markedText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		var parts []string
		for _, item := range list {
			parts = append(parts, markedText(item))
		}
		return strings.Join(parts, "\n\n")
	}
	var marked struct {
		Value string `json:"value"`
	}
	_ = json.Unmarshal(raw, &marked)
	return marked.Value
}

// symbol is a DocumentSymbol, a SymbolInformation, a WorkspaceSymbol or a
// CallHierarchyItem, whichever a server sends.
type symbol struct {
	Name           string   `json:"name"`
	Detail         string   `json:"detail"`
	Kind           int      `json:"kind"`
	ContainerName  string   `json:"containerName"`
	URI            string   `json:"uri"`
	SelectionRange Range    `json:"selectionRange"`
	Location       Location `json:"location"`
	Children       []symbol `json:"children"`
}

// symbolKinds are the SymbolKind values of the protocol, from 1.
var symbolKinds = strings.Fields("file module namespace package class method property field constructor enum interface " +
	"function variable constant string number boolean array object key null enum-member struct event operator type-parameter")

func (s symbol) String() string {
	out := s.Name
	if s.Kind >= 1 && s.Kind <= len(symbolKinds) {
		out = symbolKinds[s.Kind-1] + " " + out
	}
	if s.Detail != "" {
		out += ": " + s.Detail
	}
	if s.ContainerName != "" {
		out += " in " + s.ContainerName
	}
	return sanitizeOneLine(out)
}

func (m *Manager) documentSymbols(ctx context.Context, _ QueryRequest, f openFile) (string, error) {
	var symbols []symbol
	params := map[string]any{"textDocument": map[string]any{"uri": f.uri}}
	if err := f.client.Call(ctx, "textDocument/documentSymbol", params, &symbols); err != nil {
		return "", err
	}
	var lines []string
	var add func(list []symbol, indent string)
	add = func(list []symbol, indent string) {
		for _, s := range list {
			at := s.SelectionRange.Start
			if s.Location.URI != "" {
				at = s.Location.Range.Start
			}
			lines = append(lines, fmt.Sprintf("%s%d:%d %s", indent, at.Line+1, at.Character+1, s))
			add(s.Children, indent+"  ")
		}
	}
	add(symbols, "")
	if len(lines) == 0 {
		return fmt.Sprintf("lsp (%s): no symbols in %s", f.server, f.rel), nil
	}
	return listed(fmt.Sprintf("symbols of %s (%d):", f.rel, len(lines)), lines, maxSymbolsShown), nil
}

func (m *Manager) workspaceSymbols(ctx context.Context, req QueryRequest, f openFile) (string, error) {
	var symbols []symbol
	if err := f.client.Call(ctx, "workspace/symbol", map[string]any{"query": req.Name}, &symbols); err != nil {
		return "", err
	}
	// The project's own symbols come before those of its dependencies.
	var own, others []string
	for _, s := range symbols {
		p, ok := m.uriPath(s.Location.URI)
		if ok && m.hidden(req.Authorizer, p) != "" {
			continue
		}
		line := m.place(s.Location.URI, s.Location.Range.Start) + " " + s.String()
		if _, inside := pathguard.LexicalRel(m.canonWorktree, p); ok && inside {
			own = append(own, line)
		} else {
			others = append(others, line)
		}
	}
	lines := append(own, others...)
	name := sanitizeOneLine(req.Name)
	if len(lines) == 0 {
		return fmt.Sprintf("lsp (%s): no symbol matches %q", f.server, name), nil
	}
	return listed(fmt.Sprintf("symbols matching %q (%d):", name, len(lines)), lines, maxLocationsShown), nil
}

// callHierarchy lists who calls the function at a position and what it calls.
func (m *Manager) callHierarchy(ctx context.Context, req QueryRequest, f openFile) (string, error) {
	var items []json.RawMessage
	if err := f.client.Call(ctx, "textDocument/prepareCallHierarchy", f.at(), &items); err != nil {
		return "", err
	}
	if len(items) == 0 {
		return fmt.Sprintf("lsp call_hierarchy for %s:%d:%d: no function there", f.rel, req.Line, req.Column), nil
	}
	// Overloads are items of their own; the first is the one the position names.
	var callee symbol
	if err := json.Unmarshal(items[0], &callee); err != nil {
		return "", fmt.Errorf("decode call hierarchy: %w", err)
	}
	params := map[string]any{"item": items[0]}
	var in []struct {
		From       symbol  `json:"from"`
		FromRanges []Range `json:"fromRanges"`
	}
	if err := f.client.Call(ctx, "callHierarchy/incomingCalls", params, &in); err != nil {
		return "", err
	}
	var out []struct {
		To symbol `json:"to"`
	}
	if err := f.client.Call(ctx, "callHierarchy/outgoingCalls", params, &out); err != nil {
		return "", err
	}

	var callers, calls []string
	for _, c := range in {
		if m.hiddenURI(req.Authorizer, c.From.URI) {
			continue
		}
		at, more := c.From.SelectionRange.Start, ""
		if len(c.FromRanges) > 0 {
			at = c.FromRanges[0].Start
		}
		if n := len(c.FromRanges) - 1; n > 0 {
			more = fmt.Sprintf(" (+%d more calls)", n)
		}
		callers = append(callers, m.place(c.From.URI, at)+" "+c.From.String()+more)
	}
	for _, c := range out {
		if !m.hiddenURI(req.Authorizer, c.To.URI) {
			calls = append(calls, m.place(c.To.URI, c.To.SelectionRange.Start)+" "+c.To.String())
		}
	}
	name := sanitizeOneLine(callee.Name)
	parts := []string{name + " is called by nothing", name + " calls nothing"}
	if len(callers) > 0 {
		parts[0] = listed(fmt.Sprintf("%s is called by (%d):", name, len(callers)), callers, maxLocationsShown)
	}
	if len(calls) > 0 {
		parts[1] = listed(fmt.Sprintf("%s calls (%d):", name, len(calls)), calls, maxLocationsShown)
	}
	return strings.Join(parts, "\n"), nil
}
