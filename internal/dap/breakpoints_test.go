package dap_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/dap"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// breakEnv drives debug_break through the registry and records what reaches the
// adapter.
type breakEnv struct {
	*dapEnv
	mgr  *dap.Manager
	reg  *tools.Registry
	caps map[string]any

	mu   sync.Mutex
	sent []string
}

func newBreakEnv(t *testing.T, caps map[string]any) *breakEnv {
	t.Helper()
	env := &breakEnv{dapEnv: newDAPEnv(t, agent.ModeAuto, true), caps: caps}
	env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
		switch cmd {
		case "initialize":
			peer.replyOK(peer.lastReqSeq(), cmd, env.caps)
			return
		case "setBreakpoints", "setExceptionBreakpoints":
			env.mu.Lock()
			env.sent = append(env.sent, cmd+" "+strings.ReplaceAll(string(args), env.ws.WorktreeRoot, ""))
			env.mu.Unlock()
		}
		if cmd == "setExceptionBreakpoints" {
			peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
			return
		}
		peer.defaultHandle(cmd)
	}
	env.mgr = env.newManager(t, "")
	env.reg = env.newRegistry(t, env.mgr)
	return env
}

func (e *breakEnv) call(t *testing.T, tool, args string) tools.CallOutput {
	t.Helper()
	out, err := e.reg.Execute(context.Background(), tool, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *breakEnv) ok(t *testing.T, tool, args, want string) {
	t.Helper()
	if out := e.call(t, tool, args); out.IsError || !strings.Contains(out.Content, want) {
		t.Fatalf("%s %s = %+v, want %q", tool, args, out, want)
	}
}

func (e *breakEnv) refused(t *testing.T, tool, args, want string) {
	t.Helper()
	if out := e.call(t, tool, args); !out.IsError || !strings.Contains(out.Content, want) {
		t.Fatalf("%s %s = %+v, want a refusal with %q", tool, args, out, want)
	}
}

func (e *breakEnv) takeSent() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	sent := e.sent
	e.sent = nil
	return sent
}

var allCaps = map[string]any{
	"supportsLogPoints": true,
	"exceptionBreakpointFilters": []map[string]any{
		{"filter": "raised", "label": "Raised", "default": false},
		{"filter": "uncaught", "label": "Uncaught", "default": true},
	},
}

func TestBreakpointsAreListedAndRemovedBeforeAndDuringASession(t *testing.T) {
	t.Parallel()
	env := newBreakEnv(t, allCaps)
	env.ok(t, "debug_break", `{"action":"list"}`, "no breakpoints")
	env.refused(t, "debug_break", `{"action":"remove"}`, "no such breakpoint")
	for _, args := range []string{
		`{"file":"main.go","line":9}`,
		`{"file":"main.go","line":4,"condition":"x > 1"}`,
		`{"action":"set","file":"main.go","line":5,"log":"y is {y}"}`,
		`{"file":"go.mod","line":1}`,
	} {
		env.ok(t, "debug_break", args, "queued at")
	}
	env.ok(t, "debug_break", `{"action":"list"}`, "go.mod:1\nmain.go:4 if x > 1\nmain.go:5 log \"y is {y}\"\nmain.go:9\nexceptions that pause: the adapter's default")
	env.refused(t, "debug_break", `{"action":"remove","file":"main.go","line":7}`, "no such breakpoint")
	env.refused(t, "debug_break", `{"action":"remove","line":4}`, "line needs file")
	env.ok(t, "debug_break", `{"action":"remove","file":"./main.go","line":9}`, "removed main.go:9")

	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	want := []string{
		`setBreakpoints {"breakpoints":[{"line":1}],"source":{"path":"/go.mod"}}`,
		`setBreakpoints {"breakpoints":[{"line":4,"condition":"x \u003e 1"},{"line":5,"logMessage":"y is {y}"}],"source":{"path":"/main.go"}}`,
		`setExceptionBreakpoints {"filters":["uncaught"]}`,
	}
	if got := env.takeSent(); !slices.Equal(got, want) {
		t.Fatalf("the adapter was sent\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A file that is gone keeps its breakpoints removable, by either name.
	if err := os.Remove(filepath.Join(env.repoDir, "main.go")); err != nil {
		t.Fatal(err)
	}
	env.ok(t, "debug_break", `{"action":"remove","file":"`+filepath.Join(env.ws.WorktreeRoot, "main.go")+`"}`, "removed main.go:4, main.go:5")
	if got := env.takeSent(); !slices.Equal(got, []string{`setBreakpoints {"breakpoints":[],"source":{"path":"/main.go"}}`}) {
		t.Fatalf("after the removal the adapter was sent %q", got)
	}
	env.ok(t, "debug_break", `{"action":"remove"}`, "removed go.mod:1")
	env.ok(t, "debug_break", `{"action":"list"}`, "no breakpoints\nexceptions that pause: the adapter's default\nexception filters of this adapter: raised, uncaught")
	if n := len(env.approver.evalPrompts); n != 0 {
		t.Errorf("%d dialogs for expressions without side effects", n)
	}
}

func TestExceptionsThatPauseAreChosenFromTheAdaptersFilters(t *testing.T) {
	t.Parallel()
	env := newBreakEnv(t, allCaps)
	env.refused(t, "debug_break", `{"action":"exceptions","exceptions":[""]}`, "1 to 64 bytes")
	env.refused(t, "debug_break", `{"action":"exceptions","exceptions":["`+strings.Repeat(`a","`, 16)+`a"]}`, "at most 16")
	env.ok(t, "debug_break", `{"action":"exceptions","exceptions":["made-up"]}`, "made-up")
	env.refused(t, "debug_start", `{"program":"."}`, `no exception filter "made-up"; it has: raised, uncaught`)
	env.ok(t, "debug_break", `{"action":"exceptions","exceptions":["raised"]}`, "applies on debug_start")
	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	env.refused(t, "debug_break", `{"action":"exceptions","exceptions":["raised","nope"]}`, `no exception filter "nope"`)
	env.ok(t, "debug_break", `{"action":"list"}`, "exceptions that pause: raised\n")
	env.ok(t, "debug_break", `{"action":"exceptions"}`, "no exception pauses")
	env.ok(t, "debug_break", `{"action":"list"}`, "exceptions that pause: none")
	want := []string{`setExceptionBreakpoints {"filters":["raised"]}`, `setExceptionBreakpoints {"filters":[]}`}
	if got := env.takeSent(); !slices.Equal(got, want) {
		t.Fatalf("the adapter was sent %q, want %q", got, want)
	}
}

func TestAnAdapterWithoutTheFeatureSaysSo(t *testing.T) {
	t.Parallel()
	env := newBreakEnv(t, map[string]any{})
	env.ok(t, "debug_break", `{"file":"main.go","line":4,"log":"here"}`, "logpoint queued at main.go:4")
	env.refused(t, "debug_start", `{"program":"."}`, "no logpoints; remove the one at main.go:4")
	env.ok(t, "debug_break", `{"action":"remove"}`, "removed main.go:4")
	env.ok(t, "debug_start", `{"program":"."}`, "paused")
	env.refused(t, "debug_break", `{"file":"main.go","line":5,"log":"here"}`, "no logpoints")
	env.refused(t, "debug_break", `{"action":"exceptions","exceptions":["raised"]}`, "it has: none")
	// What was refused is not kept for the next session.
	env.ok(t, "debug_break", `{"action":"list"}`, "no breakpoints\nexceptions that pause: the adapter's default")
	if got := env.takeSent(); slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "setException") }) {
		t.Errorf("an adapter without exception filters was sent %q", got)
	}
}

// A log message is code as much as a condition is: what it evaluates needs the
// same consent.
func TestLogMessagesThatRunCodeAsk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, condition, log string
		asks                 bool
	}{
		{"plain text", "", "reached the loop", false},
		{"a variable", "", "x={x} y={p.y[0]}", false},
		{"a call", "", "x={os.Exit(1)}", true},
		{"a call after a harmless one", "", "{x} {f()}", true},
		{"nested braces", "", "{ {f()} }", true},
		{"an unclosed brace", "", "{f()", true},
		{"doubled braces", "", "{{f()}}", true},
		{"no expression", "", "{}", true},
		{"a call in the condition", "f()", "x", true},
		{"a harmless pair", "x > 1", "{x}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newBreakEnv(t, allCaps)
			env.approver.allowEval = false
			args, err := json.Marshal(map[string]any{"file": "main.go", "line": 4, "condition": tc.condition, "log": tc.log})
			if err != nil {
				t.Fatal(err)
			}
			out := env.call(t, "debug_break", string(args))
			prompts := env.approver.evalPrompts
			if tc.asks != (len(prompts) == 1) || out.IsError != tc.asks {
				t.Fatalf("dialogs: %+v, output: %+v", prompts, out)
			}
			if tc.asks && !strings.Contains(prompts[0].Expression, tc.log) {
				t.Errorf("the dialog hides the log message: %+v", prompts[0])
			}
			if listed := env.call(t, "debug_break", `{"action":"list"}`); tc.asks == strings.Contains(listed.Content, "main.go:4") {
				t.Errorf("breakpoints afterwards: %s", listed.Content)
			}
		})
	}
}

func TestBreakpointRequestsThatMakeNoSense(t *testing.T) {
	t.Parallel()
	env := newBreakEnv(t, allCaps)
	for args, want := range map[string]string{
		`{"file":"main.go"}`:                       "line must be",
		`{"line":3}`:                               "path is required",
		`{"action":"clear"}`:                       "action must be",
		`{"file":"main.go","line":99}`:             "exceeds main.go length",
		`{"file":"../x.go","line":1}`:              "escapes",
		`{"file":".git/config","line":1}`:          "git",
		`{"file":"main.go","line":4,"log":"a\nb"}`: "log must be a single line",
		`{"file":"main.go","line":4,"log":"` + strings.Repeat("a", 513) + `"}`:       "log exceeds",
		`{"file":"main.go","line":4,"condition":"` + strings.Repeat("a", 513) + `"}`: "condition exceeds",
		`{"file":"main.go","line":4,"hits":3}`:                                       "invalid debug_break arguments",
	} {
		env.refused(t, "debug_break", args, want)
	}
	env.ok(t, "debug_break", `{"action":"list"}`, "no breakpoints")
}

// What Go calls a comment is a division and a call in Python, and in
// JavaScript it ends at more characters.
func TestACommentHidesNoCode(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{`n // open('f','w').write('x')`, "n //\u2028 && drop()", `n /* */ + 1`} {
		env := newBreakEnv(t, allCaps)
		env.ok(t, "debug_start", `{"program":"."}`, "paused")
		env.ok(t, "debug_eval", fmt.Sprintf(`{"expr":%s}`, strconv.Quote(expr)), "")
		if n := len(env.approver.evalPrompts); n != 1 {
			t.Errorf("%q: %d dialogs", expr, n)
		}
	}
}

// A breakpoint on an empty line, or on one that has moved since, is at no code: the program runs
// past it, and its end alone says nothing about why it did not stop.
func TestBreakpointsWithoutAPlaceAreNamed(t *testing.T) {
	t.Parallel()
	const note = "breakpoints without a place in this program, which it does not stop at:\n  main.go:3: could not find statement at main.go:3\n"
	for name, exits := range map[string]bool{"the program ends": true, "it stops elsewhere": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newBreakEnv(t, allCaps)
			next := env.handler
			env.handler = func(cmd string, args json.RawMessage, peer *fakeDAPPeer) {
				switch {
				case cmd == "setBreakpoints":
					peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{"breakpoints": []map[string]any{
						{"verified": false, "message": "could not find statement at main.go:3"}, {"id": 2, "verified": true},
					}})
				case cmd == "configurationDone" && exits:
					peer.replyOK(peer.lastReqSeq(), cmd, map[string]any{})
					peer.event("exited", map[string]any{"exitCode": 0})
				default:
					next(cmd, args, peer)
				}
			}
			env.ok(t, "debug_break", `{"file":"main.go","line":3}`, "queued")
			env.ok(t, "debug_break", `{"file":"main.go","line":4}`, "queued")
			env.ok(t, "debug_start", `{"program":"."}`, note)
			if !exits {
				if out := env.call(t, "debug_step", `{"kind":"over"}`); strings.Contains(out.Content, "without a place") {
					t.Errorf("the next step says it again:\n%s", out.Content)
				}
			}
		})
	}
}
