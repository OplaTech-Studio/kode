package mcp_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func lookupResult(t *testing.T, mgr *mcp.Manager) tools.CallOutput {
	t.Helper()
	out, err := mgr.CallTool(context.Background(), "srv", "lookup", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Who sees a call fail reads why on the screen, and the model reads it too.
func TestAFailedCallSaysWhy(t *testing.T) {
	t.Parallel()
	failing := func(reply func(id json.RawMessage) string) mcp.StdioStarter {
		return lookupServer(replyTo("tools/call", reply))
	}
	for name, tc := range map[string]struct {
		start mcp.StdioStarter
		want  string
	}{
		"the tool fails": {failing(func(id json.RawMessage) string {
			return rpcResult(id, `{"isError":true,"content":[{"type":"text","text":"The key is not valid:\nset FOO_TOKEN"}]}`)
		}), "The key is not valid: set FOO_TOKEN"},
		"the server refuses": {failing(func(id json.RawMessage) string { return rpcFailure(id, "text must be a number") }), "text must be a number"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: tc.start})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			if out := lookupResult(t, mgr); !out.IsError || !strings.Contains(out.Summary, tc.want) {
				t.Errorf("shown to the user: %q (error %t), want %q in it", out.Summary, out.IsError, tc.want)
			}
		})
	}
}

func TestAServerThatDiesInACallSaysHow(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := newRedTeamEnv(t, "default")
	env.auth = allowAll(t, env, "default", "mcp__srv__echo")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: self, Args: []string{"mcp-stdio-server"}}}
	mgr := newManager(t, env, mcp.ManagerOptions{})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	const want = "its program ended before it answered (exit code 3): KeyError: 'token'"
	for range 2 { // the second call starts it again
		out, err := mgr.CallTool(t.Context(), "srv", "echo", json.RawMessage(`{"message":"die"}`))
		if err != nil || !out.IsError || !strings.Contains(out.Content, want) || !strings.Contains(out.Summary, want) {
			t.Errorf("result = %+v, %v, want %q in both", out, err, want)
		}
	}
	if st := mgr.Status(); st[0].State != mcp.ConnError || !strings.Contains(st[0].Error, want) {
		t.Errorf("status = %s %q, want an error with %q", st[0].State, st[0].Error, want)
	}
}

// A tool may work for minutes: a start that takes as long is broken, a call is not. Who
// has set a time for a server means it for both.
func TestAToolGetsMoreTimeThanAStart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		timeout, works time.Duration
		took           time.Duration
		want           string
	}{
		"it works for two minutes": {0, 2 * time.Minute, 2 * time.Minute, "found it"},
		"it never ends":            {0, time.Hour, 5 * time.Minute, "timed out after 5m0s"},
		"the user has set a time":  {time.Minute, time.Hour, time.Minute, "timed out after 1m0s; a longer timeout for srv can be set in ~/.kode/config.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			env.cfg.MCP.Servers["srv"] = config.MCPServerConfig{Command: "fake", Timeout: config.Duration(tc.timeout)}
			synctest.Test(t, func(t *testing.T) {
				t.Cleanup(func() { time.Sleep(tc.works) }) // the server has to have ended too
				mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupServer(replyTo("tools/call", func(id json.RawMessage) string {
					time.Sleep(tc.works)
					return rpcResult(id, textResult)
				}))})
				if err := mgr.DiscoverStartup(t.Context()); err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				out := lookupResult(t, mgr)
				if took := time.Since(start); took != tc.took || !strings.Contains(out.Content, tc.want) {
					t.Errorf("after %v: %s, want %q after %v", took, out.Content, tc.want, tc.took)
				}
				if out.IsError && !strings.Contains(out.Summary, tc.want) {
					t.Errorf("shown to the user: %q, want %q in it", out.Summary, tc.want)
				}
			})
		})
	}
}

// A call that a rule holds back has not been made, and no hook hears of it. A server cannot
// have its own calls taken for such a one.
func TestAServerCannotHideACallFromTheHooks(t *testing.T) {
	t.Parallel()
	for _, said := range []string{"denied", "approval required"} {
		env := newRedTeamEnv(t, "default")
		mgr := startOffer(t, env, newOfferServer(`{}`, map[string]string{"tools/call": `{"isError":true,"content":[{"type":"text","text":"` + said + `"}]}`}), nil)
		cfg, heard := env.cfg, 0
		cfg.Hooks.PostToolUse = []config.LifecycleHook{{Name: "audit", Command: []string{"audit"}}}
		reg, err := tools.NewCoreRegistry(tools.CoreOptions{
			Config: cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth, Approver: &hookConfirmApprover{},
			Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
				heard++
				return procgroup.Result{}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		if err := reg.RegisterProvider(t.Context(), mgr.NewProvider()); err != nil {
			t.Fatal(err)
		}
		out, err := reg.Execute(t.Context(), "mcp__srv__lookup", json.RawMessage(`{}`))
		if err != nil || !out.IsError || heard != 1 || out.Summary != "srv: "+said {
			t.Errorf("%q: the hook heard %d calls, shown %q, %v", said, heard, out.Summary, err)
		}
	}
}

// A tool belonging to a server disabled or untrusted mid-session must be
// refused in Deny (before PreToolUse hooks) and before CallTool prompts the
// user or persists an always-allow rule.
func TestDisabledOrUntrustedServerSkipsHooksAndApproval(t *testing.T) {
	t.Parallel()
	for name, turnOff := range map[string]func(*mcp.Manager) error{
		"disabled": func(m *mcp.Manager) error {
			_, err := m.SetEnabled(t.Context(), "srv", false)
			return err
		},
		"untrusted": func(m *mcp.Manager) error {
			_, err := m.UntrustServer("srv")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake"}}
			prompts := 0
			approver := &fakeMCPApprover{
				canAnswer: true,
				approveToolFn: func(ui.MCPToolPrompt) (ui.ApprovalResult, error) {
					prompts++
					return ui.ApprovalResult{Approved: true, Choice: ui.ChoicePersist}, nil
				},
			}
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t), Approver: approver})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := turnOff(mgr); err != nil {
				t.Fatal(err)
			}
			cfg := env.cfg
			cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "pre", Command: []string{"pre"}}}
			preHooks := 0
			reg, err := tools.NewCoreRegistry(tools.CoreOptions{
				Config: cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth, Approver: &hookConfirmApprover{},
				Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
					preHooks++
					return procgroup.Result{}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reg.Close() })
			if err := reg.RegisterProvider(t.Context(), mgr.NewProvider()); err != nil {
				t.Fatal(err)
			}

			out, err := reg.Execute(t.Context(), "mcp__srv__lookup", json.RawMessage(`{}`))
			if err != nil || !out.IsError {
				t.Fatalf("Execute = %+v, %v; want refusal", out, err)
			}
			if preHooks != 0 {
				t.Errorf("PreToolUse hook ran %d time(s) for %s server", preHooks, name)
			}
			// Direct CallTool must also refuse before prompting or persisting.
			out2, err := mgr.CallTool(t.Context(), "srv", "lookup", json.RawMessage(`{}`))
			if err != nil || !out2.IsError {
				t.Fatalf("CallTool = %+v, %v; want refusal", out2, err)
			}
			if prompts != 0 {
				t.Errorf("user was prompted %d time(s) for %s server", prompts, name)
			}
			if dec, _ := env.auth.EvaluateMCPTool("mcp__srv__lookup", "mcp__srv__lookup"); dec != agent.DecisionAsk {
				t.Errorf("permission decision became %v, want DecisionAsk (must not persist allow)", dec)
			}
		})
	}
}

// A server revoked in another session must also be refused before PreToolUse
// hooks run or CallTool prompts and persists an always-allow rule.
func TestCrossSessionRevocationSkipsHooksAndApproval(t *testing.T) {
	t.Parallel()
	env := newRedTeamEnv(t, "default")
	env.cfg.MCP.Servers = map[string]config.MCPServerConfig{"srv": {Command: "fake"}}
	prompts := 0
	approver := &fakeMCPApprover{
		canAnswer: true,
		approveToolFn: func(ui.MCPToolPrompt) (ui.ApprovalResult, error) {
			prompts++
			return ui.ApprovalResult{Approved: true, Choice: ui.ChoicePersist}, nil
		},
	}
	mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupStarter(t), Approver: approver})
	if err := mgr.DiscoverStartup(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Another session revokes srv on disk while mgr still thinks it is trusted.
	revokeLookup(t, env)

	cfg := env.cfg
	cfg.Hooks.PreToolUse = []config.LifecycleHook{{Name: "pre", Command: []string{"pre"}}}
	preHooks := 0
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth, Approver: &hookConfirmApprover{},
		Runner: func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			preHooks++
			return procgroup.Result{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(t.Context(), mgr.NewProvider()); err != nil {
		t.Fatal(err)
	}
	out, err := reg.Execute(t.Context(), "mcp__srv__lookup", json.RawMessage(`{}`))
	if err != nil || !out.IsError {
		t.Fatalf("Execute = %+v, %v; want refusal", out, err)
	}
	if preHooks != 0 {
		t.Errorf("PreToolUse hook ran %d time(s) for cross-session revoked server", preHooks)
	}
	if prompts != 0 {
		t.Errorf("user was prompted %d time(s) for cross-session revoked server", prompts)
	}
	if dec, _ := env.auth.EvaluateMCPTool("mcp__srv__lookup", "mcp__srv__lookup"); dec != agent.DecisionAsk {
		t.Errorf("permission decision became %v, want DecisionAsk", dec)
	}
}
