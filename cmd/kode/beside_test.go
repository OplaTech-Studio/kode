package main

import (
	"io"
	"strings"
	"testing"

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
