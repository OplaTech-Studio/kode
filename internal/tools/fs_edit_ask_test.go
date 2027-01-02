package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// AskBeforeReplacing makes writes to a protected file ask in accept-edits
// mode, whatever name reaches it (a hard link here), and stops at release.
func TestAskBeforeReplacingProtectsTheFileByIdentityUntilReleased(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	root := env.ws.WorktreeRoot
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "AGENTS.md"), filepath.Join(root, "alias.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "other.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var prompts []string
	appr := &fakeApprover{interactive: true, onEdit: func(req ui.EditPrompt) (ui.ApprovalResult, error) {
		if req.Recheck != nil && req.Recheck() {
			t.Errorf("Recheck would approve the protected write to %s silently", req.Path)
		}
		if !req.EveryMode { // so that -p names no mode which would let it through
			t.Errorf("the question about %s does not say that every mode asks it", req.Path)
		}
		prompts = append(prompts, req.Path)
		return ui.ApprovalResult{Approved: false, Choice: ui.ChoiceNo}, nil
	}}
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer,
		ReadTracker: env.tracker, Approver: appr, SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	ctx := context.Background()
	for _, p := range []string{"AGENTS.md", "alias.md", "other.md"} {
		if out, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{"path": p})); err != nil || out.IsError {
			t.Fatalf("read %s: %+v %v", p, out, err)
		}
	}

	release := reg.AskBeforeReplacing("AGENTS.md")
	for _, p := range []string{"AGENTS.md", "alias.md"} {
		out, err := reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": p, "content": "replaced\n"}))
		if err != nil || !out.UserRejected {
			t.Fatalf("write_file %s while protected: %+v %v", p, out, err)
		}
	}
	if out, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{"path": "other.md", "old_text": "x", "new_text": "y"})); err != nil || out.IsError {
		t.Fatalf("unprotected edit asked or failed: %+v %v", out, err)
	}
	if len(prompts) != 2 {
		t.Fatalf("dialogs = %v, want AGENTS.md and alias.md", prompts)
	}

	release()
	if out, err := reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{"path": "AGENTS.md", "old_text": "rules", "new_text": "rules v2"})); err != nil || out.IsError {
		t.Fatalf("edit after release: %+v %v", out, err)
	}
	if len(prompts) != 2 {
		t.Fatalf("edit after release asked again: %v", prompts)
	}
}
