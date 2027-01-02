package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
)

// leavingSession is an interactive session that ends by moving away.
type leavingSession struct {
	*fleetRig
	in    *io.PipeWriter
	out   *lockedTestBuf
	after afterwards
	done  chan error
}

// trusts records that the user lets sessions work in the repository.
func (r *fleetRig) trusts() {
	r.t.Helper()
	ws, err := config.ResolveWorkspace(r.repo, r.home)
	if err == nil {
		err = config.SaveWorkspaceTrust(ws)
	}
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *fleetRig) open(change ...func(o *cliOptions)) *leavingSession {
	r.t.Helper()
	inR, inW := io.Pipe()
	s := &leavingSession{fleetRig: r, in: inW, out: &lockedTestBuf{}, done: make(chan error, 1)}
	opts := cliOptions{HomeDir: r.home, CWD: r.repo, LaunchSession: r.launch, Terminal: smallTTY{100, 30}, OutputTerminal: true, after: &s.after}
	for _, c := range change {
		c(&opts)
	}
	over := make(chan struct{})
	go func() {
		defer close(over)
		s.done <- runApp(r.t.Context(), opts, inR, s.out, &bytes.Buffer{})
	}()
	r.t.Cleanup(func() { // what it still writes must not meet the end of the directory
		_ = inW.Close()
		select {
		case <-over:
		case <-time.After(30 * time.Second):
			r.t.Error("the session goes on after its test")
		}
	})
	return s
}

func (s *leavingSession) send(text string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, text); err != nil {
		s.t.Fatal(err)
	}
}

func (s *leavingSession) answer(key, want string) {
	s.t.Helper()
	answerQuestion(s.t, s.send, s.out, key, want)
}

// answerQuestion presses key for the dialog that is in view until want is there. On a busy
// machine a key right behind the first frame is one that was typed too early.
func answerQuestion(t *testing.T, send func(string), out *lockedTestBuf, key, want string) {
	t.Helper()
	const early = "came before you could read this"
	for range 3 {
		before := strings.Count(out.String(), early)
		send(key)
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && strings.Count(out.String(), early) == before; time.Sleep(5 * time.Millisecond) {
			if strings.Contains(out.String(), want) {
				return
			}
		}
	}
	waitForOutput(t, out, want)
}

func (s *leavingSession) ends() {
	s.t.Helper()
	select {
	case err := <-s.done:
		if err != nil {
			s.t.Error(err)
		}
	case <-time.After(10 * time.Second):
		s.t.Fatalf("the session is still open:\n%s", s.out.String())
	}
}

func (s *leavingSession) onlyRow() fleet.Session {
	s.t.Helper()
	rows, err := s.s.store.List(s.t.Context())
	if err != nil || len(rows) != 1 {
		s.t.Fatalf("%d background sessions, %v", len(rows), err)
	}
	return rows[0]
}

// goalOf is the goal of the conversation of row as it was saved last.
func (r *fleetRig) goalOf(row fleet.Session) (goal savedGoal) {
	r.t.Helper()
	files, err := filepath.Glob(filepath.Join(r.home, "projects", "*", "goal-"+row.SessionID+".json"))
	if err != nil || len(files) != 1 {
		return goal // it is not saved yet, or it was reached
	}
	raw, err := os.ReadFile(files[0])
	if err == nil {
		_ = json.Unmarshal(raw, &goal)
	}
	return goal
}

const pressLeft = "\x1b[D"

// A turn that is moved goes on from the step it is at: every request is made
// once, and nobody adds a message.
func TestBgMovesARunningTurn(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(s *leavingSession){
		"/bg": func(s *leavingSession) {
			s.send("/bg\r")
			waitForOutput(t, s.out, "queued: /bg")
		},
		"← twice": func(s *leavingSession) {
			s.send(pressLeft)
			waitForOutput(t, s.out, "← again moves this session")
			s.send(pressLeft)
			waitForOutput(t, s.out, "after this step")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			r.trusts()
			s := r.open(func(o *cliOptions) { o.MaxSteps, o.PermissionMode = 30, "acceptEdits" })
			release := r.model.holdAnswers()
			s.send("walk steps=6\r")
			r.waitAsked("walk")
			move(s)
			release()
			s.ends()
			row := s.onlyRow()
			waitForOutput(t, s.out, "kode attach "+row.ID)
			row = r.waitState(row.ID, fleet.Completed)
			var results []int
			for _, ask := range r.model.requests("walk") {
				results = append(results, ask.results)
				if len(ask.users) != 1 {
					t.Errorf("the model got the messages %q", ask.users)
				}
			}
			if !slices.Equal(results, []int{0, 1, 2, 3, 4, 5, 6}) {
				t.Errorf("requests after %v results", results)
			}
			if row.Name != "walk steps=6" || row.CWD != r.repo || row.Mode != "acceptEdits" || row.Limits.Steps != 30 || row.Usage.Steps != 7 {
				t.Errorf("it became %+v", row)
			}
			if want := (afterwards{view: name != "/bg", session: row.ID}); s.after != want {
				t.Errorf("afterwards %+v, want %+v", s.after, want)
			}
		})
	}
}

// A goal goes along with its session, in the middle of a turn or between two: nothing is asked, the
// turn that was cut counts once, and its next turns come in the background.
func TestBgTakesTheGoalAlong(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]string{"in a turn": "walk steps=3", "between two turns": "walk"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			r.trusts()
			s := r.open()
			release := r.model.holdAnswers()
			s.send("/goal x4 " + first + "\r")
			r.waitAsked("walk")
			s.send("/bg\r")
			waitForOutput(t, s.out, "queued: /bg")
			release()
			s.ends()
			row := s.onlyRow()
			var goal savedGoal
			r.wait(row.ID, "the end of the goal", func(fleet.Session) bool {
				goal = r.goalOf(row)
				return goal.How != ""
			})
			if len(goal.Past) != goal.Turns || goal.Turns < 3 || goal.Past[0].Number != 1 {
				t.Errorf("it ended with %+v", goal)
			}
			if got := r.model.requests("once more before it counts"); len(got) == 0 || strings.Contains(s.out.String(), "Stop it and move") {
				t.Errorf("no next turn in the background: %+v", got)
			}
			if seen := r.attach(row.ID).seen; strings.Contains(plainOutput(seen.String()), "its goal was not reached: /goal resume") {
				t.Error("it tells the user to do what goes on by itself")
			}
		})
	}
}

// What the user has sent behind /bg goes along, in its order, and so does what they were typing.
func TestBgTakesAlongWhatWaits(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	s := r.open()
	s.send("work steps=30\r")
	waitForOutput(t, s.out, "Read")
	s.send("/bg\rfirst this\rand then that\rhalf a thou")
	s.ends()
	rows, err := r.s.store.List(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatalf("sessions: %+v, %v", rows, err)
	}
	f := r.follow(r.webOf(), rows[0].ID)
	f.wait("both messages", func(all []fleet.Entry, now sessionStatus) bool {
		said := ""
		for _, e := range all {
			if e.Kind == fleet.EntryMe {
				said += strings.Join(strings.Fields(e.Text), " ") + " " // the turn may read both at once
			}
		}
		return !now.InTurn && said == "work steps=30 first this and then that "
	})
	waitForPlain(t, r.attach(rows[0].ID).seen, "> half a thou") // what was being typed stands in the box there
}

func TestBgTakesTheConversationAlong(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	s := r.open()
	s.send("remember 7\r")
	waitForOutput(t, s.out, "Did: remember 7")
	s.send("/background and now double it\r")
	s.ends()
	row := r.wait(s.onlyRow().ID, "done", func(row fleet.Session) bool { return row.Summary == "Did: and now double it" })
	if got := r.model.requests("double it"); len(got) != 1 || !slices.Equal(got[0].users, []string{"remember 7", "and now double it"}) {
		t.Errorf("the model got %+v", got)
	}

	// From the conversation resumed here it goes back to the same session.
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	s = r.open(func(o *cliOptions) { o.ResumeSession, o.PermissionMode = row.SessionID, "acceptEdits" })
	waitForOutput(t, s.out, "resumed session")
	s.send("/bg and once more\r")
	s.ends()
	now := r.wait(row.ID, "done again", func(row fleet.Session) bool { return row.Summary == "Did: and once more" })
	if s.onlyRow().ID != row.ID || now.Mode != "acceptEdits" {
		t.Errorf("it became session %s in mode %s", s.onlyRow().ID, now.Mode)
	}
}

func TestLeavingAnEmptySessionStartsNone(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	s := r.open()
	waitForOutput(t, s.out, "for shortcuts")
	s.send("/bg\r")
	waitForOutput(t, s.out, "there is nothing to move yet")
	s.send(pressLeft + pressLeft)
	s.ends()
	if !r.s.store.Empty() || s.after != (afterwards{view: true}) {
		t.Errorf("a session was started, or no view opens: %+v", s.after)
	}
}

// What runs in this process is named before it is stopped, and a no goes on
// with the turn that was cut for the move.
func TestBgAsksBeforeItStopsWhatCannotMove(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	s := r.open(func(o *cliOptions) { o.PermissionMode = "plan" }) // where a sub-agent needs no worktree
	s.send("DELEGATE it\r")
	waitForOutput(t, s.out, "Did: DELEGATE it")
	release := r.model.holdAnswers()
	s.send("walk steps=4\r")
	r.waitAsked("walk")
	s.send("/bg\r")
	waitForOutput(t, s.out, "queued: /bg")
	release()
	waitForOutput(t, s.out, "Stop it and move the session?")
	if !strings.Contains(s.out.String(), "task-1 dig deep") {
		t.Error("the sub-agent is not named")
	}
	s.answer("2", "not moved")
	waitForOutput(t, s.out, "Did: walk steps=4")
	if n := len(r.model.requests("walk")); n != 5 || !r.s.store.Empty() {
		t.Errorf("%d requests for the turn, sessions: %v", n, !r.s.store.Empty())
	}
	s.send("\x04")
	waitForOutput(t, s.out, "Stop it and leave?")
	s.answer("1", "Resume this session with")
	s.ends()
}

// A no to the question that ← twice leads to keeps the user in the session.
func TestANoToTrustKeepsTheSessionOpen(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	s := r.open()
	waitForOutput(t, s.out, "\x1b[>1u") // the box takes keys from here on
	s.send(pressLeft)
	waitForOutput(t, s.out, "← again moves this session")
	s.send(pressLeft)
	waitForOutput(t, s.out, "Do you trust the files in this folder?")
	s.answer("2", "needs your trust in this folder")
	s.send("/nosuch\r")
	waitForOutput(t, s.out, "unknown command /nosuch")
	s.send("\x04")
	s.ends()
	if s.after.view || !r.s.store.Empty() {
		t.Errorf("after a no the list opens: %t, sessions: %t", s.after.view, !r.s.store.Empty())
	}
}

// The first session that goes to the background in a folder asks whether the user
// trusts it, whichever way it goes there.
func TestBgAsksForTrustInTheFolder(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	for _, answer := range []string{"2", "1"} {
		want := map[string]string{"2": "needs your trust in this folder", "1": "kode attach"}[answer]
		s := r.open()
		s.send("/bg do it for me\r")
		waitForOutput(t, s.out, "Do you trust the files in this folder?")
		s.answer(answer, want)
		if answer == "2" {
			if !r.s.store.Empty() {
				t.Error("it moved all the same")
			}
			s.send("\x04")
		}
		s.ends()
		if answer == "1" {
			r.waitState(s.onlyRow().ID, fleet.Completed)
		}
	}
}

// Who asks for their phone has one session in mind: what it does without them, what it still asks in its
// mode, and what a no does.
func TestTheQuestionAboutTheFolderIsAboutTheSessionThatGoesOn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	for mode, asks := range map[string]string{
		"default": "As before, it asks before edits and commands.", "acceptEdits": "As before, it asks only before commands.",
		"plan": "As before, it changes no files, asks before commands.", "": "Whether a session asks before edits and commands is for its permission mode to say.",
	} {
		a, err := newApp(cliOptions{CWD: r.repo, HomeDir: r.home, PermissionMode: mode})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.Close() })
		said := ""
		s := &supervisor{goesOn: mode != "", confirm: func(_ context.Context, title, question string, notes ...string) (bool, error) {
			said = strings.Join(append([]string{title}, append(notes, question)...), " ")
			return false, nil
		}}
		if err := s.trust(t.Context(), a); !errors.Is(err, notTrustedError{}) {
			t.Errorf("mode %q: a no gives %v", mode, err)
		}
		wants := []string{"Background sessions in ", "kode works there while you are away.", "Files there can hold instructions, and kode may follow them as if they were yours.", asks}
		if mode != "" {
			wants = []string{"kode goes on in ", " while you are away", wants[2], asks, "No leaves the session in this terminal, as it was."}
		}
		for _, want := range append(wants, "Do you trust the files in this folder?") {
			if !strings.Contains(said, want) {
				t.Errorf("mode %q: the question lacks %q:\n%s", mode, want, said)
			}
		}
	}
	if got := notMoved(notTrustedError{refused: true}, "/remote-control").Error(); !strings.HasSuffix(got, " · /remote-control asks again") {
		t.Errorf("after the no it says %q", got)
	}
}

// Two questions stood in a row, one about the folder and one about auto mode, while the work waited, and
// neither said what a no does. One has both now, and a yes counts for both.
func TestBgInAutoModeAsksOnce(t *testing.T) {
	t.Parallel()
	for answer, want := range map[string]string{"1": "kode attach", "2": "needs your trust in this folder"} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "permissions:\n  default_mode: auto\n")
			ws, err := config.ResolveWorkspace(r.repo, r.home)
			if err != nil {
				t.Fatal(err)
			}
			s := r.open()
			s.send("/bg do it for me\r")
			waitForPlain(t, s.out, "Do you trust the files in this folder, and let the session work in it without asking you?")
			for _, part := range []string{"approves its own edits", "Files there can hold instructions", "No leaves the session in this terminal, as it was; shift+tab picks another mode there."} {
				waitForPlain(t, s.out, part)
			}
			s.answer(answer, want)
			if answer == "2" {
				s.send("\x04")
			}
			s.ends()
			if said := plainOutput(s.out.String()); strings.Contains(said, "Let this session work without asking you?") {
				t.Error("it asks a second time")
			}
			if trusted, err := config.IsWorkspaceTrusted(ws); err != nil || trusted != (answer == "1") || r.s.store.Empty() != (answer == "2") {
				t.Errorf("after %s the folder is trusted: %v, %v; no session: %v", answer, trusted, err, r.s.store.Empty())
			}
		})
	}
}

// A session that had auto mode in the background goes back there without a question, as it would go on in it
// when it is opened from the list. One that had it only in the terminal asks, and says what a no does.
func TestBgAsksAboutAutoModeOnlyOnce(t *testing.T) {
	t.Parallel()
	for before, asks := range map[string]bool{"auto": false, "default": true} {
		t.Run(before, func(t *testing.T) {
			t.Parallel()
			r := newFleetRig(t, "")
			id := r.start("begin", func(d *dispatch) { d.opts.PermissionMode = before })
			row := r.waitState(id, fleet.Completed)
			if _, err := r.s.stop(t.Context(), row); err != nil {
				t.Fatal(err)
			}
			s := r.open(func(o *cliOptions) { o.ResumeSession = row.SessionID })
			waitForOutput(t, s.out, "resumed session")
			if before == "default" {
				s.send(strings.Repeat("\x1b[Z", 2))
			}
			waitForPlain(t, s.out, "auto: edits and runs")
			s.send("/bg and once more\r")
			if asks {
				waitForPlain(t, s.out, "Let this session work without asking you?")
				waitForPlain(t, s.out, "No leaves the session in this terminal")
				s.answer("1", "goes on in the background")
			}
			s.ends()
			now := r.wait(id, "done again", func(row fleet.Session) bool { return row.Summary == "Did: and once more" })
			if said := plainOutput(s.out.String()); now.Mode != "auto" || strings.Contains(said, "Let this session work") != asks {
				t.Errorf("in mode %s, asked: %v", now.Mode, !asks)
			}
		})
	}
}

// A move that fails leaves nothing behind that would happen later, and the
// conversation belongs to this terminal as before.
func TestBgThatFailsLeavesNoMessage(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("begin")
	row := r.waitState(id, fleet.Completed)
	if _, err := r.s.stop(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	s := r.open(func(o *cliOptions) {
		o.ResumeSession = row.SessionID
		o.LaunchSession = func(context.Context, fleet.Session) error { return errors.New("no more processes") }
	})
	waitForOutput(t, s.out, "resumed session")
	s.send("/bg and deploy it\r")
	waitForOutput(t, s.out, "not moved: no more processes")
	if n, err := r.s.store.Waiting(t.Context(), id); n != 0 || err != nil {
		t.Errorf("%d messages wait, %v", n, err)
	}
	if !openElsewhere(r.row(id)) {
		t.Error("another process could take the conversation")
	}
	s.send("\x04")
	s.ends()
}

// Who starts kode where sessions go on in the background hears of them.
func TestANewSessionNamesThoseInTheBackground(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	says := func(want string) {
		t.Helper()
		s := r.open()
		waitForPlain(t, s.out, want)
		s.send("\x04")
		s.ends()
	}
	first := r.start("ASK me")
	r.waitState(first, fleet.NeedsInput)
	says("background session ASK me needs you · kode attach " + first + " opens it")
	r.waitState(r.start("say hello"), fleet.Completed)
	says("2 background sessions here: 1 needs you, 1 done · kode agents lists them")
	r.waitState(r.start("ASK me too"), fleet.NeedsInput)
	says("3 background sessions here: 2 need you, 1 done · kode agents lists them")
}

func TestANewSessionNamesOneThatIsDone(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	id := r.start("say hello")
	r.waitState(id, fleet.Completed)
	s := r.open()
	waitForPlain(t, s.out, "background session say hello is done · kode attach "+id+" opens it")
	s.send("/recap\r") // in the morning, in a new session
	waitForPlain(t, s.out, "nothing has happened here since you wrote last · /recap all tells the whole session background session say hello is done · kode attach "+id+" opens it /resume opens one, and /recap tells of it there")
	s.send("\x04")
	s.ends()
}

func TestWhatIsSaidOfTheSessionsInTheBackground(t *testing.T) {
	t.Parallel()
	of := func(states ...fleet.State) (rows []fleet.Session) {
		for _, state := range states {
			rows = append(rows, fleet.Session{ID: "a1", Name: "bob", State: state})
		}
		return rows
	}
	for want, rows := range map[string][]fleet.Session{
		"": nil,
		"background session bob has stopped · kode attach a1 opens it":              of(fleet.Idle),
		"background session bob is queued · kode attach a1 opens it":                of(fleet.Queued),
		"2 background sessions here: 2 done · kode agents lists them":               of(fleet.Completed, fleet.Completed),
		"3 background sessions here: 1 stopped, 2 done · kode agents lists them":    of(fleet.Completed, fleet.Stopped, fleet.Completed),
		"3 background sessions here: 1 working, 2 stopped · kode agents lists them": of(fleet.Failed, fleet.Working, fleet.Idle),
	} {
		if got := inBackground(rows); got != want {
			t.Errorf("it says %q, want %q", got, want)
		}
	}
}

func TestTheFooterCountsWhoWaits(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.waitState(r.start("ASK me"), fleet.NeedsInput)
	s := r.open()
	waitForOutput(t, s.out, "← 1 needs you")
	r.waitState(r.start("ASK me too"), fleet.NeedsInput)
	waitForOutput(t, s.out, "← 2 need you")
	s.send("\x04")
	s.ends()
}
