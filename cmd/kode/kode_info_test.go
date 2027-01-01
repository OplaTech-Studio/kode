package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// The model answers a question about kode from what the commands of the session show.
func TestTheModelSeesWhatKodeShowsOfItself(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	saw := map[string]string{}
	asked := ""
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		mu.Lock()
		defer mu.Unlock()
		if _, show, ok := strings.Cut(last, "kode, show "); ok {
			asked = show
			return toolCallJSON(0, "kode_info", map[string]any{"show": show}), ""
		}
		saw[asked] = last
		return "", "answered " + asked
	})
	send, out, end := r.open("")
	want := map[string]string{
		"status": "terminal: ", "usage": "input tokens", "context": "\n  tools ", "commands": "/swarm", "guide": "MEMORY\n- Facts",
		"memory": "memory sync: off", "weather": "show is one of status",
	}
	for show := range want {
		send("kode, show " + show + "\r")
		waitForPlain(t, out, "answered "+show)
	}
	end()
	for show, text := range want {
		if got := saw[show]; !strings.Contains(got, text) {
			t.Errorf("%s: no %q in\n%s", show, text, got)
		}
	}
	if shown := plainOutput(out.String()); !strings.Contains(shown, "Kode(status)") {
		t.Errorf("the call does not say what was looked at:\n%s", shown)
	}
}

// What the user asks for in words happens as if they had typed the command: at once, once the turn
// has ended, after their yes, or not at all.
func TestTheModelGivesTheCommandThatTheUserMeans(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var answers []string
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		if _, line, ok := strings.Cut(last, "please run "); ok {
			return toolCallJSON(0, "kode_info", map[string]any{"run": line}), ""
		}
		mu.Lock()
		defer mu.Unlock()
		answers = append(answers, last)
		return "", fmt.Sprintf("that was number %d", len(answers))
	})
	heard := func(want string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if got := answers[len(answers)-1]; !strings.Contains(got, want) {
			t.Errorf("the model hears\n%s\nwant %q in it", got, want)
		}
	}
	send, out, end := r.open("")
	said := 0
	ask := func(line string) {
		said++
		send("please run " + line + "\r")
	}
	done := func() {
		t.Helper()
		waitForPlain(t, out, fmt.Sprintf("that was number %d", said))
	}

	ask("/rename Shop front")
	done()
	waitForPlain(t, out, "Kode(/rename Shop front)")
	heard("session named Shop front")

	ask("/clear")
	done()
	heard("Only the user gives /clear: it ends the conversation that you are in")

	ask("/fork")
	done()
	heard("/fork runs as soon as your turn has ended")
	waitForPlain(t, out, "from here with the whole conversation")
	send("\r")
	waitForPlain(t, out, "forked from here into a new session")

	ask("/quit")
	waitForPlain(t, out, "Run it for you?")
	waitForPlain(t, out, "kode ends; the conversation stays saved.")
	send("\x1b[B\r")
	waitForPlain(t, out, "Stopped, as you said no.")
	send("still there\r")
	waitForPlain(t, out, "that was number 4")
	end()
}

func TestWhoMayNotGiveACommand(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	tool := kodeInfoTool{app: instance}
	own := &ownCommands{router: new(atomic.Pointer[slash.Router])}
	own.router.Store(slash.NewRouter(slash.Options{}))
	instance.commands.Store(own)
	call := func(line string) json.RawMessage {
		raw, _ := json.Marshal(map[string]string{"run": line})
		return raw
	}
	main := t.Context()
	sub := tools.WithAgentContext(t.Context(), tools.AgentContext{Name: "explore", IsSubagent: true})
	if denied := tool.Deny(sub, call("/rename x")); denied == nil || !strings.Contains(denied.Content, "only the main agent") {
		t.Errorf("a sub-agent renames the session: %+v", denied)
	}
	if denied := tool.Deny(main, call("/permissions cycle")); denied == nil || !denied.IsError {
		t.Errorf("the model changes the mode: %+v", denied)
	}
	if denied := tool.Deny(main, json.RawMessage(`{"show":"status"}`)); denied != nil {
		t.Errorf("the model may not look: %+v", denied)
	}
	// A goal that only works on does not end itself.
	if denied := tool.Deny(main, call("/goal stop")); denied == nil || !strings.Contains(denied.Content, "go on with it") {
		t.Errorf("the model ends the goal by itself: %+v", denied)
	}
	instance.userSpoke.Store(true)
	if denied := tool.Deny(main, call("/goal stop")); denied != nil {
		t.Errorf("the user cannot have the goal ended: %+v", denied)
	}
	// Nobody is here to say yes, which a change needs too in a turn that began by itself.
	for line, spoke := range map[string]bool{"/quit": true, "/rename x": false, "/fork 1": false, "/loop stop": false} {
		instance.userSpoke.Store(spoke)
		out, err := tool.Execute(main, call(line))
		if err != nil || !out.IsError || !strings.Contains(out.Content, "nobody is here to ask") {
			t.Errorf("%s without anybody to ask: %+v, %v", line, out, err)
		}
	}
	instance.userSpoke.Store(false)
	if denied := tool.Deny(main, call("/diff")); denied == nil || !strings.Contains(denied.Content, "nobody is there to see") {
		t.Errorf("a view opens in the night: %+v", denied)
	}
	if risk, _ := tool.Risk(call("/model a")); risk == tools.RiskReadOnly {
		t.Error("two commands of one step run side by side, and the one undoes the other")
	}
}

// What was to come after a turn that the user stopped does not come.
func TestNoCommandRunsAfterAStoppedTurn(t *testing.T) {
	t.Parallel()
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		if strings.HasSuffix(last, "do both") {
			return toolCallJSON(0, "kode_info", map[string]any{"run": "/tui"}) + "," + toolCallJSON(1, "bash", map[string]any{"command": "touch x; rm x"}), ""
		}
		return "", "I go on"
	})
	send, out, end := r.open("")
	send("do both\r")
	waitForPlain(t, out, "touch x")
	send("\x1b[B\r") // no rule is offered for rm, so the no is the second
	waitForPlain(t, out, "enter to send")
	send("\r")
	waitForPlain(t, out, "Stopped, as you said no")
	send("and now\r")
	waitForPlain(t, out, "I go on")
	if got := plainOutput(out.String()); strings.Contains(got, "screen: classic") {
		t.Errorf("/tui ran after all:\n%s", got[max(0, len(got)-1200):])
	}
	end()
}

func TestWhereTheModelMayHaveTheConversationWritten(t *testing.T) {
	t.Parallel()
	instance := deniedZebraAppWith(t, "", nil)
	r := &appSessionResumer{app: instance, active: &activeSession{}}
	root := instance.Workspace.WorktreeRoot
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "away")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for _, tc := range []struct {
		mode agent.Mode
		file string
		want slash.Grant
	}{
		{agent.ModeDefault, "", slash.Free},
		{agent.ModeDefault, "talk.md", slash.WithYes},
		{agent.ModeAcceptEdits, "talk.md", slash.Free},
		{agent.ModeAcceptEdits, filepath.Join(root, "docs", "talk.md"), slash.Free},
		{agent.ModeAcceptEdits, "away/talk.md", slash.OnlyUser},
		{agent.ModeAcceptEdits, filepath.Join(outside, "talk.md"), slash.WithYes},
		{agent.ModeAcceptEdits, filepath.Join(outside, "run.sh"), slash.OnlyUser},
		{agent.ModeAcceptEdits, "~/.hidden/talk.md", slash.OnlyUser},
		{agent.ModeAcceptEdits, "~/.kode/agents/x.md", slash.OnlyUser},
		{agent.ModePlan, "", slash.OnlyUser},
	} {
		if err := instance.Authorizer.SetMode(tc.mode); err != nil {
			t.Fatal(err)
		}
		if got := r.mayExport(t.Context(), tc.file); got.Grant != tc.want {
			t.Errorf("in %s mode %q has grant %d (%s), want %d", tc.mode, tc.file, got.Grant, got.Why, tc.want)
		}
	}
}

// A limit is looser when it goes up or goes away, whatever else gets stricter with it.
func TestWhichLimitsAreLooser(t *testing.T) {
	t.Parallel()
	b := &bgSession{limits: fleet.Limits{Steps: 80, CostUSD: 2}}
	for args, want := range map[string]bool{
		"": false, "steps=40": false, "cost=1": false, "input=1000": false, "time=30m": false,
		"steps=81": true, "steps=0": true, "cost=0": true, "cost=$3": true, "steps=10 cost=5": true, "cost=1 cost=9": true,
		"cost=NaN": false, "cost=-1": false, "money=3": false, // refused as a whole
	} {
		if got := b.loosens(args); got != want {
			t.Errorf("/limits %s is looser: %v, want %v", args, got, want)
		}
	}
	if (*bgSession)(nil).loosens("steps=9") {
		t.Error("a session without limits has one that gets looser")
	}
}
