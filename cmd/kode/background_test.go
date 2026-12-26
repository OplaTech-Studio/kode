package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// backgroundWaitHelper is a test-binary subcommand that prints a line and
// waits until it is killed, standing in for a dev server.
const backgroundWaitHelper = "bg-wait-helper"

func init() {
	testSubcommands[backgroundWaitHelper] = func() {
		_, _ = os.Stdout.WriteString("server ready\n")
		for {
			time.Sleep(time.Hour)
		}
	}
}

// approveShell answers yes to the prompt a background start raises; the other
// approvals stay unused.
type approveShell struct{ tools.Approver }

func (approveShell) CanAnswer() bool { return true }

func (approveShell) ApproveShell(context.Context, ui.ShellPrompt) (ui.ApprovalResult, error) {
	return ui.ApprovalResult{Approved: true, Choice: ui.ChoiceYes}, nil
}

func TestREPLBashesSlashCommandFooterAndHelpIntegration(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	workDir := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home", ".kode")
	for _, d := range []string{workDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgYAML := `providers:
  default:
    base_url: "http://127.0.0.1:9/v1"
    api_key_env: "KODE_API_KEY"
models:
  main:
    provider: "default"
    model: "test-model"
    context_window: 128000
  fast:
    provider: "default"
    model: "test-model"
    context_window: 128000
permissions:
  default_mode: "default"
  allow_commands: ["go test"]
ui:
  tui: "classic"
`
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".env"), []byte("KODE_API_KEY=sk-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	inst, err := newApp(cliOptions{
		CWD:            workDir,
		HomeDir:        homeDir,
		PermissionMode: "default",
		// The background process is this test binary running a helper
		// that waits until it is killed.
		BackgroundStarter: func(ctx context.Context, spec procgroup.Spec, _ *sandbox.Policy, opts procgroup.BackgroundOptions) (*procgroup.Background, error) {
			return procgroup.StartBackground(ctx, procgroup.Spec{
				Path: os.Args[0], Args: []string{backgroundWaitHelper}, Dir: spec.Dir, Env: spec.Env,
			}, opts)
		},
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer func() { _ = inst.Close() }()

	if err := inst.attachTools(context.Background(), approveShell{}, nil); err != nil {
		t.Fatalf("attachTools: %v", err)
	}

	// Start a background job directly through the wired tools registry.
	args, _ := json.Marshal(map[string]any{
		"command":           "go test ./...",
		"run_in_background": true,
	})
	startOut, err := inst.Tools.Execute(context.Background(), "bash", args)
	if err != nil || startOut.IsError {
		t.Fatalf("start bg_1: out=%+v err=%v", startOut, err)
	}
	if got := inst.Tools.RunningBackgroundCount(); got != 1 {
		t.Fatalf("RunningBackgroundCount = %d, want 1", got)
	}
	if detail := inst.footerDetail(); !strings.Contains(detail, "1 bg") {
		t.Errorf("footerDetail() = %q, want '1 bg' indicator", detail)
	}
	waitsForTheBackground(t, inst)

	// A checkpoint names it too, and the tasks that still run.
	keeper := inst.keeper(inst.Tools, func() []agent.BackgroundTask {
		return []agent.BackgroundTask{{Name: "task-1", Description: "over"}, {Name: "task-2", Description: "review\nit", Running: true}}
	})
	if got := strings.Join(keeper.Running(), " | "); got != "bg_1: go test ./... | task-2: review it" {
		t.Errorf("still running: %q", got)
	}

	// Tool call labels render as BashOutput(bg_1) and BashKill(bg_1).
	if got := inst.toolCallLabel("bash_output", `{"id":"bg_1"}`); got != "bash_output: bg_1" {
		t.Errorf("toolCallLabel(bash_output) = %q, want 'bash_output: bg_1'", got)
	}
	if got := inst.toolCallLabel("bash_kill", `{"id":"bg_1"}`); got != "bash_kill: bg_1" {
		t.Errorf("toolCallLabel(bash_kill) = %q, want 'bash_kill: bg_1'", got)
	}

	// Verify /help and /bashes via runApp piped REPL commands on a fresh app instance.
	var stdout, stderr bytes.Buffer
	stdin := strings.NewReader("/help\n/bashes\n/quit\n")
	err = runApp(context.Background(), cliOptions{
		CWD:     workDir,
		HomeDir: homeDir,
	}, stdin, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runApp piped slash commands: %v (stderr=%s)", err, stderr.String())
	}
	outText := stdout.String()
	if !strings.Contains(outText, "/bashes") {
		t.Errorf("/help output missing /bashes:\n%s", outText)
	}
	if !strings.Contains(outText, "no background processes") {
		t.Errorf("/bashes output missing empty state:\n%s", outText)
	}

	// Kill bg_1 via appBackgroundAdapter and confirm footer indicator clears.
	bgAdapter := appBackgroundAdapter{app: inst}
	listed := bgAdapter.ListBackground()
	if len(listed) != 1 || listed[0].ID != "bg_1" || !listed[0].Running {
		t.Fatalf("unexpected ListBackground: %+v", listed)
	}
	killedInfo, err := bgAdapter.KillBackground(t.Context(), "bg_1")
	if err != nil || killedInfo.Running || !killedInfo.Killed {
		t.Fatalf("KillBackground(bg_1): info=%+v err=%v", killedInfo, err)
	}
	time.Sleep(10 * time.Millisecond)
	if strings.Contains(inst.footerDetail(), " bg") {
		t.Errorf("footerDetail() after kill still shows bg count: %q", inst.footerDetail())
	}
}

func TestTheFooterNamesTheModelThatPlans(t *testing.T) {
	t.Parallel()
	router, err := llm.NewRouter(map[string]llm.Client{"default": nil}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "worker"}, Strong: config.ModelSpec{Model: "planner", ReasoningEffort: "high"},
	})
	if err != nil {
		t.Fatal(err)
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a := &app{LLMRouter: router, Authorizer: auth}
	for mode, want := range map[agent.Mode]string{agent.ModeAuto: "worker", agent.ModePlan: "planner · high"} {
		if err := a.Authorizer.SetMode(mode); err != nil {
			t.Fatal(err)
		}
		if got := a.footerDetail(); got != want {
			t.Errorf("%s: footer = %q, want %q", mode, got, want)
		}
	}
}
