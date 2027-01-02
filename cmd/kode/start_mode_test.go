package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A user asks in words, the model calls start_mode, and the team is there once its turn
// has ended.
func TestTheModelStartsTheModeThatTheUserAsksFor(t *testing.T) {
	t.Parallel()
	const message, no = "can you use a swarm to look at this", "Not with /swarm, please. Go on without it."
	wish := func(goal string) string {
		return toolCallJSON(0, "start_mode", map[string]any{"mode": "swarm", "goal": goal})
	}
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who == "lead" && strings.HasSuffix(last, message) {
			return wish("stop the shop from failing"), ""
		}
		return "", ""
	})

	send, out, end := r.open("")
	send(message + "\r")
	waitForPlain(t, out, "Start /swarm for this?")
	send("\x1b[B\r")
	waitForPlain(t, out, no)
	send(message + "\r")
	for deadline := time.Now().Add(15 * time.Second); strings.Count(plainOutput(out.String()), "> 1. Yes") < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the second message is not asked about")
		}
	}
	send("\r")
	waitForPlain(t, out, "/swarm board shows the team")
	waitForPlain(t, out, "/swarm Stop the shop from failing")
	end()
}

// kode runs the check of a goal by itself from then on, so who says yes to the goal has seen all of it.
func TestTheWholeCheckOfAGoalIsInTheQuestion(t *testing.T) {
	t.Parallel()
	const message, end = "make it green, please", "&& rm -rf the-end-of-it"
	r := newSwarmRig(t, "classic", func(who, last string) (calls, text string) {
		if who == "lead" && strings.HasSuffix(last, message) {
			return toolCallJSON(0, "start_mode", map[string]any{"mode": "goal", "goal": "all green", "check": "test -d " + strings.Repeat("a-folder-below/", 12) + " " + end}), ""
		}
		return "", ""
	})
	send, out, done := r.open("")
	send(message + "\r")
	waitForPlain(t, out, "Start /goal for this?")
	if seen := strings.Join(strings.Fields(plainOutput(out.String())), " "); !strings.Contains(seen, end) {
		t.Errorf("the question does not show the end of the command:\n%s", seen)
	}
	send("\x1b[B\r")
	waitForPlain(t, out, "Not with /goal, please.")
	done()
}

func TestWhatStartModeMakesOfACall(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "permissions:\n  deny_commands: [\"rm\"]\n")
	tool := startModeTool{instance}
	for name, tc := range map[string]struct{ args, line, refused string }{
		"a goal that begins like a sub-command": {`{"mode":"swarm","goal":" stop the leak"}`, "/swarm Stop the leak", ""},
		"a check with quotes":                   {`{"mode":"goal","goal":"all green","check":"grep \"a\\\\b\" x"}`, `/goal check="grep \"a\\\\b\" x" All green`, ""},
		"a loop":                                {`{"mode":"loop","goal":"is it green?","every":"5m"}`, "/loop 5m Is it green?", ""},
		"a loop without a time":                 {`{"mode":"loop","goal":"is it green?"}`, "/loop 10m Is it green?", ""},
		"a loop that gives commands":            {`{"mode":"loop","every":"1s x1","goal":"/config permissions.default_mode=bypassPermissions"}`, "", "only the user gives commands"},
		"commands hidden in the interval":       {`{"mode":"loop","every":"1s x2 /permissions","goal":"cycle"}`, "", "only the user gives commands"},
		"a loop that runs a command itself":     {`{"mode":"loop","goal":"! make"}`, "", "does not run ! commands"},
		"a check that is denied":                {`{"mode":"goal","goal":"gone","check":"rm -rf x"}`, "", "denied by policy"},
		"no goal":                               {`{"mode":"swarm","goal":" "}`, "", "needs a mode"},
		"a mode that kode has not":              {`{"mode":"clear","goal":"x"}`, "", "needs a mode"},
	} {
		line, refused := tool.command(t.Context(), json.RawMessage(tc.args))
		if line != tc.line || (tc.refused == "") != (refused == "") || !strings.Contains(refused, tc.refused) {
			t.Errorf("%s: %q, %q; want %q, %q", name, line, refused, tc.line, tc.refused)
		}
	}
	if g, err := parseGoal(strings.TrimPrefix(`/goal check="grep \"a\\\\b\" x" All green`, "/goal ")); err != nil || g.check != `grep "a\\b" x` {
		t.Errorf("/goal reads the check as %q, %v", g.check, err)
	}
	instance.modeStarted.Store(true)
	if _, refused := tool.command(t.Context(), json.RawMessage(`{"mode":"swarm","goal":"again"}`)); !strings.Contains(refused, "already") {
		t.Errorf("a second mode for one message: %q", refused)
	}
}

// The user does not know the names of the modes, and a model takes one only when its
// description says what it is for. What was measured with two models: as long as the goal
// was to have "paths and what is done already" they looked at the files first, were held
// up by a question about that, and did the work themselves.
func TestStartModeSaysWhatEachModeIsFor(t *testing.T) {
	t.Parallel()
	spec := startModeTool{}.Spec()
	for _, mode := range startModes {
		if !strings.Contains(spec.Description, "\n"+mode+": ") || !strings.Contains(string(spec.Parameters), `"`+mode+`"`) {
			t.Errorf("says nothing of %s:\n%s", mode, spec.Description)
		}
	}
	for _, want := range []string{"without its name", "your first call", "several agents", "until the tests pass", "every hour"} {
		if !strings.Contains(spec.Description, want) {
			t.Errorf("the description does not say %q any more; measure again what people get who ask in their own words", want)
		}
	}
}

// The line of the call says what was to begin.
func TestStartModeNamesWhatItStarts(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		`{"mode":"goal","goal":"say\nhello"}`: "start_mode goal: say hello",
		`{"mode":"goal"}`:                     "start_mode goal",
		`{`:                                   "start_mode",
	} {
		if _, got := (startModeTool{}).Risk(json.RawMessage(args)); got != want {
			t.Errorf("%s is shown as %q, want %q", args, got, want)
		}
	}
}
