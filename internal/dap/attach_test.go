package dap_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// attachEnv has one running process, 4242, and records how its debugger is
// asked to begin and to end.
type attachEnv struct {
	*breakEnv
	proc    procgroup.ProcessInfo
	lookups atomic.Int32
	began   chan string
	ended   chan string
}

func newAttachEnv(t *testing.T, mode agent.Mode) *attachEnv {
	t.Helper()
	env := &attachEnv{breakEnv: newBreakEnv(t, allCaps), began: make(chan string, 4), ended: make(chan string, 4)}
	if err := env.auth.SetMode(mode); err != nil {
		t.Fatal(err)
	}
	env.install(t, "lldb-dap")
	env.write(t, "out/tool", elf, 0o700)
	tool := filepath.Join(env.ws.WorktreeRoot, "out", "tool")
	env.proc = procgroup.ProcessInfo{PID: 4242, PPID: 1, UID: os.Getuid(), EUID: os.Geteuid(), Executable: tool, Args: []string{"tool", "--port", "80 80"}, Started: "1"}
	env.inspect = func(pid int) (procgroup.ProcessInfo, error) {
		env.lookups.Add(1)
		if pid != env.proc.PID {
			return procgroup.ProcessInfo{}, fmt.Errorf("no process %d", pid)
		}
		return env.proc, nil
	}
	next := env.handler
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "attach":
			env.began <- string(args)
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			peer.event("initialized", map[string]any{})
			return
		case "disconnect":
			env.ended <- string(args)
		}
		next(cmd, args, peer)
	}
	env.mgr = env.newManager(t, "")
	env.reg = env.newRegistry(t, env.mgr)
	return env
}

func TestAttachAsksInEveryModeAndLetsTheProcessGoOn(t *testing.T) {
	t.Parallel()
	for _, mode := range []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModeAuto} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			env := newAttachEnv(t, mode)
			env.ok(t, "debug_attach", `{"pid":4242}`, "attached to 4242 (tool)")
			if got := <-env.began; got != `{"pid":4242,"stopOnEntry":true}` {
				t.Errorf("attach request = %s", got)
			}
			if n := len(env.approver.startPrompts); n != 1 {
				t.Fatalf("%d dialogs", n)
			}
			if got := env.approver.startPrompts[0]; got.PID != 4242 || got.Target != env.proc.Executable || got.Args != "tool --port '80 80'" || !strings.Contains(got.Reason, "outside the sandbox") {
				t.Errorf("dialog = %+v", got)
			}
			env.ok(t, "debug_stop", `{}`, "detached from process 4242 (tool)")
			env.ok(t, "debug_attach", `{"pid":4242}`, "attached to")
			if n := len(env.approver.startPrompts); n != 2 {
				t.Errorf("%d dialogs after the second attach", n)
			}
			env.approver.canAnswer = false
			env.refused(t, "debug_attach", `{"pid":4242}`, "requires interactive approval")
			if err := env.mgr.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if got := <-env.ended; !strings.Contains(got, `"terminateDebuggee":false`) {
					t.Errorf("disconnect request = %s", got)
				}
			}
		})
	}
}

func TestAttachIsRefused(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		prepare func(*attachEnv)
		pid     int
		want    string
	}{
		{"no such process", func(*attachEnv) {}, 7, "no process 7"},
		{"no process id", func(*attachEnv) {}, 0, "no process 0"},
		{"another user's", func(e *attachEnv) { e.proc.UID++ }, 4242, "belongs to another user"},
		{"one with another user's rights", func(e *attachEnv) { e.proc.EUID++ }, 4242, "belongs to another user"},
		{"kode", func(e *attachEnv) { e.proc.PID = os.Getpid() }, os.Getpid(), "is kode itself"},
		{"what kode runs in", func(e *attachEnv) { e.proc.PID = os.Getppid() }, os.Getppid(), "is kode itself, or the shell"},
		{"another kode", func(e *attachEnv) { e.proc.Executable = self }, 4242, "is another kode"},
		{"one that hides its program", func(e *attachEnv) { e.proc.Executable = "" }, 4242, "does not tell which program"},
		{"declined", func(e *attachEnv) { e.approver.allowStart = false }, 4242, "declined by user"},
		{"nobody to ask", func(e *attachEnv) { e.approver.canAnswer = false }, 4242, "not trusted to run"},
		{"plan mode", func(e *attachEnv) { _ = e.auth.SetMode(agent.ModePlan) }, 4242, "plan"},
		{"an adapter that is gone", func(e *attachEnv) { _ = os.Remove(filepath.Join(e.safeBin, "lldb-dap")) }, 4242, "lldb-dap not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newAttachEnv(t, agent.ModeAuto)
			tc.prepare(env)
			env.refused(t, "debug_attach", fmt.Sprintf(`{"pid":%d}`, tc.pid), tc.want)
			if n := env.spawned.Load(); n != 0 {
				t.Errorf("%d debuggers started", n)
			}
		})
	}
}

// Between the question and the answer the process can end and its id go to
// another one.
func TestAttachNoticesAnotherProcessWithTheSameID(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*procgroup.ProcessInfo) error{
		"started later":   func(p *procgroup.ProcessInfo) error { p.Started = "2"; return nil },
		"another program": func(p *procgroup.ProcessInfo) error { p.Executable += "2"; return nil },
		"ended":           func(*procgroup.ProcessInfo) error { return errors.New("no process") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newAttachEnv(t, agent.ModeAuto)
			first := env.inspect
			env.inspect = func(pid int) (procgroup.ProcessInfo, error) {
				proc, err := first(pid)
				if len(env.approver.startPrompts) > 0 {
					err = errors.Join(err, change(&proc))
				}
				return proc, err
			}
			env.mgr = env.newManager(t, "")
			env.reg = env.newRegistry(t, env.mgr)
			env.refused(t, "debug_attach", `{"pid":4242}`, "no longer the one you were asked about")
			if n := env.spawned.Load(); n != 0 {
				t.Errorf("%d debuggers started", n)
			}
		})
	}
}

// In auto mode an expression that only reads does not ask, because the program
// is in the sandbox. An attached one is not, and only in Go do operators never
// run code of the program.
func TestExpressionsInAnAttachedProcessAsk(t *testing.T) {
	t.Parallel()
	env := newAttachEnv(t, agent.ModeAuto)
	env.ok(t, "debug_attach", `{"pid":4242}`, "attached to")
	env.ok(t, "debug_eval", `{"expr":"a + b"}`, "")
	if n := len(env.approver.evalPrompts); n != 1 || !strings.Contains(env.approver.evalPrompts[0].Reason, "process 4242 (tool), outside the sandbox") {
		t.Fatalf("dialogs = %+v", env.approver.evalPrompts)
	}
	env.approver.allowEval = false
	env.refused(t, "debug_eval", `{"expr":"b"}`, "declined")
	env.refused(t, "debug_break", `{"file":"main.go","line":4,"condition":"a == b"}`, "declined")

	env.approver.allowEval = true
	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	before := len(env.approver.evalPrompts)
	env.ok(t, "debug_eval", `{"expr":"a + b"}`, "")
	if n := len(env.approver.evalPrompts) - before; n != 0 {
		t.Errorf("%d dialogs in a session that is in the sandbox", n)
	}
}

func TestDelveAttachesToGoPrograms(t *testing.T) {
	t.Parallel()
	env := newAttachEnv(t, agent.ModeAuto)
	goProgram, err := os.Executable() // a copy, so it is not taken for kode
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(goProgram)
	if err != nil {
		t.Fatal(err)
	}
	env.write(t, "out/server", string(raw), 0o700)
	env.proc.Executable = filepath.Join(env.ws.WorktreeRoot, "out", "server")
	env.ok(t, "debug_attach", `{"pid":4242}`, "attached to 4242 (server)")
	if got := <-env.began; got != `{"mode":"local","processId":4242,"stopOnEntry":true}` {
		t.Errorf("attach request = %s", got)
	}
	if got, ok := env.lastBin.Load().(string); !ok || filepath.Base(got) != "dlv" {
		t.Errorf("adapter = %q", got)
	}
	env.ok(t, "debug_eval", `{"expr":"a + b"}`, "")
	if n := len(env.approver.evalPrompts); n != 0 {
		t.Errorf("%d dialogs for a Go expression that only reads", n)
	}
	env.ok(t, "debug_eval", `{"expr":"f(a)"}`, "")
	if n := len(env.approver.evalPrompts); n != 1 {
		t.Errorf("%d dialogs for a call", n)
	}
	if st := env.mgr.Status(); !st.Active || st.Mode != "attach" {
		t.Errorf("status = %+v", st)
	}
}
