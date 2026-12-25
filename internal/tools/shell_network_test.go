package tools_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestACommandGetsTheNetworkOnlyWhenAPersonSaysYes(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "auto")
	yes, asked, prints := true, "", "ok"
	var ran *sandbox.Policy
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer, ReadTracker: env.tracker,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
		Approver: &fakeApprover{interactive: true, onShell: func(p ui.ShellPrompt) (ui.ApprovalResult, error) {
			if asked = p.Reason; p.Recheck != nil && p.Recheck() {
				t.Errorf("%s: the dialog would answer itself", p.Command)
			}
			return ui.ApprovalResult{Approved: yes}, nil
		}},
		Runner: func(_ context.Context, _ procgroup.Spec, policy *sandbox.Policy) (procgroup.Result, error) {
			ran = policy
			return procgroup.Result{Stdout: []byte(prints + "\n")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	run := func(ctx context.Context, args map[string]any) tools.CallOutput {
		t.Helper()
		ran, asked = nil, ""
		out, err := reg.Execute(ctx, "bash", mustJSON(t, args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	for name, tc := range map[string]struct {
		args      map[string]any
		asks, net bool
	}{
		"nobody needs it":        {map[string]any{"command": "go vet ./..."}, false, false},
		"the model says so":      {map[string]any{"command": "go vet ./...", "network": true}, true, true},
		"the command shows it":   {map[string]any{"command": "export UV_HTTP_TIMEOUT=120; uv sync --frozen | tail -5"}, true, true},
		"both":                   {map[string]any{"command": "uv pip install x", "network": true}, true, true},
		"a harmless use of uv":   {map[string]any{"command": "uv run pytest"}, false, false},
		"what is allowed anyway": {map[string]any{"command": "ls", "network": true}, true, true},
	} {
		run(t.Context(), tc.args)
		if ran == nil || ran.AllowNetwork != tc.net || strings.Contains(asked, "network") != tc.asks || (asked != "") != tc.asks {
			t.Errorf("%s: asked %q, ran with %+v", name, asked, ran)
		}
	}
	yes = false
	if out := run(t.Context(), map[string]any{"command": "ls", "network": true}); !out.UserRejected || ran != nil {
		t.Errorf("after a no: %+v, ran with %+v", out, ran)
	}
	offline := env.authorizer.NarrowChild(false, nil).WithBounds(agent.Bounds{NoNetwork: true})
	ctx := tools.WithAgentContext(t.Context(), tools.AgentContext{Name: "worker", IsSubagent: true, Authorizer: offline})
	if out := run(ctx, map[string]any{"command": "ls", "network": true}); !out.IsError || asked != "" || ran != nil {
		t.Errorf("an agent without network gets %+v, asked %q", out, asked)
	}

	yes = true
	const hint = `"network": true`
	for text, want := range map[string]bool{
		"error: dns error: failed to lookup address information": true, "curl: (6) Could not resolve host: pypi.org": true,
		"panic: httptest: failed to listen on a port: listen tcp6 [::1]:0: bind: operation not permitted\n" + strings.Repeat("\t/usr/local/go/src/testing/testing.go:2136\n", 40): true,
		"    self.socket.bind(self.server_address)\n    ~~~~~~~~~^^^^^^^^^^^\nPermissionError: [Errno 1] Operation not permitted":                                                 true,
		"Error: listen EPERM: operation not permitted 127.0.0.1": true, "bind: permission denied": true, "rm: x: Operation not permitted": false,
		"all tests passed": false, "no such host" + strings.Repeat("\nmore output of a long log", 200): false,
	} {
		prints = text
		if out := run(t.Context(), map[string]any{"command": "go vet ./... | tail"}); strings.Contains(out.Content, hint) != want {
			t.Errorf("%.40q: hint = %v", text, !want)
		}
	}
	prints = "Could not resolve host: x"
	if out := run(t.Context(), map[string]any{"command": "go vet ./...", "network": true}); strings.Contains(out.Content, hint) {
		t.Error("a command that had the network is told to ask for it")
	}
}
