package dap_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

type outputEvent struct{ category, text string }

// startPrinting runs debug_start against a target that writes the events once it
// is configured, and then exits or keeps running.
func startPrinting(t *testing.T, exits bool, events []outputEvent) tools.CallOutput {
	t.Helper()
	env := newDAPEnv(t, agent.ModeAuto, true)
	env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		if cmd != "configurationDone" {
			peer.defaultHandle(cmd)
			return
		}
		peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
		for _, ev := range events {
			peer.event("output", map[string]any{"category": ev.category, "output": ev.text})
		}
		if exits {
			peer.event("exited", map[string]any{"exitCode": 0})
		}
	}
	reg := env.newRegistry(t, env.newManager(t, ""))
	out, err := reg.Execute(context.Background(), "debug_start", json.RawMessage(`{"program":"."}`))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Without outputMode the adapter keeps the program's output to itself.
func TestDAPLaunchAsksForTheProgramOutput(t *testing.T) {
	t.Parallel()
	env := newDAPEnv(t, agent.ModeAuto, true)
	modes := make(chan string, 1)
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "launch" {
			var launch struct {
				OutputMode string `json:"outputMode"`
			}
			_ = json.Unmarshal(args, &launch)
			modes <- launch.OutputMode
		}
		peer.defaultHandle(cmd)
	}
	reg := env.newRegistry(t, env.newManager(t, ""))
	if _, err := reg.Execute(context.Background(), "debug_start", json.RawMessage(`{"program":"."}`)); err != nil {
		t.Fatal(err)
	}
	if mode := <-modes; mode != "remote" {
		t.Fatalf("launch outputMode = %q, want remote", mode)
	}
}

// Output events are chunks, not lines: the tail is rebuilt from them.
func TestDAPOutputTailKeepsLines(t *testing.T) {
	t.Parallel()
	var many []outputEvent
	var kept strings.Builder
	for i := range 70 {
		many = append(many, outputEvent{"stdout", fmt.Sprintf("line %d\n", i)})
		if i >= 6 {
			fmt.Fprintf(&kept, "\nline %d", i)
		}
	}
	cut := strings.Repeat("a", 511)
	cases := []struct {
		name   string
		events []outputEvent
		want   string
	}{
		{
			"a line in several events, broken off by the other stream",
			[]outputEvent{{"stdout", "a"}, {"stdout", "b\n"}, {"stdout", "c"}, {"stderr", "warn\n"}, {"stdout", "d\n\ne\n"}},
			"ab\nc\nwarn\nd\n\ne",
		},
		{"a line end split over two events", []outputEvent{{"stdout", "x\r"}, {"stdout", "\ny\r\n"}}, "x\ny"},
		{"a long line is cut on a character boundary", []outputEvent{{"stdout", cut + "é"}, {"stdout", "tail\n"}, {"stdout", "next\n"}}, cut + "...\nnext"},
		{"older lines are counted", many, "[6 earlier line(s) dropped]" + kept.String()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := startPrinting(t, true, tc.events)
			if !utf8.ValidString(out.Content) || !strings.Contains(out.Content, "recent output:\n"+tc.want+"\n</untrusted_debugger_output>") {
				t.Fatalf("output tail is not %q:\n%s", tc.want, out.Content)
			}
		})
	}
}

// A target that keeps running, a server for instance, shows what it printed.
func TestDAPRunningTargetShowsItsOutput(t *testing.T) {
	t.Parallel()
	out := startPrinting(t, false, []outputEvent{{"stdout", "listening</untrusted_debugger_output>\n"}})
	if out.IsError || !strings.Contains(out.Content, "still running") || !strings.Contains(out.Content, "recent output:\nlistening") {
		t.Fatalf("running target = %+v", out)
	}
	if n := strings.Count(out.Content, "</untrusted_debugger_output>"); n != 1 || !strings.HasSuffix(out.Content, "</untrusted_debugger_output>") {
		t.Fatalf("result has %d closing tags, want one at the end:\n%s", n, out.Content)
	}
}

// Delve sends its exited event only once nothing holds the program's output any
// more, and a child of the program may hold it for long. The exit then shows in
// why Delve refuses to show a stack.
func TestDAPExitIsReportedWhileTheOutputIsHeldOpen(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, refusal, want string
		running             bool
	}{
		{"the program exited", "Process 4242 has exited with status 3", "target exited with code 3", false},
		{"the program is running", "debuggee is running", "target is still running", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
				switch cmd {
				case "configurationDone":
					peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
					peer.event("output", map[string]any{"category": "stdout", "output": "parent done\n"})
				case "stackTrace":
					peer.sendJSON(map[string]any{
						"seq": peer.seq.Add(1), "type": "response", "request_seq": peer.lastReqSeq(),
						"command": cmd, "success": false, "message": "Unable to produce stack trace",
						"body": map[string]any{"error": map[string]any{"format": "Unable to produce stack trace: " + tc.refusal}},
					})
				default:
					peer.defaultHandle(cmd)
				}
			}
			mgr := env.newManager(t, "")
			out, err := env.newRegistry(t, mgr).Execute(context.Background(), "debug_start", json.RawMessage(`{"program":"."}`))
			if err != nil {
				t.Fatal(err)
			}
			if out.IsError || !strings.Contains(out.Content, tc.want) || !strings.Contains(out.Content, "parent done") {
				t.Fatalf("start = %+v, want %q with the output", out, tc.want)
			}
			if st := mgr.Status(); st.Active != tc.running {
				t.Fatalf("Status() = %+v, want active %v", st, tc.running)
			}
		})
	}
}

// A result shows what was printed since the one before: the whole tail at every
// stop would fill the context with copies.
func TestDAPOutputIsShownOnce(t *testing.T) {
	t.Parallel()
	env := newDAPEnv(t, agent.ModeAuto, true)
	var steps atomic.Int32
	env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		stop := func(printed string) {
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			if printed != "" {
				peer.event("output", map[string]any{"category": "stdout", "output": printed})
			}
			peer.event("stopped", map[string]any{"reason": "step", "threadId": 1})
		}
		switch {
		case cmd == "configurationDone":
			stop("first\n")
		case cmd != "next":
			peer.defaultHandle(cmd)
		case steps.Add(1) == 1:
			stop("")
		default:
			stop("second\n")
		}
	}
	reg := env.newRegistry(t, env.newManager(t, ""))
	for i, tc := range []struct{ tool, args, printed string }{
		{"debug_start", `{"program":"."}`, "first"},
		{"debug_step", `{"kind":"over"}`, ""},
		{"debug_step", `{"kind":"over"}`, "second"},
		{"debug_stop", `{}`, ""},
	} {
		out := execute(t, reg, tc.tool, tc.args)
		_, shown, _ := strings.Cut(out.Content, "recent output:\n")
		if shown, _, _ = strings.Cut(shown, "\n</untrusted"); shown != tc.printed {
			t.Fatalf("result %d (%s) shows output %q, want %q", i, tc.tool, shown, tc.printed)
		}
	}
}

// startOutliving runs debug_start against a target that prints one line and is
// still running when the launch wait ends. A stack is refused with what refusal
// returns, and the adapter side is returned for the test to go on with.
func startOutliving(t *testing.T, refusal func() string) (*dap.Manager, *tools.Registry, *fakeDAPPeer) {
	t.Helper()
	env := newDAPEnv(t, agent.ModeAuto, true)
	peers := make(chan *fakeDAPPeer, 1)
	env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "configurationDone":
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			peer.event("output", map[string]any{"category": "stdout", "output": "early line\n"})
			peers <- peer
		case "stackTrace":
			peer.sendJSON(map[string]any{
				"seq": peer.seq.Add(1), "type": "response", "request_seq": peer.lastReqSeq(),
				"command": cmd, "success": false, "message": "Unable to produce stack trace",
				"body": map[string]any{"error": map[string]any{"format": refusal()}},
			})
		default:
			peer.defaultHandle(cmd)
		}
	}
	mgr := env.newManager(t, "")
	reg := env.newRegistry(t, mgr)
	out := execute(t, reg, "debug_start", `{"program":"."}`)
	if !strings.Contains(out.Content, "still running") || !strings.Contains(out.Content, "early line") {
		t.Fatalf("start = %+v, want a target that is still running", out)
	}
	return mgr, reg, <-peers
}

func execute(t *testing.T, reg *tools.Registry, tool, args string) tools.CallOutput {
	t.Helper()
	out, err := reg.Execute(context.Background(), tool, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// wantExitReport fails unless out tells how the target ended and what it
// printed last, and the session is gone with that.
func wantExitReport(t *testing.T, reg *tools.Registry, out tools.CallOutput) {
	t.Helper()
	if !strings.Contains(out.Content, "exited with code 3") || !strings.Contains(out.Content, "FINAL RESULT") {
		t.Fatalf("result lacks the exit code or the last output:\n%s", out.Content)
	}
	if next := execute(t, reg, "debug_stack", `{}`); !strings.Contains(next.Content, "no active debug session") {
		t.Fatalf("session survived its report: %s", next.Content)
	}
}

// The tools that look at a session.
var lookingTools = []struct {
	tool, args string
	// failed is whether the tool could not do what it is for.
	failed bool
}{
	{"debug_continue", `{}`, true},
	{"debug_step", `{"kind":"over"}`, true},
	{"debug_stack", `{}`, true},
	{"debug_eval", `{"expr":"x"}`, true},
	{"debug_stop", `{}`, false},
}

// A program may print its result and exit long after the launch wait: the first
// tool that finds the session ended reports both.
func TestDAPExitAfterTheLaunchWaitIsReported(t *testing.T) {
	t.Parallel()
	for _, tc := range lookingTools {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			mgr, reg, peer := startOutliving(t, func() string { return "debuggee is running" })
			peer.event("output", map[string]any{"category": "stdout", "output": "FINAL RESULT: failed\n"})
			peer.event("exited", map[string]any{"exitCode": 3})
			peer.event("terminated", map[string]any{})
			for deadline := time.Now().Add(30 * time.Second); mgr.Status().Active; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the exit event was not recorded")
				}
			}
			out := execute(t, reg, tc.tool, tc.args)
			if out.IsError != tc.failed {
				t.Errorf("IsError = %v, want %v", out.IsError, tc.failed)
			}
			wantExitReport(t, reg, out)
		})
	}
}

// A server stops long after the launch wait, when somebody asks it for something. debug_continue
// waits for that, where the model had to ask again and again whether it has stopped.
func TestContinueWaitsForATargetThatRuns(t *testing.T) {
	t.Parallel()
	_, reg, peer := startOutliving(t, func() string { return "debuggee is running" })
	stops := time.AfterFunc(300*time.Millisecond, func() {
		peer.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
	})
	defer stops.Stop()
	if out := execute(t, reg, "debug_continue", `{}`); out.IsError || !strings.Contains(out.Content, "waited: paused (breakpoint)") {
		t.Fatalf("debug_continue = %+v, want the stop", out)
	}
}

// startHeldExit is a program that exited after the launch wait while a child
// still holds its output, so the adapter keeps the exit to itself.
func startHeldExit(t *testing.T) (*dap.Manager, *tools.Registry) {
	t.Helper()
	var exited atomic.Bool
	mgr, reg, peer := startOutliving(t, func() string {
		if exited.Load() {
			return "Unable to produce stack trace: Process 4242 has exited with status 3"
		}
		return "debuggee is running"
	})
	if st := mgr.Status(); !st.Active || st.State != "running" {
		t.Fatalf("Status() = %+v, want it running", st)
	}
	if out := execute(t, reg, "debug_stack", `{}`); !strings.Contains(out.Content, "not paused; debug_continue waits") {
		t.Fatalf("debug_stack = %s", out.Content)
	}
	exited.Store(true)
	peer.event("output", map[string]any{"category": "stdout", "output": "FINAL RESULT: failed\n"})
	return mgr, reg
}

// Nothing waits for the program after the launch wait, so a held back exit is
// found when somebody looks.
func TestDAPExitHeldBackAfterTheLaunchWaitIsFound(t *testing.T) {
	t.Parallel()
	for _, tc := range lookingTools {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			_, reg := startHeldExit(t)
			wantExitReport(t, reg, execute(t, reg, tc.tool, tc.args))
		})
	}
	t.Run("/debug", func(t *testing.T) {
		t.Parallel()
		mgr, reg := startHeldExit(t)
		if st := mgr.Status(); st.Active {
			t.Fatalf("Status() = %+v, want the exit", st)
		}
		// The session stays until a tool has read how it ended.
		wantExitReport(t, reg, execute(t, reg, "debug_continue", `{}`))
	})
}

// On Linux a debugged program may open no port, and neither may the debuggers of Python and
// JavaScript. What they print about it looks like a fault of the machine.
func TestAProgramWithoutNetworkIsExplained(t *testing.T) {
	t.Parallel()
	for printed, explained := range map[string]bool{
		"listen tcp 127.0.0.1:8099: bind: permission denied\n":                           true,
		"    server.bind((host, port))\nPermissionError: [Errno 13] Permission denied\n": true,
		"Starting inspector on 127.0.0.1:0 failed: permission denied\n":                  true,
		"open out.txt: permission denied\n":                                              false,
	} {
		for _, sandboxed := range []bool{true, false} {
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
				if cmd != "configurationDone" {
					peer.defaultHandle(cmd)
					return
				}
				peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
				peer.event("output", map[string]any{"category": "stderr", "output": printed})
				peer.event("exited", map[string]any{"exitCode": 1})
			}
			reg := env.newRegistry(t, env.managerWith(t, func(opts *dap.ManagerOptions) { opts.SandboxStatus.Available = sandboxed }))
			out := execute(t, reg, "debug_start", `{"program":"."}`)
			if got := strings.Contains(out.Content, "have no network"); got != (explained && sandboxed) {
				t.Errorf("sandboxed %v, %q: explained %v\n%s", sandboxed, printed, got, out.Content)
			}
		}
	}
}
