package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type fakeAskApprover struct {
	canAnswer bool
	lastReq   ui.AskPrompt
	result    ui.AskResult
	err       error
}

func (f *fakeAskApprover) CanAnswer() bool { return f.canAnswer }
func (f *fakeAskApprover) ApproveEdit(context.Context, ui.EditPrompt) (ui.ApprovalResult, error) {
	return ui.ApprovalResult{}, nil
}
func (f *fakeAskApprover) ApproveShell(context.Context, ui.ShellPrompt) (ui.ApprovalResult, error) {
	return ui.ApprovalResult{}, nil
}
func (f *fakeAskApprover) ApproveExternalRead(context.Context, ui.ExternalReadPrompt) (ui.ReadScope, error) {
	return ui.ReadDenied, nil
}
func (f *fakeAskApprover) ApproveProjectHooks(context.Context, ui.ProjectHooksPrompt) (bool, error) {
	return false, nil
}
func (f *fakeAskApprover) AskUser(_ context.Context, req ui.AskPrompt) (ui.AskResult, error) {
	f.lastReq = req
	return f.result, f.err
}

func newAskTestRegistry(t *testing.T, mode string, approver tools.Approver) *tools.Registry {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ws, err := config.ResolveWorkspace(repoDir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	cfg := config.DefaultConfig()
	cfg.Permissions.DefaultMode = mode
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       cfg.Permissions,
		WorktreeRoot: ws.WorktreeRoot,
		HomeKodeDir:  ws.HomeDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:        cfg,
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Authorizer:    auth,
		Approver:      approver,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	return reg
}

func TestAskUserToolWorksInPlanModeAndValidatesInputs(t *testing.T) {
	t.Parallel()

	asker := &fakeAskApprover{
		canAnswer: true,
		result: ui.AskResult{
			Answers: []ui.AskAnswer{
				{Header: "Route cũ", Question: "Xử lý route cũ?", Selected: []string{"Xoá hẳn (Recommended)"}},
			},
		},
	}
	// Must work even in read-only plan mode!
	reg := newAskTestRegistry(t, "plan", asker)

	rawArgs := json.RawMessage(`{
		"questions": [{
			"header": "Route cũ",
			"question": "Xử lý route cũ?",
			"options": [
				{"label": "Xoá hẳn (Recommended)", "description": "Bỏ hẳn /admin/v1"},
				{"label": "Giữ song song", "description": "Giữ lại cho operator"}
			]
		}]
	}`)

	out, err := reg.Execute(context.Background(), "ask_user", rawArgs)
	if err != nil || out.IsError {
		t.Fatalf("ask_user in plan mode = (%+v, %v)", out, err)
	}
	if out.Summary != "1 answer" {
		t.Errorf("summary = %q, want '1 answer'", out.Summary)
	}
	if !strings.Contains(out.Content, "Xoá hẳn (Recommended)") {
		t.Errorf("tool_result missing selected answer:\n%s", out.Content)
	}

	// Sub-agent cannot directly interrupt the user with ask_user.
	subCtx := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "task-1",
		IsSubagent: true,
	})
	subOut, subErr := reg.Execute(subCtx, "ask_user", rawArgs)
	if subErr != nil || !subOut.IsError || !strings.Contains(subOut.Content, "main agent") {
		t.Fatalf("expected sub-agent ask_user rejection, got (%+v, %v)", subOut, subErr)
	}

	// Validation: fewer than 2 options rejected.
	badOut, badErr := reg.Execute(context.Background(), "ask_user", json.RawMessage(`{"questions":[{"question":"q?","options":[{"label":"only one"}]}]}`))
	if badErr != nil || !badOut.IsError {
		t.Fatalf("expected validation error for <2 options, got (%+v, %v)", badOut, badErr)
	}
}

func TestAskUserToolHandlesHeadlessCancelAndCtrlC(t *testing.T) {
	t.Parallel()

	rawArgs := json.RawMessage(`{"questions":[{"question":"Pick?","options":[{"label":"A"},{"label":"B"}]}]}`)

	t.Run("headless mode fails gracefully without hanging", func(t *testing.T) {
		t.Parallel()
		reg := newAskTestRegistry(t, "default", &fakeAskApprover{
			canAnswer: true,
			result:    ui.AskResult{Cancelled: true, Headless: true},
		})
		out, err := reg.Execute(context.Background(), "ask_user", rawArgs)
		if err != nil || !out.IsError || !strings.Contains(out.Content, "non-interactive") {
			t.Fatalf("headless ask_user = (%+v, %v)", out, err)
		}
	})

	t.Run("Ctrl+C propagates ErrInputInterrupted", func(t *testing.T) {
		t.Parallel()
		reg := newAskTestRegistry(t, "default", &fakeAskApprover{
			canAnswer: true,
			result:    ui.AskResult{Cancelled: true},
			err:       ui.ErrInputInterrupted,
		})
		_, err := reg.Execute(context.Background(), "ask_user", rawArgs)
		if !errors.Is(err, ui.ErrInputInterrupted) {
			t.Fatalf("expected ErrInputInterrupted, got %v", err)
		}
	})
}

func TestAskUserToolFlattensAndCapsDialogText(t *testing.T) {
	t.Parallel()

	asker := &fakeAskApprover{canAnswer: true, result: ui.AskResult{Answers: []ui.AskAnswer{{Selected: []string{"A"}}}}}
	reg := newAskTestRegistry(t, "default", asker)
	args, err := json.Marshal(map[string]any{
		"questions": []map[string]any{{
			"header":   "A very long header\nthat wraps",
			"question": "Line one\r\nline two\x1b[31m " + strings.Repeat("q", 400),
			"options": []map[string]any{
				{"label": "first\nsecond\tthird", "description": strings.Repeat("d", 2000)},
				{"label": strings.Repeat("L", 200)},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := reg.Execute(context.Background(), "ask_user", args); err != nil || out.IsError {
		t.Fatalf("ask_user = (%+v, %v)", out, err)
	}
	q := asker.lastReq.Questions[0]
	fields := []struct {
		name     string
		got      string
		maxRunes int
	}{
		{"header", q.Header, 16},
		{"question", q.Question, 300},
		{"label", q.Options[0].Label, 80},
		{"long label", q.Options[1].Label, 80},
		{"description", q.Options[0].Description, 300},
	}
	for _, f := range fields {
		if strings.ContainsAny(f.got, "\n\r\t\x1b") {
			t.Errorf("%s keeps a line break or control: %q", f.name, f.got)
		}
		if n := len([]rune(f.got)); n > f.maxRunes {
			t.Errorf("%s is %d runes, want at most %d", f.name, n, f.maxRunes)
		}
	}
	if q.Options[0].Label != "first second third" || !strings.HasSuffix(q.Options[0].Description, "…") {
		t.Errorf("label %q / description tail %q not flattened or cut", q.Options[0].Label, q.Options[0].Description[len(q.Options[0].Description)-8:])
	}
}

func TestAskUserToolStatusLineHasOneSummary(t *testing.T) {
	t.Parallel()

	asker := &fakeAskApprover{canAnswer: true, result: ui.AskResult{Answers: []ui.AskAnswer{{Selected: []string{"A"}}, {Selected: []string{"B"}}}}}
	reg := newAskTestRegistry(t, "default", asker)
	args := json.RawMessage(`{"questions":[{"question":"One?","options":[{"label":"A"},{"label":"B"}]},{"question":"Two?","options":[{"label":"A"},{"label":"B"}]}]}`)
	out, err := reg.Execute(context.Background(), "ask_user", args)
	if err != nil || out.IsError {
		t.Fatalf("ask_user = (%+v, %v)", out, err)
	}
	_, label := reg.Risk("ask_user", args)
	var buf strings.Builder
	ui.NewRenderer(&buf, ui.NewStyles(true)).ToolStatus("main", label, out.Summary, false)
	if got, want := strings.TrimSpace(buf.String()), "⏺ ask_user\n  ⎿  2 answers"; got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
}
