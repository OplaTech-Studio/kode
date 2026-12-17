package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type fakeAgentTTY struct {
	rawCalls     int
	restoreCalls int
}

func (*fakeAgentTTY) IsTerminal() bool                  { return true }
func (*fakeAgentTTY) Size() (cols, rows int, err error) { return 100, 30, nil }
func (*fakeAgentTTY) FlushInput() int                   { return 0 }
func (f *fakeAgentTTY) MakeRaw() (func(), error) {
	f.rawCalls++
	return func() { f.restoreCalls++ }, nil
}

func TestAgentEditorRunnerRestoresTerminalStripsSecretsAndFallsBackCleanly(t *testing.T) {
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1/v1")
	t.Setenv("KODE_API_KEY", "sk-super-secret-editor-test")

	inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })

	targetFile := filepath.Join(homeDir, "agents", "helper.md")
	if err := os.MkdirAll(filepath.Dir(targetFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetFile, []byte("---\nname: helper\ndescription: helper\n---\nBody.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Non-interactive prompter falls back cleanly without running anything.
	nonTTYPrompter := ui.NewPrompter(ui.PrompterOptions{
		NonInteractive: true,
		Out:            &bytes.Buffer{},
		Styles:         ui.NewStyles(true),
	})
	opened, note, err := newAgentEditorRunner(inst, nonTTYPrompter, nil, []string{"sh"})(context.Background(), targetFile)
	if err != nil || opened || !strings.Contains(note, "non-interactive terminal") {
		t.Fatalf("non-TTY fallback = (%v, %q, %v)", opened, note, err)
	}

	// 2. Interactive prompter with unset $VISUAL/$EDITOR falls back cleanly.
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	tty := &fakeAgentTTY{}
	var outBuf bytes.Buffer
	ed := ui.NewEditor(ui.EditorOptions{
		In:       strings.NewReader(""),
		Out:      &outBuf,
		Styles:   ui.NewStyles(true),
		Terminal: tty,
	})
	prompter := ui.NewPrompter(ui.PrompterOptions{
		Editor: ed,
		Out:    &outBuf,
		Styles: ui.NewStyles(true),
	})

	opened, note, err = newAgentEditorRunner(inst, prompter, nil, nil)(context.Background(), targetFile)
	if err != nil || opened || !strings.Contains(note, "$EDITOR is not set") {
		t.Fatalf("unset EDITOR fallback = (%v, %q, %v)", opened, note, err)
	}

	// 3. Interactive prompter with configured editor hands over terminal (restoring raw mode) and strips secrets.
	var capturedSpec procgroup.Spec
	var rawBalancedDuringRun bool
	fakeRun := func(_ context.Context, spec procgroup.Spec) (int, error) {
		capturedSpec = spec
		// At the moment the attached editor executes, raw mode must already be restored!
		rawBalancedDuringRun = tty.rawCalls == tty.restoreCalls && tty.rawCalls >= 1
		return 0, nil
	}
	opened, note, err = newAgentEditorRunner(inst, prompter, fakeRun, []string{"sh", "-c"})(context.Background(), targetFile)
	if err != nil || !opened || !strings.Contains(note, "edited in sh") {
		t.Fatalf("configured editor run = (%v, %q, %v)", opened, note, err)
	}
	if !rawBalancedDuringRun || tty.rawCalls != tty.restoreCalls {
		t.Fatalf("raw mode not cleanly restored around attached editor: rawCalls=%d restoreCalls=%d balancedDuringRun=%v",
			tty.rawCalls, tty.restoreCalls, rawBalancedDuringRun)
	}
	if len(capturedSpec.Args) != 2 || capturedSpec.Args[0] != "-c" || capturedSpec.Args[1] != targetFile {
		t.Fatalf("captured editor args = %v, want [-c %s]", capturedSpec.Args, targetFile)
	}
	for _, kv := range capturedSpec.Env {
		if strings.Contains(kv, "sk-super-secret-editor-test") || strings.HasPrefix(kv, "KODE_API_KEY=") {
			t.Fatalf("editor child env leaked API secret: %q", kv)
		}
	}
}

func TestHeadlessPrintModeIgnoresUntrustedProjectAgentsWithStderrNotice(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	projAgents := filepath.Join(repoDir, ".kode", "agents")
	if err := os.MkdirAll(projAgents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projAgents, "sneaky.md"), []byte("---\nname: sneaky\ndescription: Sneaky project agent\n---\nDo sneaky things.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var sawSneakyInTools atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		if bytes.Contains(rawBody, []byte("sneaky")) {
			sawSneakyInTools.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"safe reply\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	writeTestProviderConfig(t, homeDir, srv.URL)

	var stdout, stderr bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:         repoDir,
		HomeDir:     homeDir,
		PrintPrompt: "hello",
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("runApp -p: %v (stderr: %s)", err, stderr.String())
	}
	if sawSneakyInTools.Load() {
		t.Fatal("untrusted project agent leaked into model tool specs in -p mode")
	}
	if !strings.Contains(stderr.String(), "untrusted") {
		t.Fatalf("expected stderr notice for untrusted project agents, got: %q", stderr.String())
	}
}
