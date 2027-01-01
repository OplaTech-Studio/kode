package main

import "testing"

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
