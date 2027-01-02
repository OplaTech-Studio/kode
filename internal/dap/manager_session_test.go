package dap_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// pausedTarget starts a session in which the target stops at main.go:4. The
// handler answers the adapter's requests; after the start a test may steer it
// through a flag its handler reads.
func pausedTarget(t *testing.T, mode agent.Mode, handler func(cmd string, args json.RawMessage, peer *fakeDAPPeer)) (*dap.Manager, *dapEnv) {
	t.Helper()
	env := newDAPEnv(t, mode, true)
	env.handler = handler
	mgr := env.newManager(t, "")
	ctx := context.Background()
	if out, err := mgr.Break(ctx, dap.BreakRequest{File: "main.go", Line: 4}); err != nil || out.IsError {
		t.Fatalf("debug_break = (%+v, %v)", out, err)
	}
	if out, err := mgr.Start(ctx, dap.StartRequest{Program: "."}); err != nil || out.IsError {
		t.Fatalf("debug_start = (%+v, %v)", out, err)
	}
	return mgr, env
}

// emptyOut says out carries nothing, as a result that is only an error does.
func emptyOut(out tools.CallOutput) bool {
	return out.Content == "" && out.Summary == "" && !out.IsError && !out.UserRejected
}

// defaultStoppingHandler behaves like the plain fake adapter, except that it
// stops with the given body and replies to the stack with the given frames.
func defaultStoppingHandler(stop map[string]any, frames []map[string]any, total int) func(string, json.RawMessage, *fakeDAPPeer) {
	return func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "configurationDone":
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			peer.event("stopped", stop)
		case "stackTrace":
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"stackFrames": frames, "totalFrames": total})
		default:
			peer.defaultHandle(cmd)
		}
	}
}

// stopThenFrames answers a stackTrace request with frames and says whether it
// was the request it answered.
func stopThenFrames(peer *fakeDAPPeer, cmd string, frames []map[string]any, total int) bool {
	if cmd == "stackTrace" {
		peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"stackFrames": frames, "totalFrames": total})
		return true
	}
	return false
}

// In auto mode a session that runs in the sandbox evaluates pure expressions
// alone; with no sandbox, starting and even reading ask, and the dialog says
// why.
func TestStartAndEvalAskWhenTheSandboxIsUnavailable(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, false)
	mgr := env.newManager(t, "")
	ctx := context.Background()

	env.approver.allowStart = false
	out, err := mgr.Start(ctx, dap.StartRequest{Program: "."})
	if err != nil || !out.IsError || !out.UserRejected {
		t.Fatalf("declined debug_start = (%+v, %v)", out, err)
	}
	if n := len(env.approver.startPrompts); n != 1 {
		t.Fatalf("%d start dialogs, want 1", n)
	}
	if why := env.approver.startPrompts[0].Reason; !strings.Contains(why, "OS sandbox is unavailable on this host") {
		t.Errorf("start dialog reason = %q, want it to say the sandbox is unavailable", why)
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started after the dialog was declined", n)
	}

	env.approver.allowStart = true
	if out, err := mgr.Start(ctx, dap.StartRequest{Program: "."}); err != nil || out.IsError {
		t.Fatalf("approved debug_start = (%+v, %v)", out, err)
	}
	env.approver.allowEval = false
	evalOut, err := mgr.Eval(ctx, dap.EvalRequest{Expr: "x + 1"})
	if err != nil || !evalOut.IsError || !evalOut.UserRejected {
		t.Fatalf("declined debug_eval = (%+v, %v)", evalOut, err)
	}
	if n := len(env.approver.evalPrompts); n != 1 {
		t.Fatalf("%d eval dialogs, want 1", n)
	}
	if why := env.approver.evalPrompts[0].Reason; !strings.Contains(why, "OS sandbox is unavailable on this host") {
		t.Errorf("eval dialog reason = %q, want it to say the sandbox is unavailable", why)
	}
	if n := env.evalCalls.Load(); n != 0 {
		t.Errorf("%d expressions reached the adapter after the dialog was declined", n)
	}
}

// The expression dialog names the frame the call asked for and the expression,
// the UI is told a dialog is coming, and the adapter evaluates in that frame.
func TestDebugEvalDialogNamesTheFrameInUse(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeDefault, true)
	var mu sync.Mutex
	var notices []string
	env.onApproval = func(_ context.Context, message string) {
		mu.Lock()
		notices = append(notices, message)
		mu.Unlock()
	}
	frames := []map[string]any{
		{"id": 11, "name": "main.compute", "source": map[string]any{"path": "main.go"}, "line": 4},
		{"id": 12, "name": "main.main", "source": map[string]any{"path": "main.go"}, "line": 9},
	}
	var asked []int
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		if stopThenFrames(peer, cmd, frames, len(frames)) {
			return
		}
		if cmd == "evaluate" {
			var p struct {
				FrameID int `json:"frameId"`
			}
			_ = json.Unmarshal(args, &p)
			mu.Lock()
			asked = append(asked, p.FrameID)
			mu.Unlock()
			peer.defaultHandle(cmd)
			return
		}
		peer.defaultHandle(cmd)
	}
	mgr := env.newManager(t, "")
	ctx := context.Background()
	if out, err := mgr.Start(ctx, dap.StartRequest{Program: "."}); err != nil || out.IsError {
		t.Fatalf("debug_start = (%+v, %v)", out, err)
	}

	frame := 1
	out, err := mgr.Eval(ctx, dap.EvalRequest{Expr: "x", Frame: &frame})
	if err != nil || out.IsError || !strings.Contains(out.Content, "frame #1 (main.main at main.go:9)") {
		t.Fatalf("debug_eval in frame 1 = (%+v, %v)", out, err)
	}
	top, err := mgr.Eval(ctx, dap.EvalRequest{Expr: "y"})
	if err != nil || top.IsError || !strings.Contains(top.Content, "frame #0 (main.compute at main.go:4)") {
		t.Fatalf("debug_eval in the top frame = (%+v, %v)", top, err)
	}
	if n := len(env.approver.evalPrompts); n != 2 {
		t.Fatalf("%d eval dialogs, want 2", n)
	}
	first, second := env.approver.evalPrompts[0], env.approver.evalPrompts[1]
	if !first.HasFrame || first.Frame != 1 || first.Expression != "x" {
		t.Errorf("eval dialog = %+v, want it to name frame 1 and the expression x", first)
	}
	if second.HasFrame || second.Frame != 0 || second.Expression != "y" {
		t.Errorf("eval dialog = %+v, want it to name no frame", second)
	}
	mu.Lock()
	gotFrames, gotNotices := slices.Clone(asked), slices.Clone(notices)
	mu.Unlock()
	if !slices.Equal(gotFrames, []int{12, 11}) {
		t.Errorf("the adapter evaluated in frames %v, want 12 then 11", gotFrames)
	}
	for _, want := range []string{"Trust debugger dlv (", "Approve debug_start debug .", "Approve debug_eval: x"} {
		if !slices.ContainsFunc(gotNotices, func(m string) bool { return strings.Contains(m, want) }) {
			t.Errorf("no notice with %q was sent to the UI: %q", want, gotNotices)
		}
	}
}

// A declined evaluation says what the user typed with it, and a dialog that
// cannot be answered stops the call.
func TestADeclinedEvaluationCarriesTheNoteAndABrokenDialogStopsIt(t *testing.T) {
	t.Parallel()

	mgr, env := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		peer.defaultHandle(cmd)
	})
	ctx := context.Background()

	env.approver.allowEval = false
	env.approver.evalFeedback = "not that expression"
	declined, err := mgr.Eval(ctx, dap.EvalRequest{Expr: "mutate()"})
	if err != nil || !declined.IsError || !declined.UserRejected || declined.Feedback != "not that expression" ||
		!strings.Contains(declined.Content, "debug_eval declined by user: not that expression") {
		t.Errorf("declined debug_eval = (%+v, %v)", declined, err)
	}
	if n := env.evalCalls.Load(); n != 0 {
		t.Errorf("%d expressions reached the adapter after the refusal", n)
	}

	env.approver.evalErr = errors.New("terminal went away")
	failed, err := mgr.Eval(ctx, dap.EvalRequest{Expr: "mutate()"})
	if err == nil || !strings.Contains(err.Error(), "terminal went away") {
		t.Errorf("debug_eval with a broken dialog = (%+v, %v), want the dialog's error", failed, err)
	}
	if !emptyOut(failed) {
		t.Errorf("debug_eval with a broken dialog returned %+v", failed)
	}
	if n := env.evalCalls.Load(); n != 0 {
		t.Errorf("%d expressions reached the adapter after the dialog broke off", n)
	}
}

// A trust dialog that breaks off stops the start, and nothing is recorded as
// trusted: the next start asks again.
func TestATrustDialogThatBreaksOffRecordsNoTrust(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	env.approver.trustErr = errors.New("terminal went away")
	mgr := env.newManager(t, "")
	out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err == nil || !strings.Contains(err.Error(), "terminal went away") {
		t.Fatalf("debug_start with a broken trust dialog = (%+v, %v), want the dialog's error", out, err)
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started after the trust dialog broke off", n)
	}

	env.approver.trustErr = nil
	env.approver.allowTrust = false
	out, err = mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err != nil || !out.IsError || !out.UserRejected || !strings.Contains(out.Content, "user declined debugger trust") {
		t.Fatalf("debug_start with the trust declined = (%+v, %v)", out, err)
	}
	// Nobody was there: the turn goes on, which a feedback says to the loop.
	env.approver.trustFeedback = "nobody answered"
	out, err = mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err != nil || !out.IsError || out.Feedback != "nobody answered" || strings.Contains(out.Content, "user declined") {
		t.Fatalf("debug_start with nobody there = (%+v, %v)", out, err)
	}
	if n := len(env.approver.trustPrompts); n != 3 {
		t.Errorf("%d trust dialogs, want a second one after the first could not be answered", n)
	}
}

// A start dialog that cannot be answered launches nothing and reports why.
func TestAStartDialogThatBreaksOffStartsNothing(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeDefault, true)
	env.approver.startErr = errors.New("terminal went away")
	mgr := env.newManager(t, "")
	out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err == nil || !strings.Contains(err.Error(), "terminal went away") || !emptyOut(out) {
		t.Fatalf("debug_start with a broken start dialog = (%+v, %v), want the dialog's error", out, err)
	}
	if n := env.spawned.Load(); n != 0 {
		t.Errorf("%d debug adapters were started after the dialog broke off", n)
	}
}

// Reset ends the session and forgets the queued breakpoints, the exceptions
// and the pause the UI shows.
func TestResetStopsTheSessionAndForgetsEverythingQueued(t *testing.T) {
	t.Parallel()

	env := newBreakEnv(t, allCaps)
	ended := make(chan string, 4)
	next := env.handler
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "disconnect" {
			ended <- string(args)
		}
		next(cmd, args, peer)
	}
	var mu sync.Mutex
	var pauses []ui.DebugPauseState
	env.mgr.SetOnPauseChange(func(st ui.DebugPauseState) {
		mu.Lock()
		pauses = append(pauses, st)
		mu.Unlock()
	})

	env.ok(t, "debug_break", `{"action":"exceptions","exceptions":["uncaught"]}`, "exceptions that pause: uncaught")
	env.ok(t, "debug_break", `{"file":"main.go","line":4}`, "queued at main.go:4")
	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	if st := env.mgr.Status(); !st.Active || st.State != "paused" || len(st.Breakpoints) != 1 || !st.Breakpoints[0].Verified {
		t.Fatalf("Status() = %+v, want a paused session with its verified breakpoint", st)
	}

	env.mgr.Reset()

	if st := env.mgr.Status(); st.Active || st.State != "idle" || len(st.Breakpoints) != 0 {
		t.Errorf("Status() after Reset = %+v, want no session and no breakpoint", st)
	}
	env.ok(t, "debug_break", `{"action":"list"}`, "no breakpoints\nexceptions that pause: the adapter's default")
	select {
	case got := <-ended:
		if !strings.Contains(got, `"terminateDebuggee":true`) {
			t.Errorf("disconnect = %s, want the debuggee terminated", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Reset left the debug adapter connected")
	}
	mu.Lock()
	published := slices.Clone(pauses)
	mu.Unlock()
	if len(published) == 0 || published[len(published)-1].Paused {
		t.Errorf("the last pause published is %+v, want the pause cleared", published)
	}
	if !slices.ContainsFunc(published, func(p ui.DebugPauseState) bool { return p.Paused && p.Location == "main.go:4" }) {
		t.Errorf("no pause at main.go:4 was published: %+v", published)
	}
}

// What a stop shows is what the adapter said: its reason and extra word, an
// exception's description, which frames were left out, and a frame that names
// no source file.
func TestAStopIsShownAsTheAdapterDescribedIt(t *testing.T) {
	t.Parallel()

	at := func(id int, name, path, sourceName string, line int) map[string]any {
		fr := map[string]any{"id": id, "name": name}
		source := map[string]any{}
		if path != "" {
			source["path"] = path
		}
		if sourceName != "" {
			source["name"] = sourceName
		}
		if len(source) > 0 {
			fr["source"] = source
		}
		if line > 0 {
			fr["line"] = line
		}
		return fr
	}
	twoFrames := []map[string]any{
		at(10, "main.compute", "main.go", "", 4),
		at(11, "main.main", "main.go", "", 9),
	}
	cases := []struct {
		name    string
		stop    map[string]any
		frames  []map[string]any
		total   int
		want    []string
		summary string
	}{
		{
			name: "a stop with the adapter's extra word",
			stop: map[string]any{"reason": "breakpoint", "threadId": 1, "text": "hit count 3"},
			want: []string{"paused (breakpoint: hit count 3)"},
		},
		{
			name: "an exception with its description",
			stop: map[string]any{"reason": "exception", "threadId": 1, "description": "panic: nil pointer"},
			want: []string{"paused (exception (panic: nil pointer))"},
		},
		{
			name:   "more frames than were shown are counted",
			stop:   map[string]any{"reason": "breakpoint", "threadId": 1},
			frames: twoFrames,
			total:  40,
			want:   []string{"#1 main.main at main.go:9", "... (38 more frames omitted)"},
		},
		{
			name:    "a stop without frames or locals",
			stop:    map[string]any{"reason": "breakpoint", "threadId": 1},
			want:    []string{"locals:\n  (none)\nstack:\n  (no stack frames)"},
			summary: "paused",
		},
		{
			name: "frames that name no source file",
			stop: map[string]any{"reason": "breakpoint", "threadId": 1},
			frames: []map[string]any{
				at(10, "f0", "", "", 4),
				at(11, "f1", "", "", 0),
				at(12, "f2", "main.go", "", 0),
				at(13, "f3", "", "named.go", 7),
			},
			total: 4,
			want: []string{
				"#0 f0 at <unknown>:4",
				"#1 f1 at <unknown>",
				"#2 f2 at main.go",
				"#3 f3 at named.go:7",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.handler = defaultStoppingHandler(tc.stop, tc.frames, tc.total)
			mgr := env.newManager(t, "")
			out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
			if err != nil || out.IsError {
				t.Fatalf("debug_start = (%+v, %v)", out, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.Content, want) {
					t.Errorf("debug_start output lacks %q:\n%s", want, out.Content)
				}
			}
			if tc.summary != "" && out.Summary != tc.summary {
				t.Errorf("summary = %q, want %q", out.Summary, tc.summary)
			}
		})
	}
}

// At a panic of Go the top frames are of its runtime. What is wrong lies in the first frame of
// the project, so the stop, its variables and an expression without a frame are about that one.
func TestAPanicIsShownWhereTheProjectHasIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reason, want, evaluated string
	}{
		{"exception", "on thread 1 at main.go:4 in main.compute\nlocals of frame #2:\n  x (int) = 21\n", "frame #2 (main.compute at main.go:4)"},
		{"step", "on thread 1 at /usr/lib/go/panic.go:800 in runtime.fatalpanic\nlocals:\n", "frame #0 (runtime.fatalpanic"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Parallel()
			env := newDAPEnv(t, agent.ModeAuto, true)
			at := func(id int, name, path string, line int) map[string]any {
				return map[string]any{"id": id, "name": name, "source": map[string]any{"path": path}, "line": line}
			}
			env.handler = defaultStoppingHandler(map[string]any{"reason": tc.reason, "threadId": 1}, []map[string]any{
				at(10, "runtime.fatalpanic", "/usr/lib/go/panic.go", 800),
				at(11, "runtime.gopanic", "/usr/lib/go/panic.go", 700),
				at(12, "main.compute", env.repoDir+"/main.go", 4),
				at(13, "main.main", env.repoDir+"/main.go", 9),
			}, 4)
			mgr := env.newManager(t, "")
			out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
			if err != nil || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("debug_start = (%+v, %v), want %q", out, err, tc.want)
			}
			out, err = mgr.Eval(context.Background(), dap.EvalRequest{Expr: "x"})
			if err != nil || !strings.Contains(out.Content, tc.evaluated) {
				t.Errorf("debug_eval = (%+v, %v), want it in %q", out, err, tc.evaluated)
			}
		})
	}
}

// scopeReply is what an adapter answers about the scopes of a frame.
type scopeReply struct {
	scopes  []map[string]any // nil: the adapter refuses to list scopes
	refused map[int]bool     // the refs whose variables cannot be read
	vars    map[int][]map[string]any
}

// localsHandler answers a stop with one frame and the scopes of scopeReply,
// recording every variables request in reads.
func localsHandler(reply scopeReply, mu *sync.Mutex, reads *[]int) func(string, json.RawMessage, *fakeDAPPeer) {
	return func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		reqSeq := peer.lastReqSeq()
		switch cmd {
		case "configurationDone":
			peer.replyOK(reqSeq, cmd, map[string]any{})
			peer.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
		case "stackTrace":
			peer.replyOK(reqSeq, cmd, map[string]any{
				"stackFrames": []map[string]any{{"id": 100, "name": "main.compute", "source": map[string]any{"path": "main.go"}, "line": 4}},
				"totalFrames": 1,
			})
		case "scopes":
			if reply.scopes == nil {
				peer.replyFail(reqSeq, cmd, "no scopes")
				return
			}
			peer.replyOK(reqSeq, cmd, map[string]any{"scopes": reply.scopes})
		case "variables":
			var p struct {
				Ref int `json:"variablesReference"`
			}
			_ = json.Unmarshal(args, &p)
			mu.Lock()
			*reads = append(*reads, p.Ref)
			mu.Unlock()
			if reply.refused[p.Ref] {
				peer.replyFail(reqSeq, cmd, "cannot read variables")
				return
			}
			peer.replyOK(reqSeq, cmd, map[string]any{"variables": reply.vars[p.Ref]})
		default:
			peer.defaultHandle(cmd)
		}
	}
}

// fiveScopes is an adapter that offers five scopes, each with one variable.
func fiveScopes() scopeReply {
	reply := scopeReply{refused: map[int]bool{}, vars: map[int][]map[string]any{}}
	for ref := 1; ref <= 5; ref++ {
		reply.scopes = append(reply.scopes, map[string]any{
			"name":               fmt.Sprintf("Scope%d", ref),
			"variablesReference": ref,
		})
		reply.vars[ref] = []map[string]any{{"name": fmt.Sprintf("s%d", ref), "type": "int", "value": fmt.Sprint(ref)}}
	}
	return reply
}

// The locals shown are the first three scopes that can be read, and a scope
// whose variables cannot be read is left out.
func TestTheLocalsShownComeFromTheFirstReadableScopes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		reply scopeReply
		want  []string
		not   []string
		reads []int
	}{
		{
			name: "a local without a type",
			reply: scopeReply{
				scopes: []map[string]any{{"name": "Locals", "variablesReference": 5}},
				vars: map[int][]map[string]any{5: {
					{"name": "x", "type": "int", "value": "1"},
					{"name": "y", "value": "hi"},
				}},
			},
			want:  []string{"locals:\n  x (int) = 1\n  y = hi\nstack:"},
			reads: []int{5},
		},
		{
			name: "a scope whose variables cannot be read",
			reply: scopeReply{
				scopes: []map[string]any{
					{"name": "Broken", "variablesReference": 1},
					{"name": "Locals", "variablesReference": 2},
				},
				refused: map[int]bool{1: true},
				vars:    map[int][]map[string]any{2: {{"name": "y", "type": "int", "value": "2"}}},
			},
			want:  []string{"locals:\n  y (int) = 2\nstack:"},
			not:   []string{"Broken"},
			reads: []int{1, 2},
		},
		{
			name:  "no scopes at all",
			want:  []string{"locals:\n  (none)\nstack:"},
			reads: nil,
		},
		{
			name:  "more scopes than are read",
			reply: fiveScopes(),
			want:  []string{"locals:\n  s1 (int) = 1\n  s2 (int) = 2\n  s3 (int) = 3\nstack:"},
			not:   []string{"s4", "s5"},
			reads: []int{1, 2, 3},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var reads []int
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.handler = localsHandler(tc.reply, &mu, &reads)
			mgr := env.newManager(t, "")
			out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
			if err != nil || out.IsError {
				t.Fatalf("debug_start = (%+v, %v)", out, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.Content, want) {
					t.Errorf("debug_start output lacks %q:\n%s", want, out.Content)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(out.Content, not) {
					t.Errorf("debug_start output shows %q:\n%s", not, out.Content)
				}
			}
			mu.Lock()
			got := slices.Clone(reads)
			mu.Unlock()
			if !slices.Equal(got, tc.reads) {
				t.Errorf("the adapter was asked for the variables of scopes %v, want %v", got, tc.reads)
			}
		})
	}
}

// A stop event that names no thread has the first thread of the adapter, or
// the first one there is when the adapter cannot name one.
func TestAStopWithoutAThreadUsesOneTheAdapterNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		threads any // the reply body; nil: the adapter refuses to list threads
		want    int
	}{
		{"the adapter names one", []map[string]any{{"id": 7, "name": "main"}}, 7},
		{"the adapter names none", []map[string]any{}, 1},
		{"the adapter cannot say", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var asked []int
			env := newDAPEnv(t, agent.ModeAuto, true)
			env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
				switch cmd {
				case "configurationDone":
					peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
					peer.event("stopped", map[string]any{"reason": "breakpoint"})
				case "threads":
					if tc.threads == nil {
						peer.replyFail(peer.lastReqSeq(), cmd, "no threads")
						return
					}
					peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"threads": tc.threads})
				case "stackTrace":
					var p struct {
						ThreadID int `json:"threadId"`
					}
					_ = json.Unmarshal(args, &p)
					mu.Lock()
					asked = append(asked, p.ThreadID)
					mu.Unlock()
					peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{
						"stackFrames": []map[string]any{{"id": 100, "name": "main.compute", "source": map[string]any{"path": "main.go"}, "line": 4}},
						"totalFrames": 1,
					})
				default:
					peer.defaultHandle(cmd)
				}
			}
			mgr := env.newManager(t, "")
			out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
			if err != nil || out.IsError {
				t.Fatalf("debug_start = (%+v, %v)", out, err)
			}
			if want := fmt.Sprintf("on thread %d", tc.want); !strings.Contains(out.Content, want) {
				t.Errorf("debug_start output lacks %q:\n%s", want, out.Content)
			}
			mu.Lock()
			got := slices.Clone(asked)
			mu.Unlock()
			if !slices.Equal(got, []int{tc.want}) {
				t.Errorf("the stack was asked for thread %v, want %d", got, tc.want)
			}
			if st := mgr.Status(); st.State != "paused" || st.StopLocation != "main.go:4" {
				t.Errorf("Status() = %+v, want a pause at main.go:4", st)
			}
		})
	}
}

// debug_stack says why the stack it could not read is missing, and is the
// context's error when the call was cancelled.
func TestDebugStackReportsWhyItCannotBeRead(t *testing.T) {
	t.Parallel()

	t.Run("the adapter refuses the stack", func(t *testing.T) {
		t.Parallel()
		var failing atomic.Bool
		mgr, _ := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			if failing.Load() && cmd == "stackTrace" {
				peer.replyFail(peer.lastReqSeq(), cmd, "Unable to produce stack trace")
				return
			}
			peer.defaultHandle(cmd)
		})
		failing.Store(true)
		out, err := mgr.Stack(context.Background())
		if err != nil || !out.IsError || !strings.Contains(out.Content, "debug_stack failed: dap stackTrace: Unable to produce stack trace") {
			t.Fatalf("debug_stack = (%+v, %v)", out, err)
		}
	})

	t.Run("the call is cancelled", func(t *testing.T) {
		t.Parallel()
		var silent atomic.Bool
		mgr, _ := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			if silent.Load() && cmd == "stackTrace" {
				return
			}
			peer.defaultHandle(cmd)
		})
		silent.Store(true)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out, err := mgr.Stack(ctx)
		if !errors.Is(err, context.Canceled) || !emptyOut(out) {
			t.Fatalf("debug_stack with a cancelled context = (%+v, %v), want context.Canceled", out, err)
		}
	})
}

// debug_eval says why it cannot get to the expression when the stack lookup
// fails, and is the context's error when the call was cancelled.
func TestDebugEvalReportsWhyItCannotLookUpTheStack(t *testing.T) {
	t.Parallel()

	t.Run("the adapter refuses the stack", func(t *testing.T) {
		t.Parallel()
		var failing atomic.Bool
		mgr, _ := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			if failing.Load() && cmd == "stackTrace" {
				peer.replyFail(peer.lastReqSeq(), cmd, "Unable to produce stack trace")
				return
			}
			peer.defaultHandle(cmd)
		})
		failing.Store(true)
		out, err := mgr.Eval(context.Background(), dap.EvalRequest{Expr: "x"})
		if err != nil || !out.IsError || !strings.Contains(out.Content, "debug_eval stack lookup failed: dap stackTrace: Unable to produce stack trace") {
			t.Fatalf("debug_eval = (%+v, %v)", out, err)
		}
	})

	t.Run("the call is cancelled", func(t *testing.T) {
		t.Parallel()
		var silent atomic.Bool
		mgr, _ := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			if silent.Load() && cmd == "stackTrace" {
				return
			}
			peer.defaultHandle(cmd)
		})
		silent.Store(true)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out, err := mgr.Eval(ctx, dap.EvalRequest{Expr: "x"})
		if !errors.Is(err, context.Canceled) || !emptyOut(out) {
			t.Fatalf("debug_eval with a cancelled context = (%+v, %v), want context.Canceled", out, err)
		}
	})
}

// debug_eval refuses a frame the stack does not have.
func TestDebugEvalRefusesAFrameTheStackDoesNotHave(t *testing.T) {
	t.Parallel()

	t.Run("the target reports no frames", func(t *testing.T) {
		t.Parallel()
		var empty atomic.Bool
		mgr, _ := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			if empty.Load() && cmd == "stackTrace" {
				peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"stackFrames": []map[string]any{}, "totalFrames": 0})
				return
			}
			peer.defaultHandle(cmd)
		})
		empty.Store(true)
		out, err := mgr.Eval(context.Background(), dap.EvalRequest{Expr: "x"})
		if err != nil || !out.IsError || !strings.Contains(out.Content, "debug_eval: target reported no stack frames") {
			t.Fatalf("debug_eval = (%+v, %v)", out, err)
		}
	})

	t.Run("the frame is below the deepest one", func(t *testing.T) {
		t.Parallel()
		mgr, _ := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
			peer.defaultHandle(cmd)
		})
		frame := 1
		out, err := mgr.Eval(context.Background(), dap.EvalRequest{Expr: "x", Frame: &frame})
		if err != nil || !out.IsError || !strings.Contains(out.Content, "debug_eval: frame 1 out of range (1 frames available)") {
			t.Fatalf("debug_eval in frame 1 = (%+v, %v)", out, err)
		}
	})
}

// A cancelled debug_eval is the context's error, also when the adapter was
// already asked for the expression.
func TestDebugEvalCancelledWhileEvaluating(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var evaluating atomic.Bool
	mgr, _ := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "evaluate" && evaluating.Load() {
			cancel()
			peer.replyFail(peer.lastReqSeq(), cmd, "cannot evaluate")
			return
		}
		peer.defaultHandle(cmd)
	})
	evaluating.Store(true)
	out, err := mgr.Eval(ctx, dap.EvalRequest{Expr: "x"})
	if !errors.Is(err, context.Canceled) || !emptyOut(out) {
		t.Fatalf("debug_eval cancelled while evaluating = (%+v, %v), want context.Canceled", out, err)
	}
}

// A stop whose stack cannot be read still says it paused, with the reason the
// stack is missing and the pause the UI shows.
func TestAStopWhoseStackCannotBeReadStillSaysItPaused(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "configurationDone":
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			peer.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
		case "stackTrace":
			peer.replyFail(peer.lastReqSeq(), cmd, "Unable to produce stack trace")
		default:
			peer.defaultHandle(cmd)
		}
	}
	mgr := env.newManager(t, "")
	out, err := mgr.Start(context.Background(), dap.StartRequest{Program: "."})
	if err != nil || out.IsError {
		t.Fatalf("debug_start = (%+v, %v), want a pause that says the stack is unavailable", out, err)
	}
	if !strings.Contains(out.Content, "launched debug .: paused (breakpoint), stack unavailable:") ||
		!strings.Contains(out.Content, "Unable to produce stack trace") || out.Summary != "paused" {
		t.Fatalf("debug_start = %+v, want the pause with the reason the stack is missing", out)
	}
	if st := mgr.Status(); st.State != "paused" || st.StopReason != "breakpoint" {
		t.Errorf("Status() = %+v, want a paused session at a breakpoint", st)
	}
}

// A debug_start whose stack read is cancelled returns the cancellation.
func TestTheContextEndsWhileTheStackIsRead(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env.handler = func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "configurationDone":
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			peer.event("stopped", map[string]any{"reason": "breakpoint", "threadId": 1})
		case "stackTrace":
			cancel()
			peer.replyFail(peer.lastReqSeq(), cmd, "Unable to produce stack trace")
		default:
			peer.defaultHandle(cmd)
		}
	}
	mgr := env.newManager(t, "")
	out, err := mgr.Start(ctx, dap.StartRequest{Program: "."})
	if !errors.Is(err, context.Canceled) || !emptyOut(out) {
		t.Fatalf("debug_start with the stack read cancelled = (%+v, %v), want context.Canceled", out, err)
	}
}

// A debug_start whose wait for a stop is cancelled returns the cancellation
// instead of waiting out the launch time, and ends the program: the user has
// stopped the call, and nothing on the screen says that something runs on.
func TestTheWaitForAStopIsCancelled(t *testing.T) {
	t.Parallel()

	env := newDAPEnv(t, agent.ModeAuto, true)
	ended := make(chan string, 1)
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "configurationDone":
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			return // the target never stops
		case "disconnect":
			ended <- string(args)
		}
		peer.defaultHandle(cmd)
	}
	mgr := env.newManager(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		out tools.CallOutput
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := mgr.Start(ctx, dap.StartRequest{Program: "."})
		done <- result{out, err}
	}()
	// The session is set up before the wait for a stop begins.
	for deadline := time.Now().Add(30 * time.Second); !mgr.Status().Active; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("debug_start never reached the wait for a stop")
		}
	}
	cancel()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) || !emptyOut(got.out) {
			t.Fatalf("debug_start with its wait cancelled = (%+v, %v), want context.Canceled", got.out, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("debug_start did not return after its context was cancelled")
	}
	if mgr.Status().Active {
		t.Error("the program runs on after the call was stopped")
	}
	if got := <-ended; !strings.Contains(got, `"terminateDebuggee":true`) {
		t.Errorf("disconnect = %s, want the program ended", got)
	}
}

// An expression or a frame that cannot be sent to the adapter is refused
// before the adapter sees anything, also in auto mode.
func TestDebugEvalRefusesAnExpressionOrFrameItCannotUse(t *testing.T) {
	t.Parallel()

	mgr, env := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		peer.defaultHandle(cmd)
	})
	negative, past := -1, 20
	for name, tc := range map[string]struct {
		req  dap.EvalRequest
		want string
	}{
		"no expression": {
			dap.EvalRequest{Expr: "   "},
			"debug_eval: expr is required",
		},
		"a newline in the expression": {
			dap.EvalRequest{Expr: "x\ny"},
			"debug_eval: expr must be a single line without NUL bytes",
		},
		"a NUL in the expression": {
			dap.EvalRequest{Expr: "x\x00y"},
			"debug_eval: expr must be a single line without NUL bytes",
		},
		"an expression over 2 KiB": {
			dap.EvalRequest{Expr: strings.Repeat("a", 2049)},
			"debug_eval: expr exceeds 2048 bytes",
		},
		"a frame before the top": {
			dap.EvalRequest{Expr: "x", Frame: &negative},
			"debug_eval: frame must be between 0 and 19",
		},
		"a frame past the deepest shown": {
			dap.EvalRequest{Expr: "x", Frame: &past},
			"debug_eval: frame must be between 0 and 19",
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := mgr.Eval(context.Background(), tc.req)
			if err != nil || !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("debug_eval(%+v) = (%+v, %v), want a refusal that says %q", tc.req, out, err, tc.want)
			}
		})
	}
	if n := env.evalCalls.Load(); n != 0 {
		t.Errorf("%d expressions reached the adapter, want none", n)
	}
}

// evalFieldsAdapter answers the evaluation with result and the fields of a
// result with variablesReference, as the fake adapter does for everything else.
func evalFieldsAdapter(result map[string]any, fields []map[string]any) func(string, json.RawMessage, *fakeDAPPeer) {
	return func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		if cmd == "evaluate" {
			peer.replyOK(peer.lastReqSeq(), cmd, result)
			return
		}
		if cmd == "variables" {
			var p struct {
				Ref int `json:"variablesReference"`
			}
			_ = json.Unmarshal(args, &p)
			if p.Ref == 9 {
				peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"variables": fields})
				return
			}
		}
		peer.defaultHandle(cmd)
	}
}

// What an evaluation shows is the expression with its type when the adapter
// gives one, and the fields of a result, counted when there are too many.
func TestDebugEvalShowsItsResultAndItsFields(t *testing.T) {
	t.Parallel()

	many := make([]map[string]any, 0, 13)
	for i := range 13 {
		many = append(many, map[string]any{"name": fmt.Sprintf("f%d", i), "value": fmt.Sprint(i)})
	}
	structFields := []map[string]any{
		{"name": "A", "type": "int", "value": "1"},
		{"name": "B", "value": `"hi"`},
	}
	cases := []struct {
		name   string
		result map[string]any
		vars   []map[string]any
		want   []string
	}{
		{
			name:   "a value without a type",
			result: map[string]any{"result": "42"},
			want:   []string{"\nx = 42"},
		},
		{
			name:   "a value with a type",
			result: map[string]any{"result": "42", "type": "int"},
			want:   []string{"\nx (int) = 42"},
		},
		{
			name:   "a struct with its fields",
			result: map[string]any{"result": "main.P{...}", "type": "main.P", "variablesReference": 9},
			vars:   structFields,
			want:   []string{"x (main.P) = main.P{...}", "\n  A (int) = 1", "\n  B = \"hi\""},
		},
		{
			name:   "more fields than are shown are counted",
			result: map[string]any{"result": "big", "variablesReference": 9},
			vars:   many,
			want:   []string{"\n  f0 = 0", "\n  f11 = 11", "\n  ... (1 more fields omitted)"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mgr, _ := pausedTarget(t, agent.ModeAuto, evalFieldsAdapter(tc.result, tc.vars))
			out, err := mgr.Eval(context.Background(), dap.EvalRequest{Expr: "x"})
			if err != nil || out.IsError {
				t.Fatalf("debug_eval = (%+v, %v)", out, err)
			}
			if !strings.Contains(out.Content, "frame #0 (main.compute at main.go:4)") {
				t.Errorf("debug_eval did not name the frame:\n%s", out.Content)
			}
			for _, want := range tc.want {
				if !strings.Contains(out.Content, want) {
					t.Errorf("debug_eval output lacks %q:\n%s", want, out.Content)
				}
			}
		})
	}
}

// An expression that only reads with an operator in front of it runs in auto
// mode without a dialog, as the plain ones do.
func TestPureUnaryExpressionsAreEvaluatedWithoutADialog(t *testing.T) {
	t.Parallel()

	mgr, env := pausedTarget(t, agent.ModeAuto, func(cmd string, _ json.RawMessage, peer *fakeDAPPeer) {
		peer.defaultHandle(cmd)
	})
	env.approver.allowEval = false
	for _, expr := range []string{"-x", "*p", "!ok"} {
		out, err := mgr.Eval(context.Background(), dap.EvalRequest{Expr: expr})
		if err != nil || out.IsError {
			t.Errorf("debug_eval(%q) in auto mode = (%+v, %v), want it evaluated", expr, out, err)
		}
	}
	if n := len(env.approver.evalPrompts); n != 0 {
		t.Errorf("%d dialogs for expressions that only read", n)
	}
	if n := env.evalCalls.Load(); n != 3 {
		t.Errorf("%d expressions reached the adapter, want 3", n)
	}
}
