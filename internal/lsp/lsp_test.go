package lsp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// pipeTransport connects an lsp.Client to an in-memory fake JSON-RPC server via io.Pipe.
type pipeTransport struct {
	r       io.ReadCloser
	w       io.WriteCloser
	closeFn func() error
}

func (p *pipeTransport) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p *pipeTransport) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeTransport) Close() error {
	_ = p.w.Close()
	_ = p.r.Close()
	if p.closeFn != nil {
		return p.closeFn()
	}
	return nil
}

// fakeOpts shapes how the fake server behaves.
type fakeOpts struct {
	// silentAfter stops publishing diagnostics after this many document syncs (0 = never).
	silentAfter int
	// publishDelay delays every publishDiagnostics notification.
	publishDelay time.Duration
	// publishAfter holds every publishDiagnostics notification back until it is closed.
	publishAfter <-chan struct{}
	// unversioned publishes diagnostics without a document version.
	unversioned bool
	// partFirst publishes an empty list before the diagnostics, as the server of
	// TypeScript does once it has read the syntax.
	partFirst bool
	// stopReadingAfterInit makes the server stop reading stdin once initialized,
	// so every later client write blocks.
	stopReadingAfterInit bool
	// ignoreDefinition never answers textDocument/definition.
	ignoreDefinition bool
	// replies answers these methods with what the function returns: a result,
	// or an error sent as JSON-RPC error -32601.
	replies map[string]func(params json.RawMessage) any
}

type fakeLSPServer struct {
	opts fakeOpts

	mu          sync.Mutex
	events      []string
	docContents map[string]string
	docVersions map[string]int
	initOptions json.RawMessage
	syncs       int

	writeMu   sync.Mutex
	srvReader *bufio.Reader
	srvWriter io.WriteCloser
	closes    atomic.Int32
}

func startFakeLSPServer(t *testing.T) (*fakeLSPServer, io.ReadWriteCloser) {
	t.Helper()
	return startFakeServerWith(t, context.Background(), fakeOpts{})
}

// startFakeServerWith starts a fake server. Closing the returned transport
// reports ctx's error, as the real process transport does after its context
// was cancelled.
func startFakeServerWith(t *testing.T, ctx context.Context, opts fakeOpts) (*fakeLSPServer, io.ReadWriteCloser) {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	srv := &fakeLSPServer{
		opts:        opts,
		docContents: make(map[string]string),
		docVersions: make(map[string]int),
		srvReader:   bufio.NewReader(c2sR),
		srvWriter:   s2cW,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.serveLoop()
	}()

	t.Cleanup(func() {
		_ = c2sW.Close()
		_ = s2cR.Close()
		_ = s2cW.Close()
		_ = c2sR.Close()
		<-done
	})

	return srv, &pipeTransport{
		r: s2cR,
		w: c2sW,
		closeFn: func() error {
			srv.closes.Add(1)
			_ = s2cW.Close()
			_ = c2sR.Close()
			return ctx.Err()
		},
	}
}

// crash ends the server's output stream, as a crashed process would.
func (s *fakeLSPServer) crash() { _ = s.srvWriter.Close() }

func (s *fakeLSPServer) recordEvent(ev string) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *fakeLSPServer) snapshotDoc(uri string) (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docContents[uri], s.docVersions[uri]
}

func (s *fakeLSPServer) eventsCopy() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.events))
	copy(out, s.events)
	return out
}

func (s *fakeLSPServer) hasEvent(ev string) bool {
	for _, e := range s.eventsCopy() {
		if e == ev {
			return true
		}
	}
	return false
}

func (s *fakeLSPServer) writeFrame(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	frame := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(raw), string(raw))
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = io.WriteString(s.srvWriter, frame)
}

func (s *fakeLSPServer) readFrame() (map[string]json.RawMessage, bool) {
	contentLen := -1
	for {
		line, err := s.srvReader.ReadString('\n')
		if err != nil {
			return nil, false
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		if after, ok := strings.CutPrefix(strings.ToLower(trimmed), "content-length:"); ok {
			n, convErr := strconv.Atoi(strings.TrimSpace(after))
			if convErr == nil {
				contentLen = n
			}
		}
	}
	if contentLen <= 0 {
		return nil, false
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(s.srvReader, buf); err != nil {
		return nil, false
	}
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(buf, &msg); err != nil {
		return nil, false
	}
	s.recordFileEvents(msg)
	return msg, true
}

// recordFileEvents records what the server is told about files on disk.
func (s *fakeLSPServer) recordFileEvents(msg map[string]json.RawMessage) {
	switch string(msg["method"]) {
	case `"textDocument/didClose"`:
		s.recordEvent("didClose")
	case `"workspace/didChangeWatchedFiles"`:
		var params struct {
			Changes []struct {
				URI  string `json:"uri"`
				Type int    `json:"type"`
			} `json:"changes"`
		}
		_ = json.Unmarshal(msg["params"], &params)
		for _, c := range params.Changes {
			s.recordEvent(fmt.Sprintf("disk %s %d", path.Base(c.URI), c.Type))
		}
	}
}

func (s *fakeLSPServer) serveLoop() {
	for {
		msg, ok := s.readFrame()
		if !ok {
			return
		}
		var method string
		if rawM, hasM := msg["method"]; hasM {
			_ = json.Unmarshal(rawM, &method)
		}
		rawID, hasID := msg["id"]

		// Client response to a server-initiated request (e.g. workspace/configuration).
		if hasID && method == "" {
			s.recordEvent("client_response")
			continue
		}

		if s.answerScripted(method, rawID, msg["params"]) {
			continue
		}

		switch method {
		case "initialize":
			s.initialize(rawID, msg["params"])

		case "initialized":
			s.recordEvent("initialized")
			if s.opts.stopReadingAfterInit {
				return
			}

		case "textDocument/didOpen":
			var params struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
					Text    string `json:"text"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg["params"], &params)
			s.recordEvent("didOpen")
			s.handleDocSync(params.TextDocument.URI, params.TextDocument.Version, params.TextDocument.Text)

		case "textDocument/didChange":
			var params struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
				} `json:"textDocument"`
				ContentChanges []struct {
					Text string `json:"text"`
				} `json:"contentChanges"`
			}
			_ = json.Unmarshal(msg["params"], &params)
			s.recordEvent("didChange")
			text := ""
			if len(params.ContentChanges) > 0 {
				text = params.ContentChanges[0].Text
			}
			s.handleDocSync(params.TextDocument.URI, params.TextDocument.Version, text)

		case "textDocument/definition":
			if s.opts.ignoreDefinition {
				s.recordEvent("definition_ignored")
				continue
			}
			var params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg["params"], &params)
			// Return LocationLink array to verify both LocationLink and Location support.
			s.writeFrame(map[string]any{
				"jsonrpc": "2.0",
				"id":      rawID,
				"result": []map[string]any{
					{
						"targetUri": params.TextDocument.URI,
						"targetSelectionRange": map[string]any{
							"start": map[string]int{"line": 1, "character": 5},
							"end":   map[string]int{"line": 1, "character": 8},
						},
					},
				},
			})

		case "textDocument/references":
			var params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg["params"], &params)
			s.writeFrame(map[string]any{
				"jsonrpc": "2.0",
				"id":      rawID,
				"result": []map[string]any{
					{
						"uri": params.TextDocument.URI,
						"range": map[string]any{
							"start": map[string]int{"line": 1, "character": 5},
							"end":   map[string]int{"line": 1, "character": 8},
						},
					},
					{
						"uri": params.TextDocument.URI,
						"range": map[string]any{
							"start": map[string]int{"line": 4, "character": 9},
							"end":   map[string]int{"line": 4, "character": 12},
						},
					},
				},
			})

		case "$/cancelRequest":
			s.recordEvent("$/cancelRequest")

		case "shutdown":
			s.recordEvent("shutdown")
			s.writeFrame(map[string]any{
				"jsonrpc": "2.0",
				"id":      rawID,
				"result":  nil,
			})

		case "exit":
			s.recordEvent("exit")
			_ = s.srvWriter.Close()
			return
		}
	}
}

// answerScripted answers a method of opts.replies.
func (s *fakeLSPServer) answerScripted(method string, id, params json.RawMessage) bool {
	reply := s.opts.replies[method]
	if reply == nil {
		return false
	}
	s.recordEvent(method)
	answer := map[string]any{"jsonrpc": "2.0", "id": id, "result": nil}
	switch result := reply(params).(type) {
	case nil:
	case error:
		delete(answer, "result")
		answer["error"] = map[string]any{"code": -32601, "message": result.Error()}
	default:
		answer["result"] = result
	}
	s.writeFrame(answer)
	return true
}

func (s *fakeLSPServer) initialize(rawID, raw json.RawMessage) {
	s.recordEvent("initialize")
	var params struct {
		InitializationOptions json.RawMessage `json:"initializationOptions"`
	}
	_ = json.Unmarshal(raw, &params)
	s.mu.Lock()
	s.initOptions = params.InitializationOptions
	s.mu.Unlock()
	// Send a server->client request before replying to initialize to ensure
	// the client multiplexes bidirectional requests without deadlocking.
	s.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      9001,
		"method":  "workspace/configuration",
		"params": map[string]any{
			"items": []map[string]any{{"section": "gopls"}},
		},
	})
	s.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      rawID,
		"result": map[string]any{
			"capabilities": map[string]any{
				"textDocumentSync":   1,
				"definitionProvider": true,
				"referencesProvider": true,
			},
		},
	})
}

func (s *fakeLSPServer) handleDocSync(uri string, version int, text string) {
	s.mu.Lock()
	s.docContents[uri] = text
	s.docVersions[uri] = version
	s.syncs++
	silent := s.opts.silentAfter > 0 && s.syncs > s.opts.silentAfter
	s.mu.Unlock()
	if silent {
		return
	}

	var diags []map[string]any
	lines := strings.Split(text, "\n")
	for idx, line := range lines {
		if col := strings.Index(line, "undefinedIdent"); col >= 0 {
			diags = append(diags, map[string]any{
				"range": map[string]any{
					"start": map[string]int{"line": idx, "character": col},
					"end":   map[string]int{"line": idx, "character": col + len("undefinedIdent")},
				},
				"severity": 1,
				"source":   "fake-gopls",
				"message":  "undefined: undefinedIdent",
			})
		}
	}
	params := map[string]any{
		"uri":         uri,
		"diagnostics": diags,
	}
	if !s.opts.unversioned {
		params["version"] = version
	}
	send := func(params map[string]any) {
		s.writeFrame(map[string]any{
			"jsonrpc": "2.0",
			"method":  "textDocument/publishDiagnostics",
			"params":  params,
		})
	}
	if s.opts.partFirst {
		send(map[string]any{"uri": uri, "diagnostics": []any{}})
	}
	publish := func() { send(params) }
	if s.opts.publishAfter != nil {
		go func() {
			<-s.opts.publishAfter
			publish()
		}()
		return
	}
	if s.opts.publishDelay > 0 {
		time.AfterFunc(s.opts.publishDelay, publish)
		return
	}
	publish()
}

// lspTestEnv is a workspace with a fake-server Manager.
type lspTestEnv struct {
	ws      config.WorkspacePaths
	wsRoot  *os.Root
	mgr     *lsp.Manager
	spawns  atomic.Int32
	hintsMu sync.Mutex
	hints   []string

	srvMu   sync.Mutex
	servers []*fakeLSPServer
}

type lspEnvOptions struct {
	cfg          *config.Config
	fake         fakeOpts
	approver     lsp.Approver
	diagWait     time.Duration
	callWait     time.Duration
	starter      lsp.Starter
	lookPath     func(string) (string, error)
	ws           *config.WorkspacePaths
	mainWorktree string
}

func newLSPWorkspace(t *testing.T) config.WorkspacePaths {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeKode, 0o700); err != nil {
		t.Fatal(err)
	}
	ws, err := config.ResolveWorkspace(repoDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

// fakeLookPath finds every catalog server under /usr/local/bin.
func fakeLookPath(bin string) (string, error) {
	return "/usr/local/bin/" + bin, nil
}

func newLSPTestEnv(t *testing.T, o lspEnvOptions) *lspTestEnv {
	t.Helper()
	env := &lspTestEnv{}
	if o.ws != nil {
		env.ws = *o.ws
	} else {
		env.ws = newLSPWorkspace(t)
	}
	wsRoot, err := os.OpenRoot(env.ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })
	env.wsRoot = wsRoot

	cfg := config.DefaultConfig()
	if o.cfg != nil {
		cfg = *o.cfg
	}
	starter := o.starter
	if starter == nil {
		starter = func(ctx context.Context, _ lsp.ServerSpec, _ string, _ []string) (io.ReadWriteCloser, error) {
			env.spawns.Add(1)
			srv, tr := startFakeServerWith(t, ctx, o.fake)
			env.srvMu.Lock()
			env.servers = append(env.servers, srv)
			env.srvMu.Unlock()
			return tr, nil
		}
	}
	lookPath := o.lookPath
	if lookPath == nil {
		lookPath = fakeLookPath
	}
	mgr, err := lsp.NewManager(lsp.ManagerOptions{
		Config:        cfg,
		Workspace:     env.ws,
		WorkspaceRoot: wsRoot,
		LookPath:      lookPath,
		MainWorktree:  o.mainWorktree,
		Starter:       starter,
		DiagWait:      o.diagWait,
		CallWait:      o.callWait,
		Approver:      o.approver,
		OnHint: func(h string) {
			env.hintsMu.Lock()
			env.hints = append(env.hints, h)
			env.hintsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	env.mgr = mgr
	return env
}

func (e *lspTestEnv) hintsCopy() []string {
	e.hintsMu.Lock()
	defer e.hintsMu.Unlock()
	return append([]string(nil), e.hints...)
}

func (e *lspTestEnv) server(i int) *fakeLSPServer {
	e.srvMu.Lock()
	defer e.srvMu.Unlock()
	return e.servers[i]
}

func (e *lspTestEnv) writeFile(t *testing.T, rel, content string) {
	t.Helper()
	full := filepath.Join(e.ws.WorktreeRoot, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// postEdit writes content to rel, as edit_file does, then asks for diagnostics.
func (e *lspTestEnv) postEdit(t *testing.T, ctx context.Context, rel, content string) string {
	t.Helper()
	e.writeFile(t, rel, content)
	out, _, err := e.mgr.PostEditDiagnostics(ctx, rel, content)
	if err != nil {
		t.Fatalf("PostEditDiagnostics(%s): %v", rel, err)
	}
	return out
}

func (e *lspTestEnv) uri(rel string) string {
	return lsp.FileURI(filepath.Join(e.ws.WorktreeRoot, rel))
}

type fakeLSPApprover struct {
	canAnswer bool
	answer    bool
	calls     atomic.Int32
	mu        sync.Mutex
	last      ui.LanguageServerPrompt
}

func (a *fakeLSPApprover) CanAnswer() bool { return a.canAnswer }
func (a *fakeLSPApprover) ApproveLanguageServers(_ context.Context, req ui.LanguageServerPrompt) (bool, error) {
	a.calls.Add(1)
	a.mu.Lock()
	a.last = req
	a.mu.Unlock()
	return a.answer, nil
}

// within fails the test when fn does not return within d.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A background task may ask nobody, and does not decide for the session.
func TestBackgroundTaskLeavesTrustToTheSession(t *testing.T) {
	t.Parallel()
	appr := &fakeLSPApprover{canAnswer: true, answer: true}
	env := newLSPTestEnv(t, lspEnvOptions{approver: appr})
	_ = env.postEdit(t, ui.WithoutUser(t.Context()), "src/lib.rs", "fn main() {}\n")
	if asks, spawns := appr.calls.Load(), env.spawns.Load(); asks != 0 || spawns != 0 {
		t.Fatalf("in the background: asks=%d spawns=%d", asks, spawns)
	}
	_ = env.postEdit(t, t.Context(), "src/lib.rs", "fn main() { }\n")
	if asks, spawns := appr.calls.Load(), env.spawns.Load(); asks != 1 || spawns != 1 {
		t.Fatalf("then: asks=%d spawns=%d, want 1 and 1", asks, spawns)
	}
}

func TestOnlyTrustedProjectsStartServersThatRunRepositoryCode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no one to ask skips with one hint per language", func(t *testing.T) {
		t.Parallel()
		env := newLSPTestEnv(t, lspEnvOptions{})
		_ = env.postEdit(t, ctx, "src/lib.rs", "fn main() {}\n")
		_ = env.postEdit(t, ctx, "src/lib.rs", "fn main() { }\n")
		_ = env.postEdit(t, ctx, "app.py", "x = 1\n")
		if n := env.spawns.Load(); n != 0 {
			t.Fatalf("untrusted project spawned %d servers", n)
		}
		hints := env.hintsCopy()
		if len(hints) != 2 || !strings.Contains(hints[0], "rust-analyzer not started") || !strings.Contains(hints[1], "pyright-langserver not started") {
			t.Fatalf("want one untrusted hint per language, got %q", hints)
		}
		out, err := env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: "src/lib.rs"})
		if err != nil || !strings.Contains(out, "not trusted") {
			t.Fatalf("Query on untrusted rust = (%q, %v)", out, err)
		}
	})

	t.Run("a refusal holds for the session", func(t *testing.T) {
		t.Parallel()
		appr := &fakeLSPApprover{canAnswer: true, answer: false}
		env := newLSPTestEnv(t, lspEnvOptions{approver: appr})
		_ = env.postEdit(t, ctx, "src/lib.rs", "fn main() {}\n")
		_ = env.postEdit(t, ctx, "src/lib.rs", "fn main() { }\n")
		_ = env.postEdit(t, ctx, "app.ts", "let x = 1\n")
		if n := appr.calls.Load(); n != 1 {
			t.Fatalf("asked %d times, want once", n)
		}
		if n := env.spawns.Load(); n != 0 {
			t.Fatalf("refused project spawned %d servers", n)
		}
		if _, err := os.Stat(config.LanguageServerTrustPath(env.ws)); !os.IsNotExist(err) {
			t.Fatalf("a refusal must not be saved: stat err=%v", err)
		}
	})

	t.Run("trust is asked once, saved, and rust-analyzer never runs build scripts", func(t *testing.T) {
		t.Parallel()
		appr := &fakeLSPApprover{canAnswer: true, answer: true}
		ws := newLSPWorkspace(t)
		env := newLSPTestEnv(t, lspEnvOptions{approver: appr, ws: &ws})
		_ = env.postEdit(t, ctx, "src/lib.rs", "fn main() {}\n")
		if n := env.spawns.Load(); n != 1 || appr.calls.Load() != 1 {
			t.Fatalf("spawns=%d asks=%d, want 1 and 1", n, appr.calls.Load())
		}
		appr.mu.Lock()
		prompt := appr.last
		appr.mu.Unlock()
		if prompt.Server != "rust-analyzer" || prompt.Binary != "/usr/local/bin/rust-analyzer" || prompt.WorktreeRoot != ws.WorktreeRoot {
			t.Errorf("prompt = %+v", prompt)
		}

		srv := env.server(0)
		srv.mu.Lock()
		var initOpts struct {
			Cargo struct {
				BuildScripts struct {
					Enable *bool `json:"enable"`
				} `json:"buildScripts"`
			} `json:"cargo"`
			ProcMacro struct {
				Enable *bool `json:"enable"`
			} `json:"procMacro"`
			CheckOnSave *bool `json:"checkOnSave"`
		}
		err := json.Unmarshal(srv.initOptions, &initOpts)
		srv.mu.Unlock()
		if err != nil || initOpts.Cargo.BuildScripts.Enable == nil || *initOpts.Cargo.BuildScripts.Enable ||
			initOpts.ProcMacro.Enable == nil || *initOpts.ProcMacro.Enable ||
			initOpts.CheckOnSave == nil || *initOpts.CheckOnSave {
			t.Fatalf("rust-analyzer initializationOptions must disable build scripts, proc macros and cargo check, got %s (%v)", srv.initOptions, err)
		}

		info, err := os.Stat(config.LanguageServerTrustPath(ws))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("trust record: info=%v err=%v, want a 0600 file", info, err)
		}

		// A new session in the same project finds the saved trust and does not ask.
		appr2 := &fakeLSPApprover{canAnswer: true, answer: false}
		env2 := newLSPTestEnv(t, lspEnvOptions{approver: appr2, ws: &ws})
		_ = env2.postEdit(t, ctx, "app.py", "x = 1\n")
		if env2.spawns.Load() != 1 || appr2.calls.Load() != 0 {
			t.Fatalf("saved trust: spawns=%d asks=%d, want 1 and 0", env2.spawns.Load(), appr2.calls.Load())
		}
	})

	t.Run("gopls starts without asking", func(t *testing.T) {
		t.Parallel()
		appr := &fakeLSPApprover{canAnswer: true, answer: false}
		env := newLSPTestEnv(t, lspEnvOptions{approver: appr})
		_ = env.postEdit(t, ctx, "main.go", "package main\n")
		if env.spawns.Load() != 1 || appr.calls.Load() != 0 {
			t.Fatalf("gopls: spawns=%d asks=%d, want 1 and 0", env.spawns.Load(), appr.calls.Load())
		}
		// A successful start is shown by /lsp only, never as a hint.
		_ = env.postEdit(t, ctx, "main.go", "package main\n\nvar x = 1\n")
		if hints := env.hintsCopy(); len(hints) != 0 {
			t.Fatalf("hints = %q, want none for a server that started", hints)
		}
	})
}

func TestDisabledLanguageServersNeverSpawnAndKeepTheToolList(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	cfg.LSP.Enabled = false
	env := newLSPTestEnv(t, lspEnvOptions{cfg: &cfg})
	ctx := context.Background()

	if out := env.postEdit(t, ctx, "main.go", "package main\n"); out != "" {
		t.Fatalf("disabled lsp produced diagnostics output %q", out)
	}
	out, err := env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: "main.go"})
	if err != nil || !strings.Contains(out, "lsp.enabled is false") {
		t.Fatalf("Query with lsp disabled = (%q, %v)", out, err)
	}
	if n := env.spawns.Load(); n != 0 {
		t.Fatalf("disabled lsp spawned %d servers", n)
	}
	toolList, err := lsp.NewProvider(env.mgr, nil, nil).Tools(ctx)
	if err != nil || len(toolList) != 2 || toolList[0].Spec().Name != "lsp_query" || toolList[1].Spec().Name != "lsp_edit" {
		t.Fatalf("tool list must not depend on lsp.enabled: %v %v", toolList, err)
	}
}

func TestStartingOrHungServerDoesNotBlockEditsStatusOrRestart(t *testing.T) {
	t.Parallel()

	t.Run("slow start", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		defer close(release)
		var env *lspTestEnv
		env = newLSPTestEnv(t, lspEnvOptions{
			starter: func(ctx context.Context, _ lsp.ServerSpec, _ string, _ []string) (io.ReadWriteCloser, error) {
				env.spawns.Add(1)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil, fmt.Errorf("start aborted")
			},
		})
		env.writeFile(t, "main.go", "package main\n")

		editCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		within(t, 2*time.Second, "PostEditDiagnostics during a slow start", func() {
			_, _, _ = env.mgr.PostEditDiagnostics(editCtx, "main.go", "package main\n")
		})
		waitFor(t, "spawn", func() bool { return env.spawns.Load() == 1 })
		within(t, time.Second, "Status during a slow start", func() { _ = env.mgr.Status() })
		within(t, 2*time.Second, "Restart during a slow start", func() {
			if err := env.mgr.Restart(); err != nil {
				t.Errorf("Restart: %v", err)
			}
		})
	})

	t.Run("server stops reading stdin", func(t *testing.T) {
		t.Parallel()
		env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{stopReadingAfterInit: true}, diagWait: 10 * time.Millisecond, callWait: 150 * time.Millisecond})
		ctx := context.Background()
		// Start the server; the first sync after initialize already blocks in the writer.
		env.writeFile(t, "main.go", "package main\n")
		within(t, 3*time.Second, "first PostEditDiagnostics against a server that stopped reading", func() {
			_, _, _ = env.mgr.PostEditDiagnostics(ctx, "main.go", "package main\n")
		})
		// Fill the write queue with large documents; every call must still end on time.
		big := "package main\n\n// " + strings.Repeat("x", 64<<10) + "\n"
		for i := range 70 {
			rel := fmt.Sprintf("f%02d.go", i)
			env.writeFile(t, rel, big)
			within(t, 3*time.Second, "PostEditDiagnostics with a full write queue", func() {
				_, _, _ = env.mgr.PostEditDiagnostics(ctx, rel, big)
			})
		}
		within(t, 3*time.Second, "definition against a server that stopped reading", func() {
			_, _ = env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDefinition, Path: "main.go", Line: 1, Column: 1})
		})
		within(t, 3*time.Second, "Restart against a server that stopped reading", func() { _ = env.mgr.Restart() })
	})
}

func TestStaleDiagnosticsAreNeverReportedAsCurrent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("versioned", func(t *testing.T) {
		t.Parallel()
		env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{silentAfter: 1}, diagWait: 200 * time.Millisecond})
		first := env.postEdit(t, ctx, "main.go", "package main\n\nvar x = undefinedIdent\n")
		if !strings.Contains(first, "undefined: undefinedIdent") {
			t.Fatalf("first edit output = %q, want the error", first)
		}
		// The server never publishes for the fix; the old error must not come back as current.
		second := env.postEdit(t, ctx, "main.go", "package main\n\nvar x = 1\n")
		if strings.Contains(second, "undefinedIdent") || !strings.Contains(second, "diagnostics pending (gopls slower than 200ms)") {
			t.Fatalf("second edit output = %q, want a pending note and no stale error", second)
		}
	})

	t.Run("unversioned publishes count only after the change was sent", func(t *testing.T) {
		t.Parallel()
		env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{unversioned: true, silentAfter: 1}, diagWait: 2 * time.Second})
		first := env.postEdit(t, ctx, "main.go", "package main\n\nvar x = undefinedIdent\n")
		if !strings.Contains(first, "undefined: undefinedIdent") {
			t.Fatalf("first edit output = %q, want the error", first)
		}
		second := env.postEdit(t, ctx, "main.go", "package main\n\nvar x = 1\n")
		if strings.Contains(second, "undefinedIdent") || !strings.Contains(second, "pending") {
			t.Fatalf("second edit output = %q, want a pending note and no stale error", second)
		}
	})

	// An edit that broke the code was called clean, for the errors came a tenth of a second later.
	t.Run("the first part of them is not taken for all", func(t *testing.T) {
		t.Parallel()
		env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{unversioned: true, partFirst: true, publishDelay: 100 * time.Millisecond}, diagWait: 5 * time.Second})
		if out := env.postEdit(t, ctx, "main.go", "package main\n\nvar x = undefinedIdent\n"); !strings.Contains(out, "undefined: undefinedIdent") {
			t.Fatalf("edit output = %q, want the error", out)
		}
	})
}

func TestPostEditNeverSendsContentOlderThanDisk(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{})
	ctx := context.Background()
	newer := "package main\n\nvar x = 2\n"
	_ = env.postEdit(t, ctx, "main.go", newer)

	// A slower caller still holding an earlier write's content arrives last.
	out, _, err := env.mgr.PostEditDiagnostics(ctx, "main.go", "package main\n\nvar x = 1\n")
	if err != nil || out != "" {
		t.Fatalf("stale PostEditDiagnostics = (%q, %v), want a silent skip", out, err)
	}
	text, ver := env.server(0).snapshotDoc(env.uri("main.go"))
	if text != newer || ver != 1 {
		t.Fatalf("server has version %d %q, want version 1 with the newer content", ver, text)
	}
}

func TestQuerySyncsDiskChangesAndWaitsForTheQueriedFile(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{publishDelay: 100 * time.Millisecond}, diagWait: 2 * time.Second})
	ctx := context.Background()
	query := func(rel string) string {
		t.Helper()
		out, err := env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: rel})
		if err != nil {
			t.Fatalf("Query(%s): %v", rel, err)
		}
		return out
	}

	env.writeFile(t, "a.go", "package main\n")
	if out := query("a.go"); !strings.Contains(out, "0 diagnostics in a.go") {
		t.Fatalf("clean a.go = %q", out)
	}
	// b.go is new to the server while a.go is already open: its diagnostics
	// must be waited for, not reported as zero.
	env.writeFile(t, "b.go", "package main\n\nvar y = undefinedIdent\n")
	if out := query("b.go"); !strings.Contains(out, "undefined: undefinedIdent") {
		t.Fatalf("newly opened b.go = %q, want its error", out)
	}
	// a.go changes on disk outside edit_file: the server must get the new content.
	changed := "package main\n\nvar z = undefinedIdent\n"
	env.writeFile(t, "a.go", changed)
	if out := query("a.go"); !strings.Contains(out, "a.go:3:9: [error] undefined: undefinedIdent") {
		t.Fatalf("a.go after a disk change = %q, want its new error", out)
	}
	if text, ver := env.server(0).snapshotDoc(env.uri("a.go")); text != changed || ver != 2 {
		t.Fatalf("server a.go = version %d %q, want version 2 with the disk content", ver, text)
	}
	// Unchanged content is not resent and its diagnostics come back at once.
	if out := query("a.go"); !strings.Contains(out, "undefined: undefinedIdent") {
		t.Fatalf("repeat query = %q", out)
	}
	if _, ver := env.server(0).snapshotDoc(env.uri("a.go")); ver != 2 {
		t.Fatalf("unchanged a.go was resent as version %d", ver)
	}
}

// onceItWaits calls do as soon as the goroutine of the test waits for diagnostics, however
// long it takes to get there.
func onceItWaits(t *testing.T, do func()) {
	t.Helper()
	own := make([]byte, 64)
	own = own[:runtime.Stack(own, false)]
	name, _, _ := bytes.Cut(own, []byte("["))
	waits := append(bytes.Clone(name), "[select"...) // goroutine 42 [select
	go func() {
		for all := make([]byte, 4<<20); t.Context().Err() == nil; time.Sleep(time.Millisecond) {
			for stack := range bytes.SplitSeq(all[:runtime.Stack(all, true)], []byte("\n\n")) {
				if bytes.HasPrefix(stack, waits) && bytes.Contains(stack, []byte("waitDiagnostics")) {
					do()
					return
				}
			}
		}
	}()
}

func TestQueryWaitsForDiagnosticsAPostEditWaitGaveUpOn(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{publishAfter: ready}, diagWait: time.Minute, callWait: time.Minute})
	src := "package main\n\nvar x = undefinedIdent\n"
	edit, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	onceItWaits(t, giveUp)
	if out := env.postEdit(t, edit, "main.go", src); !strings.Contains(out, "pending") {
		t.Fatalf("post-edit output = %q, want a pending note from the slow server", out)
	}
	onceItWaits(t, func() { close(ready) })
	out, err := env.mgr.Query(t.Context(), lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: "main.go"})
	if err != nil || !strings.Contains(out, "undefined: undefinedIdent") {
		t.Fatalf("Query = (%q, %v), want the diagnostics that arrived after the post-edit wait", out, err)
	}
}

func TestQueryRejectsBadArgumentsBeforeStartingAServer(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{})
	env.writeFile(t, "main.go", "package main\n")
	ctx := context.Background()
	for _, req := range []lsp.QueryRequest{
		{Action: "hover", Path: "main.go"},
		{Action: lsp.QueryDefinition, Path: "main.go", Line: 40, Column: 1},
		{Action: lsp.QueryReferences, Path: "main.go", Line: 1, Column: 0},
	} {
		if _, err := env.mgr.Query(ctx, req); err == nil {
			t.Errorf("Query(%+v) succeeded, want an argument error", req)
		}
	}
	if n := env.spawns.Load(); n != 0 {
		t.Fatalf("bad queries started %d servers, want none", n)
	}
}

func TestCrashedServerIsReapedAndRestartedAtMostOnce(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{})
	ctx := context.Background()
	running := func() bool {
		for _, st := range env.mgr.Status() {
			if st.Language == "go" {
				return st.Running
			}
		}
		return false
	}

	_ = env.postEdit(t, ctx, "main.go", "package main\n")
	env.server(0).crash()
	waitFor(t, "first crash", func() bool { return !running() })
	_ = env.postEdit(t, ctx, "main.go", "package main\n\nvar a = 1\n")
	if n := env.spawns.Load(); n != 2 {
		t.Fatalf("spawns after one crash = %d, want 2 (one automatic restart)", n)
	}
	if env.server(0).closes.Load() == 0 {
		t.Fatalf("crashed server was not reaped")
	}

	env.server(1).crash()
	waitFor(t, "second crash", func() bool { return !running() })
	_ = env.postEdit(t, ctx, "main.go", "package main\n\nvar a = 2\n")
	_ = env.postEdit(t, ctx, "main.go", "package main\n\nvar a = 3\n")
	if n := env.spawns.Load(); n != 2 {
		t.Fatalf("spawns after a second crash = %d, want no further restart", n)
	}
	if env.server(1).closes.Load() == 0 {
		t.Fatalf("second crashed server was not reaped")
	}
	_, err := env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: "main.go"})
	if err == nil || !strings.Contains(err.Error(), "server crashed; run /lsp restart") {
		t.Fatalf("Query after repeated crashes = %v, want the crash message", err)
	}
	var crashHints int
	for _, h := range env.hintsCopy() {
		if strings.Contains(h, "crashed") {
			crashHints++
		}
	}
	if crashHints != 1 {
		t.Fatalf("crash hints = %d (%q), want 1", crashHints, env.hintsCopy())
	}

	if err := env.mgr.Restart(); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	_ = env.postEdit(t, ctx, "main.go", "package main\n\nvar a = 4\n")
	if n := env.spawns.Load(); n != 3 {
		t.Fatalf("spawns after Restart = %d, want 3", n)
	}
}

func TestFailedStartStaysDownUntilRestart(t *testing.T) {
	t.Parallel()
	var env *lspTestEnv
	env = newLSPTestEnv(t, lspEnvOptions{
		starter: func(context.Context, lsp.ServerSpec, string, []string) (io.ReadWriteCloser, error) {
			env.spawns.Add(1)
			return nil, fmt.Errorf("exec format error")
		},
	})
	ctx := context.Background()
	for i := range 3 {
		_ = env.postEdit(t, ctx, "main.go", fmt.Sprintf("package main\n\nvar a = %d\n", i))
	}
	if n := env.spawns.Load(); n != 1 {
		t.Fatalf("failed start retried: %d attempts", n)
	}
	hints := env.hintsCopy()
	if len(hints) != 1 || !strings.Contains(hints[0], "gopls failed to start") || !strings.Contains(hints[0], "exec format error") {
		t.Fatalf("hints = %q, want one failure hint with the error", hints)
	}
	var stErr string
	for _, st := range env.mgr.Status() {
		if st.Language == "go" {
			stErr = st.Error
		}
	}
	if !strings.Contains(stErr, "failed to start") {
		t.Fatalf("Status error = %q", stErr)
	}
	if err := env.mgr.Restart(); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	_ = env.postEdit(t, ctx, "main.go", "package main\n")
	if n := env.spawns.Load(); n != 2 {
		t.Fatalf("attempts after Restart = %d, want 2", n)
	}
}

func TestServerBinaryRunsUnderTheNamePATHGave(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	realPath := filepath.Join(outside, "toolchain-shim")
	if err := os.WriteFile(realPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(outside, "gopls")
	if err := os.Symlink(realPath, shim); err != nil {
		t.Fatal(err)
	}

	var gotPath atomic.Value
	env := newLSPTestEnv(t, lspEnvOptions{
		lookPath: func(bin string) (string, error) {
			if bin == "gopls" {
				return shim, nil
			}
			return "", os.ErrNotExist
		},
		starter: func(ctx context.Context, spec lsp.ServerSpec, _ string, _ []string) (io.ReadWriteCloser, error) {
			gotPath.Store(spec.BinaryPath)
			_, tr := startFakeServerWith(t, ctx, fakeOpts{})
			return tr, nil
		},
	})
	_ = env.postEdit(t, context.Background(), "main.go", "package main\n")
	if got, _ := gotPath.Load().(string); got != shim {
		t.Fatalf("started %q, want the PATH entry %q (a shim dispatches on its own name)", got, shim)
	}

	// A PATH entry inside the worktree is refused even when it links outside.
	ws := newLSPWorkspace(t)
	inRepo := filepath.Join(ws.WorktreeRoot, "bin", "gopls")
	if err := os.MkdirAll(filepath.Dir(inRepo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realPath, inRepo); err != nil {
		t.Fatal(err)
	}
	var lookups atomic.Int32
	env2 := newLSPTestEnv(t, lspEnvOptions{
		ws: &ws,
		lookPath: func(bin string) (string, error) {
			lookups.Add(1)
			if bin == "gopls" {
				return inRepo, nil
			}
			return "", os.ErrNotExist
		},
	})
	_ = env2.postEdit(t, context.Background(), "main.go", "package main\n")
	_ = env2.postEdit(t, context.Background(), "main.go", "package main\n\nvar a = 1\n")
	if n := env2.spawns.Load(); n != 0 {
		t.Fatalf("spawned a server whose PATH entry lies inside the worktree")
	}
	if n := lookups.Load(); n != 1 {
		t.Fatalf("PATH looked up %d times, want the miss cached until Restart", n)
	}
}

func TestRestartShutsServersDownPolitelyWithoutReportingItsOwnCancel(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{})
	_ = env.postEdit(t, context.Background(), "main.go", "package main\n")
	if err := env.mgr.Restart(); err != nil {
		t.Fatalf("Restart returned %v, want nil", err)
	}
	srv := env.server(0)
	if !srv.hasEvent("shutdown") || !srv.hasEvent("exit") {
		t.Fatalf("server events = %v, want shutdown and exit", srv.eventsCopy())
	}
}

func TestDefinitionTimesOutAndCancelsTheRequest(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{fake: fakeOpts{ignoreDefinition: true}, callWait: 200 * time.Millisecond})
	env.writeFile(t, "main.go", "package main\n\nfunc main() {}\n")
	var err error
	within(t, 3*time.Second, "definition against a server that never answers", func() {
		_, err = env.mgr.Query(context.Background(), lsp.QueryRequest{Action: lsp.QueryDefinition, Path: "main.go", Line: 3, Column: 6})
	})
	if err == nil || !strings.Contains(err.Error(), "did not answer definition") {
		t.Fatalf("Query error = %v, want a timeout message", err)
	}
	waitFor(t, "$/cancelRequest", func() bool { return env.server(0).hasEvent("$/cancelRequest") })
}

// scriptedStream feeds fixed server output and then stays open, like a live
// server that has gone quiet.
type scriptedStream struct {
	*io.PipeReader
}

func (scriptedStream) Write(b []byte) (int, error) { return len(b), nil }

func TestFrameHeaderWithoutBlankLineEndsTheStream(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	header := "Content-Length: 2\r\n" + strings.Repeat("X-Padding: y\r\n", 30)
	go func() { _, _ = io.WriteString(pw, header+"{}") }()
	c := lsp.NewClient(scriptedStream{pr})
	t.Cleanup(func() { _ = c.Close() })
	waitFor(t, "the reader to reject the unterminated header", c.Dead)
}
func TestEditHookReformatThenLSPSyncPipelineAndLSPQueryTool(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeKode, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeKode, ".env"), []byte("KODE_API_KEY=sk-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pkgDir := filepath.Join(repoDir, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initialGo := "package pkg\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"
	if err := os.WriteFile(filepath.Join(pkgDir, "calc.go"), []byte(initialGo), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := config.ResolveWorkspace(repoDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	fakeSrv, transport := startFakeLSPServer(t)

	var orderMu sync.Mutex
	var pipelineOrder []string
	recordStep := func(step string) {
		orderMu.Lock()
		pipelineOrder = append(pipelineOrder, step)
		orderMu.Unlock()
	}

	mgr, err := lsp.NewManager(lsp.ManagerOptions{
		Config:        config.DefaultConfig(),
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		LookPath: func(bin string) (string, error) {
			if bin == "gopls" {
				return "/usr/local/bin/gopls", nil
			}
			return "", os.ErrNotExist
		},
		Starter: func(_ context.Context, spec lsp.ServerSpec, _ string, _ []string) (io.ReadWriteCloser, error) {
			if spec.Binary != "gopls" {
				return nil, fmt.Errorf("unexpected server %s", spec.Binary)
			}
			recordStep("lsp_spawn")
			return transport, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	cfg := config.DefaultConfig()
	cfg.Permissions.DefaultMode = "acceptEdits"
	cfg.Hooks.PostEdit = []config.PostEditHook{
		{
			Name:    "fake-gofmt",
			Glob:    "*.go",
			Command: []string{"fake-gofmt", "{file}"},
		},
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:           cfg.Permissions,
		WorktreeRoot:     ws.WorktreeRoot,
		HomeKodeDir:      ws.HomeDir,
		SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		SandboxStatus: sandbox.Status{Available: true, Backend: "fake"},
		// Fake hook runner prepends a header line on disk (shifting line numbers by +1)
		// so we can prove LSP receives post-hook content B rather than pre-hook content A.
		Runner: func(_ context.Context, spec procgroup.Spec, _ *sandbox.Policy) (procgroup.Result, error) {
			recordStep("hook_reformat")
			target := filepath.Join(spec.Dir, spec.Args[len(spec.Args)-1])
			raw, rErr := os.ReadFile(target)
			if rErr != nil {
				return procgroup.Result{ExitCode: 1}, rErr
			}
			if !strings.HasPrefix(string(raw), "// formatted by hook\n") {
				reformatted := "// formatted by hook\n" + string(raw)
				_ = os.WriteFile(target, []byte(reformatted), 0o644)
			}
			return procgroup.Result{ExitCode: 0}, nil
		},
		PostEditDiagnostics: func(ctx context.Context, relPath, formattedContent string) (string, int, error) {
			recordStep("lsp_sync")
			return mgr.PostEditDiagnostics(ctx, relPath, formattedContent)
		},
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	if err := reg.RegisterProvider(context.Background(), lsp.NewProvider(mgr, nil, reg.ChangeFiles)); err != nil {
		t.Fatalf("RegisterProvider(lsp): %v", err)
	}

	ctx := context.Background()

	// 1. Read pkg/calc.go first (satisfies read-before-edit).
	readOut, err := reg.Execute(ctx, "read_file", json.RawMessage(`{"path":"pkg/calc.go"}`))
	if err != nil || readOut.IsError {
		t.Fatalf("read_file: %+v %v", readOut, err)
	}

	// 2. Edit 1 introduces undefinedIdent on pre-hook line 3, which fake-gofmt shifts to line 4.
	edit1Args, _ := json.Marshal(map[string]any{
		"path":     "pkg/calc.go",
		"old_text": "return a + b",
		"new_text": "return a + undefinedIdent",
	})
	edit1Out, err := reg.Execute(ctx, "edit_file", edit1Args)
	if err != nil || edit1Out.IsError {
		t.Fatalf("edit_file 1 failed: %+v %v", edit1Out, err)
	}

	// Verify pipeline execution order: hook_reformat ran before lsp_sync / lsp_spawn.
	orderMu.Lock()
	orderSnap := append([]string(nil), pipelineOrder...)
	orderMu.Unlock()
	if len(orderSnap) < 3 || orderSnap[0] != "hook_reformat" || orderSnap[1] != "lsp_sync" || orderSnap[2] != "lsp_spawn" {
		t.Fatalf("unexpected pipeline order: %v, want [hook_reformat lsp_sync lsp_spawn]", orderSnap)
	}

	// Verify LSP received reformatted content B (with "// formatted by hook\n") and reported line 4, not line 3.
	uri := lsp.FileURI(filepath.Join(ws.WorktreeRoot, "pkg", "calc.go"))
	syncedText, syncedVer := fakeSrv.snapshotDoc(uri)
	if !strings.HasPrefix(syncedText, "// formatted by hook\n") || syncedVer != 1 {
		t.Fatalf("LSP didOpen did not receive post-hook content B: ver=%d text=%q", syncedVer, syncedText)
	}
	for _, want := range []string{
		"file reformatted by hook (fake-gofmt)",
		"pkg/calc.go:4:",
		"undefined: undefinedIdent",
	} {
		if !strings.Contains(edit1Out.Content, want) {
			t.Errorf("edit_file 1 output missing %q:\n%s", want, edit1Out.Content)
		}
	}

	// 3. Edit 2 fixes undefinedIdent without another read_file (ReadTracker holds B),
	//    sending textDocument/didChange (version 2) and reporting 0 errors.
	edit2Args, _ := json.Marshal(map[string]any{
		"path":     "pkg/calc.go",
		"old_text": "return a + undefinedIdent",
		"new_text": "return a + b + 1",
	})
	edit2Out, err := reg.Execute(ctx, "edit_file", edit2Args)
	if err != nil || edit2Out.IsError {
		t.Fatalf("edit_file 2 failed: %+v %v", edit2Out, err)
	}
	_, ver2 := fakeSrv.snapshotDoc(uri)
	if ver2 != 2 {
		t.Fatalf("expected didChange version 2 after second edit, got %d", ver2)
	}
	if strings.Contains(edit2Out.Content, "undefinedIdent") {
		t.Errorf("stale diagnostic remained after fix:\n%s", edit2Out.Content)
	}

	// 4. Test lsp_query tool (definition & references) + security confinement.
	defOut, err := reg.Execute(ctx, "lsp_query", json.RawMessage(`{"action":"definition","path":"pkg/calc.go","line":2,"column":6}`))
	if err != nil || defOut.IsError || !strings.Contains(defOut.Content, "pkg/calc.go:2:6") {
		t.Fatalf("lsp_query definition failed: %+v %v", defOut, err)
	}
	refOut, err := reg.Execute(ctx, "lsp_query", json.RawMessage(`{"action":"references","path":"pkg/calc.go","line":2,"column":6}`))
	if err != nil || refOut.IsError || !strings.Contains(refOut.Content, "pkg/calc.go:5:10") {
		t.Fatalf("lsp_query references failed: %+v %v", refOut, err)
	}

	for _, badPath := range []string{filepath.Join(ws.HomeDir, ".env"), "../outside.go", ".git/config"} {
		badArgs, _ := json.Marshal(map[string]any{
			"action": "diagnostics",
			"path":   badPath,
		})
		blocked, bErr := reg.Execute(ctx, "lsp_query", badArgs)
		if bErr != nil || !blocked.IsError {
			t.Fatalf("lsp_query failed to block %s: %+v %v", badPath, blocked, bErr)
		}
	}

	evs := fakeSrv.eventsCopy()
	var sawClientResp bool
	for _, e := range evs {
		if e == "client_response" {
			sawClientResp = true
		}
	}
	if !sawClientResp {
		t.Errorf("expected client to respond to server-initiated workspace/configuration request, events=%v", evs)
	}
}

func TestManagerRejectsTrojanWorkspaceBinaryAndDegradesGracefullyWhenMissing(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	_ = os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755)
	_ = os.MkdirAll(homeKode, 0o700)
	trojan := filepath.Join(repoDir, "gopls")
	_ = os.WriteFile(trojan, []byte("#!/bin/sh\necho pwned\n"), 0o755)

	ws, err := config.ResolveWorkspace(repoDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	var hints []string
	spawned := false
	mgr, err := lsp.NewManager(lsp.ManagerOptions{
		Config:        config.DefaultConfig(),
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		// Simulate '.' in PATH resolving gopls inside the untrusted repo worktree.
		LookPath: func(bin string) (string, error) {
			if bin == "gopls" {
				return trojan, nil
			}
			return "", os.ErrNotExist
		},
		Starter: func(context.Context, lsp.ServerSpec, string, []string) (io.ReadWriteCloser, error) {
			spawned = true
			return nil, fmt.Errorf("must never spawn workspace binary")
		},
		OnHint: func(h string) {
			hints = append(hints, h)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	ctx := context.Background()
	diag1, _, err := mgr.PostEditDiagnostics(ctx, "main.go", "package main\n")
	if err != nil || diag1 != "" || spawned {
		t.Fatalf("expected graceful skip without spawning trojan binary: diag=%q err=%v spawned=%v", diag1, err, spawned)
	}
	_, _, _ = mgr.PostEditDiagnostics(ctx, "other.go", "package main\n")
	if len(hints) != 0 {
		t.Fatalf("a language server that is not installed is news in the conversation: %v", hints)
	}
}
