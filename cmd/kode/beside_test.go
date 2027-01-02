package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Until the commands are there, as while a SessionStart hook runs, a line waits like any other.
func TestACommandBeforeTheSessionIsReadyWaits(t *testing.T) {
	t.Parallel()
	r := &repl{app: &app{}}
	if r.answerBeside(t.Context(), "/cost") {
		t.Error("/cost is answered without anything to answer it")
	}
}

// What /config and /limits change beside a turn is read by the turn and by other commands at the
// same time, and what a turn must not see change waits for its end.
func TestSettingsChangeBesideATurn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	s := r.open()
	s.send("work steps=12\r")
	r.waitAsked("work steps=12")
	for line, says := range map[string]string{
		"/config ui.bell=off": "Bell: off", "/config keep_awake=off": "Keep the computer awake: off", "/config prompt_suggestions=off": "suggested messages: off", "/config tools.web=off": "Web tools: off",
		"/loop": "no loop is running", "/loop stop": "no loop is running", "/rename a name": "session named a name", "/export x.md": "wrote 1 messages to x.md",
	} {
		s.send(line + "\r")
		waitForPlain(t, s.out, says)
	}
	for _, line := range []string{"/config sandbox=off", "/config ui.tui=classic"} {
		s.send(line + "\r")
		waitForPlain(t, s.out, "queued: "+line)
	}
	release()
	waitForPlain(t, s.out, "Did: work steps=12")
	waitForPlain(t, s.out, "Sandbox: off")
}

// A plan may be read and decided on while a turn runs. The turn sees nothing of that: the mode, the
// conversation and the next message change once it is over.
func TestAPlanIsDecidedOnBesideATurn(t *testing.T) {
	t.Parallel()
	inst, u := newArtifactRig(t)
	m, err := u.store.Write(artifact.KindPlan, "plan.md", "1. do it\n2. check it\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.store.Comment(m.ID, artifact.Comment{LineStart: 2, LineEnd: 2, Body: "how?"}); err != nil {
		t.Fatal(err)
	}
	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	held := &heldBack{ctx: t.Context(), repl: &repl{renderer: ui.NewRenderer(io.Discard, ui.NewStyles(true))}, ready: make(chan struct{}, 1)}
	inst.held = held.keep
	u.next = &held.repl.pending
	before, router := len(u.session.History()), slash.NewRouter(slash.Options{Artifacts: u.command})
	type said struct {
		res slash.Result
		err error
	}
	done := make(chan said, 1)
	go func() {
		res, err := router.DispatchBeside(t.Context(), "/artifacts plan.md")
		done <- said{res, err}
	}()
	feed.see(t, "Request changes (1 comment)")
	feed.press(t, strings.Repeat("\x1b[B", 4)+"\r")
	if got := <-done; got.err != nil || got.res.Output != "kode gets it when this turn is over" {
		t.Fatalf("it says %q, %v", got.res.Output, got.err)
	}
	if now, err := u.store.Get(m.ID); err != nil || now.Status != artifact.StatusDraft || len(u.session.History()) != before || held.repl.pending != "" {
		t.Errorf("the turn sees %s, %d messages, %q", now.Status, len(u.session.History()), held.repl.pending)
	}
	<-held.Ready()
	line, ok := held.Take()
	if now, err := u.store.Get(m.ID); err != nil || now.Status != artifact.StatusChangesRequested || !ok || !line.pending || !strings.Contains(line.text, "Revise the plan") {
		t.Errorf("then: %s, %+v, %v", now.Status, line, err)
	}
	if line, ok = held.Take(); ok {
		t.Errorf("once more: %+v", line)
	}
}

// The limits of a session change while its turn runs, which goes on with the new ones.
func TestLimitsChangeBesideATurn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("work steps=40")
	r.waitAsked("work steps=40")
	a := r.attach(id)
	waitForPlain(t, a.seen, "esc to stop")
	a.typed <- "/limits steps=5\r"
	waitForPlain(t, a.seen, "limits: 5 steps")
	release()
	waitForPlain(t, a.seen, "reached maximum 5 steps")
}

// besideATurn is what answers at once, with a part of its answer. A view that it opens is left with esc.
var besideATurn = []struct {
	line, says string
	opens      bool
}{
	{"/help", "keys in the views", false}, {"/cost", "session usage", false}, {"/context", "results of tools", false}, {"/doctor", "[info] language server", false},
	{"/cwd", "memory: local only", false}, {"/tasks", "no todos in this session", false}, {"/bashes", "no background processes", false},
	{"/btw how far are you?", "half way through", true}, {"/export x.md", "messages to x.md", false}, {"/copy", "no answer to copy yet", false},
	{"/model", "Select a model", true}, {"/model test-main", "model set to test-main", false}, {"/effort", "no reasoning levels to choose", false},
	{"/permissions", "Add a rule", true}, {"/rename a name", "session named a name", false}, {"/mcp", "no MCP servers yet", false},
	{"/lsp", "language servers: ", false}, {"/lsp restart", "language servers stopped", false}, {"/debug", "debugger: status idle", false}, {"/debug stop", "no active debug session", false},
	{"/memory", "Facts", true}, {"/memory facts", "no facts yet", false}, {"/memory sync", "memory sync: off", false}, {"/memory graph", "No memory facts yet", true},
	{"/agents", "none discovered", false}, {"/agents list", "none discovered", false}, {"/limits", "only for a session in the background", false},
	{"/artifacts", "no artifacts yet", false}, {"/diff session", "changed nothing in this session", false}, {"/swarm", "no team in this session", false}, {"/swarm board", "/swarm <goal> starts one", false},
	{"/teamwork", "no teamwork run", false}, {"/recap", "since you wrote", false}, {"/recap all", "the whole session", false}, {"/goal", "there is no goal", true},
	{"/loop", "no loop is running", false}, {"/loop stop", "no loop is running", false}, {"/nosuch", "unknown command /nosuch", false}, {"/config", "Keep the computer awake", true},
	{"/config permissions.default_mode=plan", "start: plan", false}, {"/config ui.memory_graph=modern", "graph: modern", false}, {"/config ui.bell=off", "Bell: off", false},
	{"/config agent.keep_awake=off", "awake: off", false}, {"/config agents.open_by_default=on", "sessions: on", false}, {"/config prompt_suggestions=off", "messages: off", false},
	{"/config web=computer", "kode web: This computer only", false}, {"/config web.search=off", "search: off", false}, {"/config tools.web=off", "Web tools: off", false},
	{"/config tools.browser=off", "Browser tools: off", false}, {"/config tools.terminal=off", "Terminal tools: off", false}, {"/config tools.debug=off", "Debugger tools: off", false},
	{"/config tools.artifacts=off", "Artifacts: off", false},
}

// answersWith sends line and waits until the session shows says.
func (s *leavingSession) answersWith(line, says string) {
	s.t.Helper()
	from := len(s.out.String())
	s.send(line)
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		shown := plainOutput(s.out.String()[from:])
		if strings.Contains(shown, says) {
			return
		}
		if time.Now().After(end) {
			s.t.Errorf("%q does not show %q: %s", line, says, shown[max(0, len(shown)-900):])
			return
		}
	}
}

// Every command and every setting that answers beside a turn does so while the turn is at work, which the
// race detector watches: what both use needs a lock. A new one has to be in the table.
func TestEveryCommandBesideATurn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	model := r.plays(nil)
	model.play = func(_, last string) (calls, text string) {
		if strings.Contains(last, "how far are you?") {
			return "", "half way through"
		}
		time.Sleep(30 * time.Millisecond) // so that an answer stays in the window until it is read
		return toolCallJSON(0, "read_file", map[string]any{"path": "a.txt", "offset": len(model.requests("lead"))%50 + 1, "limit": 1}), ""
	}
	interrupt := make(chan os.Signal, 1)
	s := r.open(func(o *cliOptions) { o.InterruptCh, o.Interrupt = interrupt, func() { interrupt <- os.Interrupt } })
	s.answersWith("work\r", "Read(a.txt:")
	tested := ""
	for _, c := range besideATurn {
		s.answersWith(c.line+"\r", c.says)
		if c.opens {
			s.answersWith("\x1b", "esc to stop")
		}
		tested += c.line + " "
	}
	if strings.Contains(s.out.String(), "interrupted") {
		t.Error("the turn has ended meanwhile")
	}
	router := slash.NewRouter(slash.Options{})
	for _, c := range router.Commands() {
		if c.Name != "remote-control" && router.NeedNotWait("/"+c.Name, false) && !strings.Contains(tested, "/"+c.Name+" ") { // that one moves the session
			t.Errorf("/%s is not in the table", c.Name)
		}
	}
	a, err := newApp(cliOptions{HomeDir: r.home, CWD: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	for _, row := range (&repl{app: a, tui: &tuiSwitch{}, suggest: &suggester{app: a}}).settings() {
		if row.Key == "tools.desktop" { // not on every system, and set like tools.browser
			continue
		}
		if !row.Waits && !strings.Contains(tested, row.Key+"=") {
			t.Errorf("the setting %s is not in the table", row.Key)
		}
	}
	interrupt <- os.Interrupt
	s.send("\x04")
	s.ends()
}
