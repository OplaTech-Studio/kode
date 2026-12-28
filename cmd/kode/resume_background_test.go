package main

import (
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/fleet"
)

// Whoever picks a session that is in the background in /resume gets it, without
// having to type another command.
func TestResumeOpensASessionThatIsInTheBackground(t *testing.T) {
	t.Parallel()
	const question, down = "waits in the background", "\x1b[B"
	for name, tc := range map[string]struct {
		task, keys string
		state      fleet.State
		here       bool
	}{
		"where it runs":           {"say hello", down + "\r", fleet.Completed, false},
		"here":                    {"say hello", "\r", fleet.Completed, true},
		"at once while it works":  {"walk steps=2", "", fleet.Working, false},
		"--resume where it runs":  {"say hello", down + "\r", fleet.Completed, false},
		"--resume while it works": {"walk steps=2", "", fleet.Working, false},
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
			if tc.keys != "" {
				waitForOutput(t, s.out, question)
				s.send(tc.keys)
			}
			if tc.here {
				waitForOutput(t, s.out, "resumed session")
				if !r.row(id).Alive {
					t.Error("this kode does not hold the session")
				}
				s.send("\x04")
			}
			s.ends()
			release()
			want := afterwards{attach: id}
			if tc.here {
				want = afterwards{}
			}
			if s.after != want {
				t.Errorf("afterwards %+v, want %+v", s.after, want)
			}
			if got := strings.Contains(plainOutput(s.out.String()), question); got != (tc.keys != "") {
				t.Errorf("it asked: %v", got)
			}
			r.waitState(id, fleet.Completed) // nothing has cut its turn short
		})
	}
}
