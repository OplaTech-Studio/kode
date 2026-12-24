package dap_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/dap"
)

func startPaused(t *testing.T, handler func(cmd string, args json.RawMessage, peer *fakeDAPPeer)) *dap.Manager {
	t.Helper()
	env := newDAPEnv(t, agent.ModeAuto, true)
	env.handler = handler
	mgr := env.newManager(t, "")
	ctx := context.Background()
	if out, err := mgr.Break(ctx, dap.BreakRequest{File: "main.go", Line: 4}); err != nil || out.IsError {
		t.Fatalf("break: %+v %v", out, err)
	}
	if out, err := mgr.Start(ctx, dap.StartRequest{Program: "."}); err != nil || out.IsError {
		t.Fatalf("start: %+v %v", out, err)
	}
	return mgr
}

// When the adapter refuses a step, the target is still paused where it was.
func TestRefusedStepKeepsTheTargetPaused(t *testing.T) {
	t.Parallel()
	for _, refused := range []string{"next", "continue"} {
		mgr := startPaused(t, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			if cmd != refused {
				peer.defaultHandle(cmd)
				return
			}
			peer.sendJSON(map[string]any{"seq": peer.seq.Add(1), "type": "response", "request_seq": peer.lastReqSeq(), "command": cmd, "success": false, "message": "cannot step now"})
		})
		ctx := context.Background()
		resume := func() string {
			if refused == "continue" {
				out, _ := mgr.Continue(ctx)
				return out.Content
			}
			out, _ := mgr.Step(ctx, "over")
			return out.Content
		}
		first := resume()
		stack, err := mgr.Stack(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if stack.IsError {
			t.Errorf("%s refused with %q; the target never moved, yet debug_stack says: %s", refused, first, stack.Content)
		}
		if !strings.Contains(first, "cannot step now") {
			t.Errorf("%s: the refusal is not reported: %s", refused, first)
		}
	}
}

// A refusal because the program is gone ends the session; the target must not
// look paused forever.
func TestContinueRefusedAfterTheExitEndsTheSession(t *testing.T) {
	t.Parallel()
	var exited atomic.Bool
	mgr := startPaused(t, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "continue" {
			exited.Store(true)
		}
		if !exited.Load() || cmd == "disconnect" {
			peer.defaultHandle(cmd)
			return
		}
		peer.sendJSON(map[string]any{"seq": peer.seq.Add(1), "type": "response", "request_seq": peer.lastReqSeq(), "command": cmd, "success": false, "message": "Process 42 has exited with status 3"})
	})
	ctx := context.Background()
	_, _ = mgr.Continue(ctx)
	out, err := mgr.Continue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.Summary != "exited (3)" {
		t.Fatalf("the program has exited with status 3, yet debug_continue says %q: %s", out.Summary, out.Content)
	}
}

// A session that ends without an exit code must not be reported as exit 0.
func TestEndWithoutAnExitCodeIsNotExitZero(t *testing.T) {
	t.Parallel()
	mgr := startPaused(t, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		if cmd != "continue" {
			peer.defaultHandle(cmd)
			return
		}
		peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
		peer.event("output", map[string]any{"category": "console", "output": "Process 42 has exited with status 3\n"})
		peer.event("terminated", map[string]any{})
	})
	out, err := mgr.Continue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.Summary, "(0)") {
		t.Fatalf("summary %q for:\n%s", out.Summary, out.Content)
	}
}

// An adapter that exits before it connects must fail debug_start at once.
func TestAdapterThatExitsBeforeConnectingFailsAtOnce(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := newDAPEnv(t, agent.ModeAuto, true)
	mgr, err := dap.NewManager(dap.ManagerOptions{
		Config: config.DefaultConfig(), Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.auth, Approver: env.approver,
		Adapters: []dap.AdapterSpec{{
			Language: "go", Name: "dies", Binary: "dies", Extensions: []string{".go"}, Transport: dap.TransportUnixClient,
			Args: []string{"-test.run=^$"}, AdapterID: "dies",
			AddrArg:         func(string) string { return "-test.v=false" },
			BuildLaunchArgs: func(dap.LaunchTarget) (map[string]any, error) { return map[string]any{"request": "launch"}, nil },
		}},
		LookPath: func(string) (string, error) { return self, nil },
		CallWait: 5 * time.Second, LaunchWait: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	start := time.Now()
	out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("the adapter exited at once, but debug_start returned after %s (launch timeout 5s): %s", d.Round(time.Millisecond), out.Content)
	}
}

type brokenWriteConn struct{ net.Conn }

func (brokenWriteConn) Write([]byte) (int, error) { return 0, errors.New("write |1: broken pipe") }

// A failed write must fail the request and mark the client dead.
func TestFailedWriteFailsTheRequest(t *testing.T) {
	t.Parallel()
	local, remote := net.Pipe()
	defer func() { _ = remote.Close() }()
	c := dap.NewClient(brokenWriteConn{local}, dap.AdapterSpec{}, nil)
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err := c.Initialize(ctx, "dlv")
	if d := time.Since(start); d > time.Second || !c.Dead() {
		t.Fatalf("write failed at once; Initialize returned after %s with %v, Dead() = %v", d.Round(time.Millisecond), err, c.Dead())
	}
}

// A task worktree is a checkout of a project the user has decided about, so its
// debugger does not ask for that trust again, and another checkout does.
func TestATaskWorktreeSharesTheTrustOfItsProject(t *testing.T) {
	t.Parallel()
	env := newBreakEnv(t, nil)
	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	if n := len(env.approver.trustPrompts); n != 1 {
		t.Fatalf("%d trust dialogs in the project", n)
	}
	project := env.ws.WorktreeRoot
	task := filepath.Join(env.base, "task")
	if err := errors.Join(os.Mkdir(task, 0o700), os.CopyFS(task, os.DirFS(project))); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	env.ws.WorktreeRoot, env.ws.CWD, env.wsRoot = task, task, root
	env.trustRoot = project
	env.reg = env.newRegistry(t, env.newManager(t, ""))
	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	if n := len(env.approver.trustPrompts); n != 1 {
		t.Errorf("%d trust dialogs with the task worktree", n)
	}
	env.trustRoot = ""
	env.reg = env.newRegistry(t, env.newManager(t, ""))
	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	if n := len(env.approver.trustPrompts); n != 2 {
		t.Errorf("%d trust dialogs with an unrelated checkout", n)
	}
}
