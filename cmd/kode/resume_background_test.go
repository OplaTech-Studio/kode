package main

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/fleet"
)

// Whoever picks a session that is in the background in /resume gets it where it runs, without another
// command or a question. Taken into this kode it lost its model and its mode, what kode had said in it,
// and the phone that was in it.
func TestResumeOpensASessionThatIsInTheBackground(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		task  string
		state fleet.State
	}{
		"once it is done":          {"say hello", fleet.Completed},
		"while it works":           {"walk steps=2", fleet.Working},
		"--resume once it is done": {"say hello", fleet.Completed},
		"--resume while it works":  {"walk steps=2", fleet.Working},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			r.trusts()
			release := func() { /* the model answers at once */ }
			if tc.state == fleet.Working {
				release = r.model.holdAnswers()
			}
			id := r.start(tc.task)
			row := r.waitState(id, tc.state)
			var s *leavingSession
			if strings.HasPrefix(name, "--resume") {
				s = r.open(func(o *cliOptions) { o.ResumeSession = row.SessionID })
			} else {
				s = r.open()
				s.send("/resume\r")
				waitForOutput(t, s.out, "Resume a session")
				s.send("\r")
			}
			s.ends()
			release()
			if want := (afterwards{attach: id, list: true}); s.after != want {
				t.Errorf("afterwards %+v, want %+v", s.after, want)
			}
			r.waitState(id, fleet.Completed) // nothing has cut its turn short
		})
	}
}

// Once its process has ended it goes on here, and with what this kode has.
func TestResumeSaysWithWhatASessionGoesOnHere(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	id := r.start("say hello", func(d *dispatch) { d.opts.PermissionMode = string(agent.ModeAcceptEdits) })
	row := r.waitState(id, fleet.Completed)
	if _, err := r.s.end(t.Context(), row, fleet.AskToYield); err != nil {
		t.Fatal(err)
	}
	s := r.open(func(o *cliOptions) { o.ResumeSession = row.SessionID })
	waitForPlain(t, s.out, "in the background this session had accept edits mode; here it goes on with default mode · shift+tab changes that")
	s.send("\x04")
	s.ends()
}

// A session in the background shows nothing but itself, so there /resume says where the other one is.
func TestResumeInABackgroundSessionNamesTheList(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	one, two := r.start("say one"), r.start("say two")
	r.waitState(one, fleet.Completed)
	row := r.waitState(two, fleet.Completed)
	a := r.attach(one)
	waitForPlain(t, a.seen, "Did: say one")
	a.typed <- "/resume " + row.SessionID + "\r"
	waitForPlain(t, a.seen, "runs in the background, too: ← goes to the list, and enter opens it there")
}
