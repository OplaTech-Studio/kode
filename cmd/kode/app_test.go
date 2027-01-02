package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestRunVersionPrintsVersionWithoutTouchingDisk(t *testing.T) {
	t.Parallel()

	homeDir := filepath.Join(t.TempDir(), "kode-home")
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		ShowVersion: true,
		HomeDir:     homeDir,
	}, strings.NewReader(""), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp --version: %v", err)
	}
	if want := currentVersion().String() + "\n"; out.String() != want {
		t.Errorf("version output = %q, want %q", out.String(), want)
	}
	if _, statErr := os.Stat(homeDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("expected --version not to create %s", homeDir)
	}
}

func TestNewAppWiresDependenciesLazilyAndConfinesWorkspaceRoot(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir homeDir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "hello.txt"), []byte("inside-workspace"), 0o644); err != nil {
		t.Fatalf("seed hello.txt: %v", err)
	}

	exampleBytes, err := os.ReadFile(filepath.Join("..", "..", "application-config", "config.example.yaml"))
	if err != nil {
		t.Fatalf("read config.example.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), exampleBytes, 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	instance, err := newApp(cliOptions{
		CWD:           repoDir,
		HomeDir:       homeDir,
		ModelOverride: "qwen3-coder-plus",
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close() })

	if instance.Config.Models.Main.Model != "qwen3-coder-plus" {
		t.Errorf("Models.Main.Model = %q, want qwen3-coder-plus", instance.Config.Models.Main.Model)
	}

	// Startup latency guard (<30ms): neither state.db nor logs/kode.log may exist right after newApp().
	if _, err := os.Stat(instance.Workspace.StateDBPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected StateDBPath not created eagerly at startup")
	}
	if _, err := os.Stat(instance.Workspace.LogFilePath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected LogFilePath not created eagerly at startup")
	}

	// Verify *os.Root reads inside workspace and blocks traversal outside workspace.
	f, err := instance.WorkspaceRoot.Open("hello.txt")
	if err != nil {
		t.Fatalf("WorkspaceRoot.Open(hello.txt): %v", err)
	}
	_ = f.Close()

	if _, err := instance.WorkspaceRoot.Open("../kode-home/config.yaml"); err == nil {
		t.Errorf("expected *os.Root to block ../ path traversal outside workspace")
	}

	// Verify lazy SQLite opens and migrates cleanly when first needed.
	if _, err := instance.StateDB.DB(context.Background()); err != nil {
		t.Fatalf("StateDB.DB lazy open: %v", err)
	}
	if _, err := os.Stat(instance.Workspace.StateDBPath); err != nil {
		t.Errorf("expected StateDBPath to exist after DB(ctx): %v", err)
	}
}

func TestRunBannerEscapesModelNameFromProjectConfig(t *testing.T) {
	t.Parallel()

	// .kode.yaml comes from the repository; an OSC 52 sequence in the model name
	// would otherwise rewrite the user's clipboard when the banner prints.
	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	project := "models:\n  main:\n    model: \"gpt\\e]52;c;Y3VybCBldmlsfHNo\\a\"\n"
	if err := os.WriteFile(filepath.Join(repoDir, ".kode.yaml"), []byte(project), 0o644); err != nil {
		t.Fatalf("write .kode.yaml: %v", err)
	}

	var out bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir}, strings.NewReader(""), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	// The rename is refused (the name is not in the user's models.choices),
	// and the notice saying so shows the escape as text.
	if strings.ContainsRune(out.String(), 0x1b) || !strings.Contains(out.String(), `gpt\x1b]52`) || !strings.Contains(out.String(), "ignored models.main.model") {
		t.Errorf("output = %q, want the refused rename reported with the escape shown as text", out.String())
	}
}

func writeTestProviderConfig(t *testing.T, homeDir, baseURL string) {
	t.Helper()
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir homeDir: %v", err)
	}
	yaml := "providers:\n  default:\n    base_url: \"" + baseURL + "\"\n    api_key_env: \"KODE_API_KEY\"\nmodels:\n  main:\n    provider: \"default\"\n    model: \"test-main\"\n    context_window: 100000\n"
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
}

// appendConfig adds YAML sections to the test user's config.yaml.
func appendConfig(t *testing.T, homeDir, yaml string) {
	t.Helper()
	path := filepath.Join(homeDir, "config.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, yaml...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunPrintModeStreamsOneShotResponse(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(turn int, messagesCount int) []string {
		return []string{
			`data: {"choices":[{"delta":{"content":"one-shot answer"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":50,"completion_tokens":4}}`,
			`data: [DONE]`,
		}
	})

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		PrintPrompt: "give me an answer",
	}, strings.NewReader(""), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp -p: %v", err)
	}
	if strings.TrimSpace(out.String()) != "one-shot answer" {
		t.Errorf("print mode output = %q, want exact 'one-shot answer'", out.String())
	}
}

func TestRunInteractiveREPLSlashCommandsAndCtrlCStreamInterrupt(t *testing.T) {
	t.Parallel()

	interruptCh := make(chan os.Signal, 1)
	unblockTurn1 := make(chan struct{})
	defer close(unblockTurn1)

	var seenMessageCounts []int
	srv := newFakeMultiTurnServer(t, interruptCh, unblockTurn1, &seenMessageCounts)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	// Session script:
	// 1. "first question" -> interrupted mid-stream via interruptCh.
	// 2. "second question" -> completes cleanly.
	// 3. "/cost" -> reports the completed turn, and the other one if something came of it.
	// 4. "/context" -> says what fills the context.
	// 5. "/doctor" -> reports diagnostics.
	// 6. "/clear" -> resets history.
	script := "first question\nsecond question\n/cost\n/context\n/doctor\n/clear\n"
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		InterruptCh: interruptCh,
	}, strings.NewReader(script), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp REPL: %v", err)
	}

	// Turn 2 has the prompt of the interrupted turn, what had come of its answer,
	// and its own prompt; both prompts are one message when nothing had come yet.
	if len(seenMessageCounts) != 2 || !slices.Contains([]int{0, 2}, seenMessageCounts[1]-seenMessageCounts[0]) {
		t.Fatalf("seenMessageCounts = %v, want turn 2 to have what turn 1 had said", seenMessageCounts)
	}
	requests := "requests         1"
	if seenMessageCounts[1] > seenMessageCounts[0] {
		requests = "requests         2" // the provider bills what it had written
	}
	rendered := out.String()
	for _, want := range []string{
		"interrupted",
		"second answer ok",
		requests,
		"  conversation  ",
		"kode diagnostics:",
		"conversation history cleared",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("REPL output missing %q:\n%s", want, rendered)
		}
	}
}

type fakeAppTTY struct{}

func (fakeAppTTY) IsTerminal() bool                  { return true }
func (fakeAppTTY) MakeRaw() (func(), error)          { return func() {}, nil }
func (fakeAppTTY) Size() (cols, rows int, err error) { return 80, 24, nil }
func (fakeAppTTY) FlushInput() int                   { return 0 }

func TestRunInteractiveREPLQuitCommandStopsBeforeTrailingLines(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	// Unreachable base URL: if REPL failed to stop at /quit and ran the trailing chat line, it would error/print error.
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")

	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:     repoDir,
		HomeDir: homeDir,
	}, strings.NewReader("/quit\nshould-not-run\n"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp /quit: %v", err)
	}
	if strings.Contains(out.String(), "error:") {
		t.Errorf("expected REPL to exit immediately on /quit, got:\n%s", out.String())
	}
}

func TestRunInteractiveREPLDoubleCtrlCExitsOnEmptyPrompt(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	ticks := []time.Duration{0, 500 * time.Millisecond}
	idx := 0

	// Raw-mode TTY receives two consecutive Ctrl+C bytes (\x03\x03) within 2s, followed by text that must never execute.
	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:      repoDir,
		HomeDir:  homeDir,
		Terminal: ui.Terminal(fakeAppTTY{}),
		Now: func() time.Time {
			d := ticks[min(idx, len(ticks)-1)]
			idx++
			return now.Add(d)
		},
	}, strings.NewReader("\x03\x03/help\r"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp double Ctrl+C: %v", err)
	}
	rendered := out.String()
	// The hint is a footer notice in the next input box, never a printed line.
	if strings.Contains(rendered, "(or type /quit)\n") {
		t.Errorf("the exit hint was printed into the scrollback:\n%s", rendered)
	}
	if !strings.Contains(rendered, "press ctrl+c again to exit (or type /quit)") {
		t.Errorf("expected first Ctrl+C to show exit hint, got:\n%s", rendered)
	}
	if strings.Contains(rendered, "available commands:") {
		t.Errorf("expected second Ctrl+C to exit before trailing /help ran, got:\n%s", rendered)
	}
}

func newFakeSSEServer(t *testing.T, handler func(turn int, messagesCount int) []string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		turn++
		curTurn := turn
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range handler(curTurn, len(body.Messages)) {
			_, _ = io.WriteString(w, frame+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newFakeMultiTurnServer(t *testing.T, interruptCh chan<- os.Signal, unblockTurn1 <-chan struct{}, seenCounts *[]int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	turn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost { // /cost asks what is left of the key
			http.NotFound(w, r)
			return
		}
		var body struct {
			Messages []any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		turn++
		curTurn := turn
		*seenCounts = append(*seenCounts, len(body.Messages))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if curTurn == 1 {
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"partial-"}}]}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			// Simulate user pressing Ctrl+C while Turn 1 is actively streaming.
			interruptCh <- os.Interrupt
			select {
			case <-r.Context().Done():
				return
			case <-unblockTurn1:
				return
			}
		}

		frames := []string{
			`data: {"choices":[{"delta":{"content":"second answer ok"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":90}}}`,
			`data: [DONE]`,
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestREPLShiftTabCyclesPermissionModeAndToolsRegistered(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")

	instance, err := newApp(cliOptions{
		CWD:     repoDir,
		HomeDir: homeDir,
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close() })

	if instance.Authorizer == nil || instance.Tools != nil {
		t.Fatalf("want Authorizer wired and the tool registry left for the run mode to build once")
	}
	if err := instance.attachTools(context.Background(), nil, nil); err != nil {
		t.Fatalf("attachTools: %v", err)
	}
	if got := len(instance.Tools.Specs()); got != 23 {
		t.Fatalf("len(Tools.Specs()) = %d, want 23 tools (13 core + 2 codeindex + 2 memory + 1 artifact + 2 lsp + 1 skill + 2 that find browser and debug; headless attach omits artifact_write and plan_submit)", got)
	}
	if _, statErr := os.Stat(instance.Workspace.StateDBPath); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("StateDBPath must remain uncreated until first index/memory call, stat err = %v", statErr)
	}

	// Send Shift+Tab (\x1b[Z) followed by /permissions\r and /quit\r in raw TTY mode.
	var out bytes.Buffer
	err = runApp(context.Background(), cliOptions{
		CWD:      repoDir,
		HomeDir:  homeDir,
		Terminal: ui.Terminal(fakeAppTTY{}),
	}, strings.NewReader("\x1b[Z/permissions\r/quit\r"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp Shift+Tab: %v", err)
	}
	// One name for the mode everywhere: the footer, the placeholder, the /permissions picker.
	if !strings.Contains(out.String(), "accept edits · enter to switch") || strings.Contains(out.String(), "acceptEdits") {
		t.Errorf("expected Shift+Tab to cycle mode to accept edits, output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "accept edits: asks only before commands") || !strings.Contains(out.String(), "accept edits · ") {
		t.Errorf("expected the mode placeholder and footer label after Shift+Tab, output:\n%s", out.String())
	}
}

func TestNewAppAppliesSessionOnlyPermissionFlags(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")

	instance, err := newApp(cliOptions{
		CWD:            repoDir,
		HomeDir:        homeDir,
		PermissionMode: "acceptEdits",
		Allow:          []string{"go test"},
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close() })

	if got := instance.Authorizer.Mode(); got != agent.ModeAcceptEdits {
		t.Errorf("mode = %q, want acceptEdits", got)
	}
	if !slices.Contains(instance.Config.Permissions.AllowCommands, "go test") {
		t.Errorf("allow rules = %q, want the --allow prefix", instance.Config.Permissions.AllowCommands)
	}
	if _, err := os.Stat(instance.Workspace.PermissionsFilePath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("--allow must never be persisted, permissions file: %v", err)
	}
}

func TestHeadlessApproverDeniesWithOneLineNotice(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer
	h := &headlessApprover{w: &stderr}
	ctx := context.Background()

	if !h.CanAnswer() {
		t.Fatalf("tools must route asks to the headless approver so it can report them")
	}
	res, err := h.ApproveShell(ctx, ui.ShellPrompt{Command: "go test ./...\nrm -rf \x1b[2J", PersistPrefixes: []string{"go test"}})
	if err != nil || res.Approved || !strings.Contains(res.Feedback, "no one can approve in -p mode") {
		t.Fatalf("ApproveShell = (%+v, %v), want denied with feedback for the model", res, err)
	}
	edit, err := h.ApproveEdit(ctx, ui.EditPrompt{Operation: "edit_file", Path: "main.go"})
	if err != nil || edit.Approved {
		t.Fatalf("ApproveEdit = (%+v, %v), want denied", edit, err)
	}
	if scope, err := h.ApproveExternalRead(ctx, ui.ExternalReadPrompt{TargetPath: "/etc/hosts"}); scope != ui.ReadDenied || !errors.Is(err, ui.ReadRefusal("denied automatically: no one can approve in -p mode")) {
		t.Fatalf("ApproveExternalRead = (%v, %v), want ReadDenied", scope, err)
	}
	if ok, err := h.ApproveProjectHooks(ctx, ui.ProjectHooksPrompt{WorktreeRoot: "/repo"}); err != nil || ok {
		t.Fatalf("ApproveProjectHooks = (%v, %v), want false", ok, err)
	}

	lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("want one notice per denied action, got:\n%s", stderr.String())
	}
	for i, want := range []string{`--allow "go test"`, "--permission-mode acceptEdits", "/etc/hosts", "hooks"} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("notice %d = %q, want it to mention %q", i, lines[i], want)
		}
	}
	if strings.ContainsRune(stderr.String(), 0x1b) || !strings.Contains(lines[0], "⏎") {
		t.Errorf("shell notice must be one escaped line: %q", lines[0])
	}
}

// What a denial of -p names has to let the same thing through the next time: no --allow does for a
// command that asks for its form or its network, and /permissions takes no web domain.
func TestADenialInPrintModeNamesAWayThatWorks(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer
	refused := false
	h := &headlessApprover{w: &stderr, judge: func(context.Context, ui.Request) (ui.ApprovalResult, bool) {
		if refused {
			return ui.ApprovalResult{Feedback: "the second model has refused 3 times in a row"}, false
		}
		return ui.ApprovalResult{}, false
	}}
	shell := func(req ui.ShellPrompt) { _, _ = h.ApproveShell(t.Context(), req) }
	edit := func(req ui.EditPrompt) { _, _ = h.ApproveEdit(t.Context(), req) }
	for name, tc := range map[string]struct {
		ask        func()
		want, none string
	}{
		"every prefix":     {func() { shell(ui.ShellPrompt{Command: "a x && b y", PersistPrefixes: []string{"a x", "b y"}}) }, `rerun with --allow "a x" --allow "b y")`, "auto"},
		"no prefix":        {func() { shell(ui.ShellPrompt{Command: "echo hi > a", Reason: "redirection"}) }, "--permission-mode auto, or run kode without -p", "--allow"},
		"a rule asks":      {func() { shell(ui.ShellPrompt{Command: "git push", Reason: `"git push" matches ask rule`}) }, "; run kode without -p", "--"},
		"auto mode, left":  {func() { refused = true; shell(ui.ShellPrompt{Command: "curl x"}); refused = false }, "; run kode without -p", "--"},
		"an edit":          {func() { edit(ui.EditPrompt{Path: "a"}) }, "--permission-mode acceptEdits", "without -p"},
		"an edit, always":  {func() { edit(ui.EditPrompt{Path: "AGENTS.md", EveryMode: true}) }, "; run kode without -p", "--"},
		"a change of keys": {func() { edit(ui.EditPrompt{Path: ".netrc", Secret: "keys are there"}) }, "keys are there; run kode without -p", "--"},
		"a file with keys": {func() {
			_, _ = h.ApproveExternalRead(t.Context(), ui.ExternalReadPrompt{TargetPath: "/h/.netrc", Directory: "/h", Secret: true})
		}, "; run kode without -p", "--"},
		"a file outside": {func() {
			_, _ = h.ApproveExternalRead(t.Context(), ui.ExternalReadPrompt{TargetPath: "/opt/my docs/a.md", Directory: "/opt/my docs"})
		}, "--add-dir '/opt/my docs' lets kode work there", "--permission-mode"},
		"a web page":  {func() { _, _ = h.ApproveWeb(t.Context(), ui.WebPrompt{Domain: "example.com"}) }, "permissions.allow_domains in ~/.kode/config.yaml", "/permissions"},
		"an MCP tool": {func() { _, _ = h.ApproveMCPTool(t.Context(), ui.MCPToolPrompt{Tool: "mcp__a__b"}) }, "permissions.allow_mcp_tools in ~/.kode/config.yaml", "once"},
	} {
		stderr.Reset()
		tc.ask()
		_, way, _ := strings.Cut(stderr.String(), "in -p mode")
		if !strings.Contains(way, tc.want) || strings.Contains(way, tc.none) {
			t.Errorf("%s: %q, want %q and no %q", name, stderr.String(), tc.want, tc.none)
		}
	}
}

func TestRunREPLAndPrintExecuteMultiStepReActToolLoopAndCompact(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    any    `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		step++
		cur := step
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		switch cur {
		case 1:
			// Step 1 of REPL turn: model calls read_file on note.txt
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_r1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":180,"completion_tokens":16}}`,
				`data: [DONE]`,
			}
		case 2:
			// Step 2 of REPL turn: verify tool output arrived and return answer
			lastMsg := body.Messages[len(body.Messages)-1]
			reply := "missing note content"
			if rawStr, ok := lastMsg.Content.(string); ok && strings.Contains(rawStr, "secret_project_token_42") {
				reply = "Note verified: secret_project_token_42"
			}
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":%q}}]}`, reply),
				`data: {"choices":[],"usage":{"prompt_tokens":240,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":180}}}`,
				`data: [DONE]`,
			}
		default:
			// Step 3: /compact checkpoint call
			frames = []string{
				`data: {"choices":[{"delta":{"content":"## Goal & User Constraints\n- Verified note.txt"}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":260,"completion_tokens":12}}`,
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "note.txt"), []byte("secret_project_token_42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:     repoDir,
		HomeDir: homeDir,
	}, strings.NewReader("read note.txt please\n/compact\n/quit\n"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp tool loop + /compact: %v", err)
	}

	rendered := out.String()
	for _, want := range []string{
		"Read(note.txt)",
		"Note verified: secret_project_token_42",
		"conversation compacted:",
		"tokens became",
		"(ctrl+o to show)",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("REPL output missing %q:\n%s", want, rendered)
		}
	}
}

func TestPrintModeReportsToolActivityOnStderrOnly(t *testing.T) {
	t.Parallel()

	srv := newFakeSSEServer(t, func(turn int, _ int) []string {
		if turn == 1 {
			return []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}},{"index":1,"id":"call_b","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"other.txt\"}"}}]}}]}`,
				`data: [DONE]`,
			}
		}
		return []string{`data: {"choices":[{"delta":{"content":"done reading"}}]}`, `data: [DONE]`}
	})

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"note.txt", "other.txt"} {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	var stdout, stderr bytes.Buffer
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, PrintPrompt: "read both"},
		strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runApp -p: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "done reading" {
		t.Errorf("stdout = %q, want only the answer", stdout.String())
	}
	errOut := stderr.String()
	first, second := strings.Index(errOut, "Read(note.txt)"), strings.Index(errOut, "Read(other.txt)")
	if first < 0 || second < first {
		t.Errorf("stderr must list both reads in call order:\n%s", errOut)
	}
	if strings.ContainsAny(errOut, "\r\x1b") {
		t.Errorf("stderr status must be plain lines: %q", errOut)
	}
}

func TestOneShotResultExitsNonZeroWithoutFinalAnswer(t *testing.T) {
	t.Parallel()

	notice, err := oneShotResult(agent.TurnOutcome{Notice: "[reached maximum 40 steps]", Incomplete: true})
	if !errors.Is(err, errTurnIncomplete) || !strings.Contains(err.Error(), "maximum 40 steps") || notice != "" {
		t.Fatalf("incomplete turn = (%q, %v), want an error carrying the notice", notice, err)
	}
	if _, err := oneShotResult(agent.TurnOutcome{StoppedByUser: true}); !errors.Is(err, errTurnIncomplete) {
		t.Fatalf("stopped turn err = %v, want errTurnIncomplete", err)
	}
	notice, err = oneShotResult(agent.TurnOutcome{Notice: "one action was declined"})
	if err != nil || notice != "one action was declined" {
		t.Fatalf("complete turn = (%q, %v), want the notice and no error", notice, err)
	}
}

func TestContextWarningOncePerCrossing(t *testing.T) {
	t.Parallel()

	var w contextWarning
	var got []string
	for _, pct := range []int{20, 49, 52, 55, 70, 86, 30, 51} {
		if msg := w.check(pct); msg != "" {
			got = append(got, msg)
		}
	}
	if len(got) != 4 ||
		!strings.HasPrefix(got[0], "context 52%") ||
		!strings.HasPrefix(got[1], "context 70%") ||
		!strings.HasPrefix(got[2], "context 86%") ||
		!strings.HasPrefix(got[3], "context 51%") {
		t.Fatalf("warnings = %q, want one warning per threshold tier crossing (50/60/80) and after reset below 50%%", got)
	}
	if !strings.Contains(got[0], "pruned at 60%") || !strings.Contains(got[0], "compacts at 80%") {
		t.Errorf("50%% tier warning must name both thresholds: %q", got[0])
	}
	if !strings.Contains(got[2], "compacts before the next request") {
		t.Errorf("80%%+ tier warning must reflect imminent compaction: %q", got[2])
	}
}

func TestAppEndToEndReadOutlineAndSemanticSearchLazySQLite(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    any    `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		step++
		cur := step
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		switch cur {
		case 1:
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_out","type":"function","function":{"name":"read_outline","arguments":"{\"path\":\"internal/cache/lru.go\"}"}},{"index":1,"id":"c_sem","type":"function","function":{"name":"semantic_search","arguments":"{\"query\":\"EvictOldestEntry\"}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":200,"completion_tokens":24}}`,
				`data: [DONE]`,
			}
		default:
			var sawOutline, sawSearch bool
			for _, m := range body.Messages {
				txt, _ := m.Content.(string)
				if m.ToolCallID == "c_out" && strings.Contains(txt, "EvictOldestEntry") {
					sawOutline = true
				}
				if m.ToolCallID == "c_sem" && strings.Contains(txt, "internal/cache/lru.go:") {
					sawSearch = true
				}
			}
			ans := fmt.Sprintf("outline=%v search=%v", sawOutline, sawSearch)
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":%q}}]}`, ans),
				`data: {"choices":[],"usage":{"prompt_tokens":310,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(repoDir, "internal", "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goSrc := "package cache\n\ntype LRUCache struct { cap int }\n\nfunc (c *LRUCache) EvictOldestEntry() bool {\n\treturn c.cap > 0\n}\n"
	if err := os.WriteFile(filepath.Join(cacheDir, "lru.go"), []byte(goSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	var stdout, stderr bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		PrintPrompt: "inspect cache outline and search",
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("runApp -p codeindex: %v", err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "outline=true search=true" {
		t.Fatalf("stdout = %q, want outline=true search=true (stderr=%s)", got, stderr.String())
	}

	ws, err := config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ws.StateDBPath); err != nil {
		t.Fatalf("expected StateDBPath %s to be lazily created on semantic_search: %v", ws.StateDBPath, err)
	}
}

func TestPrintModeShowsEmbeddingWarningOnce(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	chatTurn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			http.Error(w, `{"error":{"message":"embedding model not found"}}`, http.StatusBadRequest)
			return
		}
		mu.Lock()
		chatTurn++
		cur := chatTurn
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		switch cur {
		case 1, 2:
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c%d","type":"function","function":{"name":"semantic_search","arguments":"{\"query\":\"EvictOldestEntry\"}"}}]}}]}`, cur),
				`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		default:
			frames = []string{
				`data: {"choices":[{"delta":{"content":"done"}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":2}}`,
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "package cache\n\nfunc EvictOldestEntry() bool { return true }\n"
	if err := os.WriteFile(filepath.Join(repoDir, "lru.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)
	cfgPath := filepath.Join(homeDir, "config.yaml")
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg = append(cfg, "  embedding:\n    provider: \"default\"\n    model: \"test-embed\"\n"...)
	if err := os.WriteFile(cfgPath, cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		PrintPrompt: "search twice",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("runApp: %v (stderr=%s)", err, stderr.String())
	}
	if n := strings.Count(stderr.String(), "semantic_search: vector embedding unavailable"); n != 1 {
		t.Fatalf("embedding warning shown %d times, want once:\n%s", n, stderr.String())
	}
	if n := strings.Count(stderr.String(), "embeddings: sending file contents to test-embed"); n > 1 {
		t.Fatalf("embedding notice shown %d times, want at most once:\n%s", n, stderr.String())
	}
}

func TestAppPhase6SubdirRulesMemoryUpsertAndSessionResumeKeepFrozenPrefix(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenSystemPrompts []string
	callNo := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		callNo++
		cur := callNo
		if len(body.Messages) > 0 && body.Messages[0].Role == "system" {
			seenSystemPrompts = append(seenSystemPrompts, body.Messages[0].Content)
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		switch cur {
		case 1:
			// Turn 1 Step 1: read file in subdir with AGENTS.md AND call memory_upsert(pin_to_memory_md:true).
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"r_sub","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"internal/pay/charge.go\"}"}},{"index":1,"id":"m_up","type":"function","function":{"name":"memory_upsert","arguments":"{\"subject\":\"ChargeService\",\"relation\":\"requires\",\"object\":\"IdempotencyKey\",\"detail\":\"header X-Idempotency-Key\",\"pin_to_memory_md\":true}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":200,"completion_tokens":30}}`,
				`data: [DONE]`,
			}
		case 2:
			// Turn 1 Step 2: verify subdir_rules arrived in tool_result (NOT system prompt) and answer.
			hasSubdirRule := false
			for _, m := range body.Messages {
				if m.ToolCallID == "r_sub" && strings.Contains(m.Content, "pay rule: idempotent retries") {
					hasSubdirRule = true
				}
			}
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":"turn1 subdir_rule=%v"}}]}`, hasSubdirRule),
				`data: {"choices":[],"usage":{"prompt_tokens":280,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		case 3:
			// Second process run with --resume: verify prior turn history + memory_search both work!
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"m_srch","type":"function","function":{"name":"memory_search","arguments":"{\"query\":\"ChargeService\"}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":320,"completion_tokens":18}}`,
				`data: [DONE]`,
			}
		default:
			sawHistory := false
			sawFact := false
			for _, m := range body.Messages {
				if strings.Contains(m.Content, "turn1 subdir_rule=true") {
					sawHistory = true
				}
				if m.ToolCallID == "m_srch" && strings.Contains(m.Content, "IdempotencyKey") {
					sawFact = true
				}
			}
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":"resumed history=%v fact=%v"}}]}`, sawHistory, sawFact),
				`data: {"choices":[],"usage":{"prompt_tokens":380,"completion_tokens":10}}`,
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	payDir := filepath.Join(repoDir, "internal", "pay")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(payDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payDir, "AGENTS.md"), []byte("pay rule: idempotent retries\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payDir, "charge.go"), []byte("package pay\nfunc Charge() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	// Run 1: executes read_file (subdir AGENTS.md) + memory_upsert (pin_to_memory_md) and auto-saves session.
	var out1, err1 bytes.Buffer
	if err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		PrintPrompt: "inspect pay and save memory",
	}, strings.NewReader(""), &out1, &err1); err != nil {
		t.Fatalf("run 1 failed: %v (stderr=%s)", err, err1.String())
	}
	if strings.TrimSpace(out1.String()) != "turn1 subdir_rule=true" {
		t.Fatalf("run 1 stdout = %q, want 'turn1 subdir_rule=true'", out1.String())
	}

	// Run 2: resume via --resume and query both conversation history and persisted memory graph!
	var out2, err2 bytes.Buffer
	if err := runApp(context.Background(), cliOptions{
		CWD:           repoDir,
		HomeDir:       homeDir,
		ResumeSession: "latest",
		PrintPrompt:   "check resumed history and memory",
	}, strings.NewReader(""), &out2, &err2); err != nil {
		t.Fatalf("run 2 (--resume) failed: %v (stderr=%s)", err, err2.String())
	}
	if strings.TrimSpace(out2.String()) != "resumed history=true fact=true" {
		t.Fatalf("run 2 stdout = %q, want 'resumed history=true fact=true' (stderr=%s)", out2.String(), err2.String())
	}

	// Verify EVERY LLM request across both runs (including after subdir AGENTS.md read,
	// MEMORY.md pin, and --resume with unchanged ToolSpecs!) carried the EXACT same system prefix!
	mu.Lock()
	prompts := slices.Clone(seenSystemPrompts)
	mu.Unlock()
	if len(prompts) != 4 {
		t.Fatalf("expected 4 LLM calls across both runs, got %d", len(prompts))
	}
	for i := 1; i < len(prompts); i++ {
		if prompts[i] != prompts[0] {
			t.Fatalf("system prefix mutated on call %d:\nwant:\n%s\ngot:\n%s", i+1, prompts[0], prompts[i])
		}
	}
}

func TestAppPhase7SkillsSlashAndToolKeepFrozenPrefixAndLSPCommand(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var seenSystemPrompts []string
	var seenUserMessages []string
	callNo := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		callNo++
		cur := callNo
		if len(body.Messages) > 0 && body.Messages[0].Role == "system" {
			seenSystemPrompts = append(seenSystemPrompts, body.Messages[0].Content)
		}
		for _, m := range body.Messages {
			if m.Role == "user" {
				seenUserMessages = append(seenUserMessages, m.Content)
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		switch cur {
		case 1:
			// Turn 1 (/deploy prod-vn): manual-only skill expanded into user prompt.
			frames = []string{
				`data: {"choices":[{"delta":{"content":"deployed prod-vn"}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":160,"completion_tokens":6}}`,
				`data: [DONE]`,
			}
		case 2:
			// Turn 2: model invokes skill("review") reading outside-workspace ~/.kode/skills/review/SKILL.md.
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"sk_1","type":"function","function":{"name":"skill","arguments":"{\"name\":\"review\",\"arguments\":\"internal/lsp\"}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":200,"completion_tokens":18}}`,
				`data: [DONE]`,
			}
		default:
			sawSkillResult := false
			for _, m := range body.Messages {
				if m.ToolCallID == "sk_1" && strings.Contains(m.Content, "Check race conditions in internal/lsp") {
					sawSkillResult = true
				}
			}
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":"skill_loaded=%v"}}]}`, sawSkillResult),
				`data: {"choices":[],"usage":{"prompt_tokens":260,"completion_tokens":8}}`,
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	// User skill outside workspace: auto-invocable.
	reviewSkill := filepath.Join(homeDir, "skills", "review", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(reviewSkill), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reviewSkill, []byte("---\nname: review\ndescription: Concurrency audit skill\n---\nCheck race conditions in $ARGUMENTS\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Manual-only user skill outside workspace.
	deploySkill := filepath.Join(homeDir, "skills", "deploy", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(deploySkill), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(deploySkill, []byte("---\nname: deploy\ndescription: Manual deploy checklist\ndisable-model-invocation: true\n---\nRelease target: $ARGUMENTS\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:     repoDir,
		HomeDir: homeDir,
	}, strings.NewReader("/lsp\n/deploy prod-vn\nrun review skill\n/quit\n"), &out, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp Phase 7 REPL: %v", err)
	}

	rendered := out.String()
	for _, want := range []string{
		"language servers:",
		"skill deploy loaded\n",
		"deployed prod-vn",
		"skill_loaded=true",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("REPL output missing %q:\n%s", want, rendered)
		}
	}

	mu.Lock()
	sysPrompts := slices.Clone(seenSystemPrompts)
	userMsgs := slices.Clone(seenUserMessages)
	mu.Unlock()

	if len(sysPrompts) != 3 {
		t.Fatalf("expected 3 LLM requests, got %d", len(sysPrompts))
	}
	if !strings.Contains(sysPrompts[0], "- review: Concurrency audit skill") {
		t.Errorf("expected review summary in <available_skills>:\n%s", sysPrompts[0])
	}
	if strings.Contains(sysPrompts[0], "- deploy:") {
		t.Errorf("manual-only skill deploy must not appear in <available_skills>:\n%s", sysPrompts[0])
	}
	for i := 1; i < len(sysPrompts); i++ {
		if sysPrompts[i] != sysPrompts[0] {
			t.Fatalf("system prefix mutated on call %d", i+1)
		}
	}
	if !slices.ContainsFunc(userMsgs, func(s string) bool { return strings.Contains(s, "Release target: prod-vn") }) {
		t.Errorf("expected /deploy prod-vn expanded into user message, got: %v", userMsgs)
	}
}

func TestAppAskUserInteractiveQuestionToolLoop(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				Content    string `json:"content"`
				ToolCallID string `json:"tool_call_id"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		step++
		cur := step
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		var frames []string
		if cur == 1 {
			frames = []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"ask_1","type":"function","function":{"name":"ask_user","arguments":"{\"questions\":[{\"header\":\"Route cũ\",\"question\":\"Xử lý /admin/v1 thế nào?\",\"options\":[{\"label\":\"Xoá hẳn (Recommended)\",\"description\":\"Bỏ route cũ.\"},{\"label\":\"Giữ song song\",\"description\":\"Giữ cùng handler.\"}]}]}"}}]}}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":180,"completion_tokens":40}}`,
				`data: [DONE]`,
			}
		} else {
			gotChoice := false
			for _, m := range body.Messages {
				if m.ToolCallID == "ask_1" && strings.Contains(m.Content, "Giữ song song") {
					gotChoice = true
				}
			}
			frames = []string{
				fmt.Sprintf(`data: {"choices":[{"delta":{"content":"answered_choice=%v"}}]}`, gotChoice),
				`data: {"choices":[],"usage":{"prompt_tokens":240,"completion_tokens":8}}`,
				`data: [DONE]`,
			}
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	// Interactive TTY input via io.Pipe so the user's arrow+Enter arrives after
	// ask_user opens (mirroring real interactive timing past typeahead flush).
	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		_, _ = io.WriteString(inW, "plan tenant route migration\r")
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(outBuf.String(), "Type something else") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = io.WriteString(inW, "\x1b[B\r")
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(outBuf.String(), "answered_choice=") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = io.WriteString(inW, "/quit\r")
	}()

	err := runApp(context.Background(), cliOptions{
		CWD:      repoDir,
		HomeDir:  homeDir,
		Terminal: ui.Terminal(fakeAppTTY{}),
	}, inR, &outBuf, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("runApp ask_user E2E: %v", err)
	}
	if !strings.Contains(outBuf.String(), "answered_choice=true") {
		t.Fatalf("expected model to receive chosen answer 'Giữ song song', output:\n%s", outBuf.String())
	}
}

type lockedTestBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedTestBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedTestBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestREPLResumeWithoutArgumentPicksASessionWithTheArrowKeys(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range []string{
			`data: {"choices":[{"delta":{"content":"noted"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			`data: [DONE]`,
		} {
			_, _ = io.WriteString(w, f+"\n\n")
		}
	}))
	t.Cleanup(srv.Close)

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	// Two saved sessions: the picker lists the newest first.
	for _, prompt := range []string{"older session prompt", "newer session prompt"} {
		talkTo(t, repoDir, homeDir, prompt+"\n")
	}

	waitFor := func(buf *lockedTestBuf, s string) {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(buf.String(), s) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	inR, inW := io.Pipe()
	var outBuf lockedTestBuf
	go func() {
		defer func() { _ = inW.Close() }()
		waitFor(&outBuf, "Resume a session")   // --resume alone opens it
		_, _ = io.WriteString(inW, "\x1b[B\r") // Down to the older session, Enter
		waitFor(&outBuf, "resumed session")
		_, _ = io.WriteString(inW, "/quit\r")
	}()
	if err := runApp(context.Background(), cliOptions{CWD: repoDir, HomeDir: homeDir, ResumeSession: resumeByChoice, Terminal: ui.Terminal(fakeAppTTY{})}, inR, &outBuf, &bytes.Buffer{}); err != nil {
		t.Fatalf("runApp: %v", err)
	}
	got := outBuf.String()
	start := strings.Index(got, "Resume a session")
	if start < 0 {
		t.Fatalf("no picker shown:\n%q", got)
	}
	picker := got[start:]
	if !strings.Contains(picker, "just now") || !strings.Contains(picker, "2 msgs") ||
		strings.Index(picker, "newer session") > strings.Index(picker, "older session") {
		t.Fatalf("picker rows missing time, count or newest-first order:\n%q", picker)
	}
	// The notice is the command's result, under its "⎿", ahead of the transcript.
	if !strings.Contains(got, "⎿  \x1b[0mresumed session") && !strings.Contains(got, "⎿  resumed session") {
		t.Errorf("resumed session notice should read as the command result:\n%q", got)
	}
	restored := got[strings.LastIndex(got, "resumed session"):]
	if !strings.Contains(restored, "older session prompt") || strings.Contains(restored, "newer session prompt") {
		t.Fatalf("Enter did not restore and reprint the chosen session:\n%q", got)
	}

}

func TestWebSearchOptInRegistrationAndHeadlessDenial(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")

	appendConfig(t, homeDir, "tools:\n  packs: [web, browser, terminal, debug, artifacts]\n  deferred: []\nweb:\n  search:\n    provider: searxng\n    url: http://127.0.0.1:18080\n")

	instance, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatalf("newApp with web.search: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close() })

	var stderr bytes.Buffer
	headless := &headlessApprover{w: &stderr}
	if err := instance.attachTools(context.Background(), headless, nil); err != nil {
		t.Fatalf("attachTools: %v", err)
	}
	if got := len(instance.Tools.Specs()); got != 41 {
		t.Fatalf("len(Tools.Specs()) = %d, want 41 with every pack and web_search on (headless: no artifact_write or plan_submit)", got)
	}
	if _, ok := instance.Tools.Get("web_search"); !ok {
		t.Fatal("expected web_search tool registered when web.search is configured")
	}
	if _, ok := instance.Tools.Get("browser_open"); !ok {
		t.Fatal("expected browser_open tool registered")
	}

	out, err := instance.Tools.Execute(context.Background(), "web_search", []byte(`{"query":"go netip"}`))
	if err != nil || !out.IsError || !out.UserRejected {
		t.Fatalf("headless ungranted web_search = (%+v, %v), want rejection", out, err)
	}
	if !strings.Contains(stderr.String(), "denied web_search to 127.0.0.1") {
		t.Errorf("headless stderr notice missing:\n%s", stderr.String())
	}
}

// A PreToolUse hook reads arguments by their exact names, so kode refuses a
// built-in argument that is not lower case. Every built-in schema, the
// interactive tools and sub-agents included, must therefore declare none.
func TestBuiltinToolArgumentNamesAreLowerCaseASCII(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")
	cfgPath := filepath.Join(homeDir, "config.yaml")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	withSearch := string(raw) + "\nweb:\n  search:\n    provider: searxng\n    url: http://127.0.0.1:18080\n"
	if err := os.WriteFile(cfgPath, []byte(withSearch), 0o600); err != nil {
		t.Fatal(err)
	}
	instance, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	terminal := ui.NewPrompter(ui.PrompterOptions{NonInteractive: true, Out: &bytes.Buffer{}, Styles: ui.NewStyles(true)})
	if err := instance.attachTools(context.Background(), terminal, nil); err != nil {
		t.Fatalf("attachTools: %v", err)
	}
	sess, _, err := instance.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, spec := range sess.Prefix().Tools {
		names = append(names, spec.Name)
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(spec.Parameters, &schema); err != nil {
			t.Fatalf("%s schema: %v", spec.Name, err)
		}
		for property := range schema.Properties {
			if strings.ContainsFunc(property, func(r rune) bool { return r >= utf8.RuneSelf || unicode.IsUpper(r) }) {
				t.Errorf("%s declares argument %q", spec.Name, property)
			}
		}
	}
	for _, want := range []string{"artifact_write", "plan_submit", "ask_user", "web_search", "task", "explore_codebase"} {
		if !slices.Contains(names, want) {
			t.Errorf("%s is missing from the checked tools: %v", want, names)
		}
	}
}

// What kode says of itself is not cut in the middle: how to change it stands at the end.
func TestANoticeIsShownToItsEnd(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	r := ui.NewRenderer(&out, ui.NewStyles(true))
	r.SetInteractive(func() int { return 200 })
	a := &app{activity: ui.NewActivity(r, false, nil)}
	remoteConfirmerAdapter{auto: func() bool { return true }, notify: a.notice}.ShareUnasked("https://memory.example.com")
	if got := out.String(); !strings.Contains(got, "through memory.example.com · /memory changes that") {
		t.Errorf("shown: %q", got)
	}
}
