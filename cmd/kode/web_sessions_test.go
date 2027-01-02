package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// webOf is what kode web knows of the sessions of the rig.
func (r *fleetRig) webOf() *webSessions {
	r.t.Helper()
	w, err := newWebSessions(r.home, func(line string) { r.t.Log(line) })
	if err != nil {
		r.t.Fatal(err)
	}
	w.launch = r.launch
	r.t.Cleanup(w.Close)
	return w
}

func (r *fleetRig) webRow(w *webSessions, id string) web.Row {
	r.t.Helper()
	rows, err := w.List(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	i := slices.IndexFunc(rows, func(row web.Row) bool { return row.ID == id })
	if i < 0 {
		r.t.Fatalf("no session %s in %+v", id, rows)
	}
	return rows[i]
}

// follow shows a session as a page does.
func (r *fleetRig) follow(w *webSessions, id string) *screen {
	s := &screen{t: r.t, feed: fleet.NewFeed()}
	ctx, end := context.WithCancel(r.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Follow(ctx, id, s.feed)
	}()
	r.t.Cleanup(func() { end(); <-done })
	return s
}

func answered(text string) func([]fleet.Entry, sessionStatus) bool {
	return func(all []fleet.Entry, now sessionStatus) bool {
		return !now.InTurn && len(all) > 0 && all[len(all)-1] == fleet.Entry{Kind: fleet.EntryText, Text: "Did: " + text}
	}
}

// A session begins on the page, goes on there, ends, and goes on again in another process, and
// the page shows it all the time.
func TestTheWebStartsAndFollowsASession(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	if _, err := w.Start(t.Context(), r.repo, web.Message{Text: "begin"}); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("a folder where kode never was: %v", err)
	}
	first := r.start("make it known")
	r.waitState(first, fleet.Completed)
	folders, err := w.Folders(t.Context())
	if err != nil || len(folders) != 1 || folders[0] != (web.Folder{Path: r.repo, Name: "notes"}) {
		t.Fatalf("folders: %+v, %v", folders, err)
	}
	for _, mode := range []string{"bypassPermissions", "everything"} {
		if _, err := w.Start(t.Context(), r.repo, web.Message{Text: "begin", Mode: mode}); !errors.As(err, new(web.RefusedError)) {
			t.Errorf("mode %s: %v", mode, err)
		}
	}
	id, err := w.Start(t.Context(), r.repo, web.Message{Text: "write a poem", Mode: "plan"})
	if err != nil {
		t.Fatal(err)
	}
	s := r.follow(w, id)
	s.wait("answer", answered("write a poem"))
	if row := r.webRow(w, id); row.State != web.RowDone || row.Place != "notes" || row.Mode != "plan" || row.Only != "" || row.When == 0 || row.Now != "Did: write a poem" {
		t.Errorf("the row: %+v", row)
	}
	if now, err := w.Send(t.Context(), id, web.Message{Text: "another one", Mode: "acceptEdits"}); err != nil || now != id {
		t.Fatalf("sent to %q, %v", now, err)
	}
	s.wait("second answer", func(all []fleet.Entry, now sessionStatus) bool {
		return answered("another one")(all, now) && now.Mode == "acceptEdits"
	})
	if err := w.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	s.wait("end", func(all []fleet.Entry, now sessionStatus) bool { return now.State == fleet.Stopped && len(all) == 4 })
	if _, err := w.Send(t.Context(), id, web.Message{Text: "and a third"}); err != nil {
		t.Fatal(err)
	}
	s.wait("third answer", func(all []fleet.Entry, now sessionStatus) bool {
		return answered("and a third")(all, now) && len(all) == 6 && now.Mode == "acceptEdits"
	})
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/Model"}); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("a menu that nobody sees: %v", err)
	}
	if _, err := w.Start(t.Context(), r.repo, web.Message{Text: "/model"}); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("a session that begins with one: %v", err)
	}
	if err := w.Rename(t.Context(), id, "poems"); err != nil || r.webRow(w, id).Title != "poems" {
		t.Errorf("renamed: %v, %+v", err, r.webRow(w, id))
	}
	for what, err := range map[string]error{"stop": w.Stop(t.Context(), "zz"), "end": w.End(t.Context(), "zz")} {
		if !errors.Is(err, fleet.ErrNotFound) {
			t.Errorf("%s a session that is not there: %v", what, err)
		}
	}
	if _, err := w.Send(t.Context(), id, web.Message{Images: [][]byte{[]byte("no picture")}}); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("a picture that is none: %v", err)
	}
}

// A mode holds from the moment in which it is chosen, also while the session works or asks.
func TestTheWebChangesTheModeAtOnce(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("WRITE a file")
	s := r.follow(w, id)
	s.asked("out.txt")
	for _, mode := range []string{"bypassPermissions", "everything"} {
		if err := w.SetMode(t.Context(), id, mode); !strings.Contains(fmt.Sprint(err), "cannot be chosen here") {
			t.Errorf("%s: %v", mode, err)
		}
	}
	if err := w.SetMode(t.Context(), id, "plan"); err != nil {
		t.Fatal(err)
	}
	s.wait("the mode", func(_ []fleet.Entry, now sessionStatus) bool { return now.Mode == "plan" })
	if row := r.webRow(w, id); row.Mode != "plan" || row.State != web.RowAsks {
		t.Errorf("the row: %+v", row)
	}
	if err := w.SetMode(t.Context(), "zzzzzz", "plan"); !errors.Is(err, fleet.ErrNotFound) {
		t.Errorf("a session that is not there: %v", err)
	}
}

// A conversation of a terminal is there to read while it is open, and goes on here once it is not.
func TestTheWebShowsAConversationOfATerminal(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	term := r.open()
	term.send("remember 7\r")
	waitForOutput(t, term.out, "Did: remember 7")
	w := r.webOf()
	var row web.Row
	for deadline := time.Now().Add(20 * time.Second); row.Only == ""; time.Sleep(20 * time.Millisecond) {
		rows, err := w.List(t.Context())
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("the list: %+v, %v", rows, err)
		}
		if len(rows) == 1 {
			row = rows[0]
		}
	}
	if !strings.HasPrefix(row.ID, savedMark) || !strings.Contains(row.Only, "/remote-control") {
		t.Errorf("the row: %+v", row)
	}
	s := r.follow(w, row.ID)
	s.wait("conversation", answered("remember 7"))
	if _, err := w.Send(t.Context(), row.ID, web.Message{Text: "add 1"}); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("a message beside the terminal: %v", err)
	}
	term.send("add 2\r")
	s.wait("what the terminal adds", answered("add 2"))
	term.send("\x04")
	term.ends()
	id, err := w.Send(t.Context(), row.ID, web.Message{Text: "add 3"})
	if err != nil || strings.HasPrefix(id, savedMark) {
		t.Fatalf("after the terminal: %q, %v", id, err)
	}
	r.follow(w, id).wait("the rest", func(all []fleet.Entry, now sessionStatus) bool { return answered("add 3")(all, now) && len(all) == 6 })
	if rows, err := w.List(t.Context()); err != nil || len(rows) != 1 || rows[0].ID != id {
		t.Errorf("the list has it twice: %+v, %v", rows, err)
	}
}

// The list has room for much of what the user wrote. A notification has the short name alone.
func TestANotificationHasTheShortName(t *testing.T) {
	t.Parallel()
	prompt := "Sign in to the router and look at its log, the password is Example-Pass-77"
	w := &webSessions{}
	for name, tc := range map[string]struct {
		row  fleet.Session
		want string
	}{
		"as it began":              {fleet.Session{ID: "a1", Name: nameFromPrompt(prompt), Prompt: prompt}, "Sign in to the router and look"},
		"as the user calls it":     {fleet.Session{ID: "a1", Name: "router", Prompt: prompt}, "router"},
		"of one without any words": {fleet.Session{ID: "a1"}, "a1"},
		"of the second of a name":  {fleet.Session{ID: "a1", Name: "keep the night shift of the harbour quiet · 23:45"}, "keep the night shift of · 23:45"},
	} {
		row := w.row(tc.row)
		page, err := json.Marshal(row)
		if row.Name != tc.want || err != nil || strings.Contains(string(page), `"Name"`) {
			t.Errorf("%s: %q, and the page gets %s, %v", name, row.Name, page, err)
		}
		if name == "as it began" && row.Title != prompt {
			t.Errorf("the list shows %q", row.Title)
		}
	}
}

func TestANotificationSaysWhyASessionWaits(t *testing.T) {
	t.Parallel()
	for summary, want := range map[string]string{
		limitReached(errTimeLimit):                       "It has reached a limit.",
		"goal not reached; /goal resume goes on with it": "It cannot go on without you.",
	} {
		row := fleet.Session{}
		row.State, row.Waiting, row.Summary = fleet.NeedsInput, fleet.WaitLimit, summary
		if got := inGeneral(row, web.RowAsks); got != want {
			t.Errorf("%q is told as %q, want %q", summary, got, want)
		}
	}
	if got := inGeneral(fleet.Session{State: fleet.Idle}, web.RowDone); got != "It has stopped." {
		t.Errorf("a goal that was stopped is told as %q", got)
	}
}

func TestCommandsThatOnlyATerminalShows(t *testing.T) {
	t.Parallel()
	for text, name := range map[string]string{
		"/model": "model", " /rewind 2": "rewind", "/MODEL": "model", "/Model x": "model", "/model\tx": "model", "/model\nx": "model", "\n/model": "model",
		"/compact the poems": "", "/Compact": "", "/goal\nall tests pass": "", "/my-skill": "", "/etc/hosts": "", "say /model": "", "": "",
		"/loop 1s x1 /permissions cycle": "permissions", "/loop 1s /mcp enable x": "mcp", "/LOOP 5m  x2   /Model other": "model", "/loop 1s x1 x2 /model": "", "/loop 5m /compact": "", "/loop 5m is it green": "", "/loop stop": "", "/loop 1s /loop 1s /model": "model",
	} {
		if got, _ := slash.OnlyAtTerminal(text); got != name {
			t.Errorf("%q is the command %q, want %q", text, got, name)
		}
	}
}

// A menu that the terminal has left open does not keep the page from going on.
func TestAMenuGivesWayToAMessage(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("begin")
	r.waitState(id, fleet.Completed)
	a := r.attach(id)
	waitForOutput(t, a.seen, "Did: begin")
	a.typed <- "/model\r"
	waitForPlain(t, a.seen, "Select a model")
	a.goes()
	a.leaves()
	s := r.follow(w, id)
	if _, err := w.Send(t.Context(), id, web.Message{Text: "and go on"}); err != nil {
		t.Fatal(err)
	}
	s.wait("the answer", answered("and go on"))
}

// Who opens the code for the phone leaves it open, and goes on at the phone. What they write there
// is read at once all the same, and until then the page knows that it waits.
func TestTheCodeForThePhoneHoldsUpNoMessage(t *testing.T) {
	t.Parallel()
	r, _ := remoteRig(t)
	w := r.webOf()
	id := r.start("begin")
	r.waitState(id, fleet.Completed)
	a := r.attach(id)
	waitForOutput(t, a.seen, "Did: begin")
	a.typed <- "/rc\r"
	waitForPlain(t, a.seen, "Remote control is on")
	s := r.follow(w, id)
	began := time.Now()
	if _, err := w.Send(t.Context(), id, web.Message{Text: "and go on"}); err != nil {
		t.Fatal(err)
	}
	if row := r.webRow(w, id); !slices.Equal(row.Waiting, []string{"and go on"}) {
		t.Errorf("the list says that %q waits", row.Waiting)
	}
	s.wait("the answer", answered("and go on"))
	if took := time.Since(began); took > ui.ListPatience/2 {
		t.Errorf("the message waited for %s", took)
	}
	if row := r.webRow(w, id); len(row.Waiting) != 0 {
		t.Errorf("after the answer %q waits", row.Waiting)
	}
}

// A session has one name, in its conversation as in the list that the page shows.
func TestANewNameIsInTheListToo(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("https://example.com/a/very/long/address")
	r.waitState(id, fleet.Completed)
	r.send(id, "/rename AI Learning")
	for deadline := time.Now().Add(15 * time.Second); r.webRow(w, id).Name != "AI Learning"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the list calls it %q", r.webRow(w, id).Name)
		}
	}
}

// A folder that no background session has worked in is offered as well. The page asks about it
// what a terminal would, and only a yes to exactly that question counts.
func TestThePageAsksAboutAFolder(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	r.waitState(r.start("make it known"), fleet.Completed)
	trust, err := filepath.Glob(filepath.Join(r.home, "projects", "*", "workspace-trust.yaml"))
	if err != nil || len(trust) != 1 {
		t.Fatal(trust, err)
	}
	if err := os.Remove(trust[0]); err != nil {
		t.Fatal(err)
	}
	if folders, err := w.Folders(t.Context()); err != nil || len(folders) != 1 {
		t.Errorf("folders: %+v, %v", folders, err)
	}
	var asks web.ConfirmError
	for _, agreed := range []string{"", "Background sessions in /"} {
		if _, err := w.Start(t.Context(), r.repo, web.Message{Text: "begin", Agreed: agreed}); !errors.As(err, &asks) || asks.Asks != "Do you trust the files in this folder?" || !strings.Contains(asks.Title, filepath.Base(r.repo)) || len(asks.Notes) != 1 {
			t.Fatalf("with %q: %v, %+v", agreed, err, asks)
		}
	}
	if _, err := os.Stat(trust[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("it is trusted without a yes: %v", err)
	}
	id, err := w.Start(t.Context(), r.repo, web.Message{Text: "begin", Agreed: asks.Title})
	if err != nil {
		t.Fatal(err)
	}
	r.follow(w, id).wait("the answer", answered("begin"))
	if _, err := w.Start(t.Context(), r.repo, web.Message{Text: "again"}); err != nil {
		t.Errorf("once more: %v", err)
	}
}

// What the user can mend is said on the page, and not only in the log.
func TestThePageSaysWhyNothingBegins(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	r.waitState(r.start("make it known"), fleet.Completed)
	w.launch = func(context.Context, fleet.Session) error { return errors.New("this repository has no commit") }
	_, err := w.Start(t.Context(), r.repo, web.Message{Text: "begin"})
	if refused, ok := errors.AsType[web.RefusedError](err); !ok || !strings.Contains(refused.Why, "has no commit") {
		t.Errorf("without a commit: %v", err)
	}
}

// A session in an ordinary terminal that waits for a yes needs the user like any other, although
// the answer can only be given there.
func TestThePageShowsWhatATerminalAsks(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.trusts()
	term := r.open()
	term.send("remember 7\r")
	waitForOutput(t, term.out, "Did: remember 7")
	w := r.webOf()
	row := func(what string, ok func(web.Row) bool) web.Row {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			rows, err := w.List(t.Context())
			if err == nil && len(rows) == 1 && ok(rows[0]) {
				return rows[0]
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v, %v", what, rows, err)
			}
		}
	}
	rests := row("before it asks", func(r web.Row) bool { return r.Only != "" })
	if rests.State != web.RowDone || rests.Wants != "" {
		t.Errorf("before it asks: %+v", rests)
	}
	term.send("WRITE a file\r")
	asks := row("while it asks", func(r web.Row) bool { return r.State == web.RowAsks })
	if !strings.Contains(asks.Now, "out.txt") || asks.Only != asksInTerminal || asks.Asked == "" || asks.Wants != "It wants to change a file. Answer it on the computer." {
		t.Errorf("while it asks: %+v", asks)
	}
	time.Sleep(dialogQuiet + 200*time.Millisecond)
	term.send("1")
	if after := row("after the answer", func(r web.Row) bool { return r.State != web.RowAsks }); after.Only != openInTerminal || after.Wants != "" {
		t.Errorf("after the answer: %+v", after)
	}
	waitForOutput(t, term.out, "Did: WRITE a file")
	release := r.model.holdAnswers()
	term.send("/goal x2 name every flag\r")
	atGoal := row("a goal at work there", func(r web.Row) bool { return r.State == web.RowWorks && r.Now != "" }) // its turn is at work first
	if atGoal.Now != "goal, turn 1 of 2: name every flag" || atGoal.Only != openInTerminal || atGoal.Wants != "" {
		t.Errorf("a goal at work there: %+v", atGoal)
	}
	s := r.follow(w, atGoal.ID)
	s.wait("the goal on its page", func(_ []fleet.Entry, now sessionStatus) bool {
		return now.Goal != nil && now.Goal.Goal == "name every flag" && now.Goal.Turn == "turn 1 of 2"
	})
	release()
	row("the goal that is over", func(r web.Row) bool { return r.State == web.RowDone })
	s.wait("its end", func(_ []fleet.Entry, now sessionStatus) bool { return now.Goal == nil })
	term.send("\x04")
	term.ends()
}

// addModel adds a model to those of the user, and returns the config and what it says now.
func (r *fleetRig) addModel(name string) (path, now string) {
	r.t.Helper()
	path = filepath.Join(r.home, "config.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatal(err)
	}
	now = strings.Replace(string(raw), "models:\n", "models:\n  choices:\n    - {provider: default, model: "+name+", context_window: 64000}\n", 1)
	if err := os.WriteFile(path, []byte(now), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return path, now
}

// The page shows how far a goal is, also between its turns, and how it ended stands in the
// conversation: for who loads the page anew, without a process, and in the next one.
func TestThePageShowsAGoalAndItsEnd(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w, release := r.webOf(), r.model.holdAnswers()
	id := r.start("/goal x2 name every flag")
	r.waitAsked("name every flag")
	s := r.follow(w, id)
	s.wait("the goal at work", func(_ []fleet.Entry, now sessionStatus) bool {
		return now.Goal != nil && *now.Goal == goalLine{Goal: "name every flag", Turn: "turn 1 of 2", Now: "the model works on it"}
	})
	release()
	const second, end = "goal · turn 2 of 2: the model goes through it once more before it counts", "goal not reached · 2 turns in "
	ended := func(more int) func(all []fleet.Entry, now sessionStatus) bool {
		return func(all []fleet.Entry, now sessionStatus) bool {
			turn := slices.Index(all, fleet.Entry{Kind: fleet.EntryNote, Text: second})
			at := len(all) - 1 - more
			return now.Goal == nil && turn > 0 && all[turn-1].Kind == fleet.EntryText && at > turn &&
				all[at].Kind == fleet.EntryNote && all[at].State == fleet.NoteNo && strings.HasPrefix(all[at].Text, end) && strings.HasSuffix(all[at].Text, " · /goal resume goes on with it")
		}
	}
	s.wait("its second turn and its end", ended(0))
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/goal"}); err != nil {
		t.Fatal(err)
	}
	s.wait("the page of the goal, to be drawn", func(all []fleet.Entry, now sessionStatus) bool {
		last := all[len(all)-1]
		return ended(1)(all, now) && last.What == "/goal" && last.State == fleet.ShownMarkdown && strings.Contains(last.Text, "- **It ended:** not reached")
	})
	if err := w.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.wait(id, "the end of its process", func(row fleet.Session) bool { return !row.Alive })
	r.follow(w, id).wait("the same once its process is gone", ended(1))
	if _, err := w.Send(t.Context(), id, web.Message{Text: "and then"}); err != nil {
		t.Fatal(err)
	}
	s.wait("the next message below it", func(all []fleet.Entry, now sessionStatus) bool {
		return answered("and then")(all, now) && ended(3)(all, now)
	})
}

// A command that sends a message stands in the conversation once, as that message, with what kode
// says to it below.
func TestACommandThatSendsAMessageStandsThereOnce(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	skill := filepath.Join(r.home, "skills", "weekly")
	if err := os.MkdirAll(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: weekly\ndescription: the report of the week\n---\nWrite it.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := r.webOf()
	id := r.start("begin")
	s := r.follow(w, id)
	s.wait("the answer", answered("begin"))
	for line, says := range map[string]string{"/weekly": "skill weekly loaded", "/goal x2 name every flag": "kode goes on until "} {
		before := len(s.all)
		if _, err := w.Send(t.Context(), id, web.Message{Text: line}); err != nil {
			t.Fatal(err)
		}
		s.wait(line, func(all []fleet.Entry, now sessionStatus) bool {
			last := all[max(0, len(all)-1)]
			over := line == "/weekly" && last.Kind != fleet.EntryMe || strings.HasPrefix(last.Text, "goal not reached") // which comes after its last turn
			return !now.InTurn && now.Goal == nil && len(all) > before+2 && over
		})
		command, _, _ := strings.Cut(line, " ")
		for _, e := range s.all[before:] {
			if strings.Contains(e.Text, "ctrl+") || strings.Contains(e.Text, "shift+") {
				t.Errorf("%s tells a phone of a keyboard: %q", line, e.Text)
			}
		}
		if me, note := s.all[before], s.all[before+1]; me.Kind != fleet.EntryMe || !strings.HasPrefix(me.Text, command) || note.Kind != fleet.EntryNote || !strings.HasPrefix(note.Text, says) || s.all[before+2].Kind != fleet.EntryText {
			t.Errorf("%s is shown as %+v", line, s.all[before:])
		}
	}
}

// A row of /recap on the page has a command as it was typed.
func TestTheRecapOnThePage(t *testing.T) {
	t.Parallel()
	got := (&bgSession{}).recapOnPage("done\n  2 files edited, +3 -1: a.go +2 -1 · b.go +1 -0\n\nrefused\n  1. bash: make · no\n     bash: rm bash: · by you")
	if want := "done\n  2 files edited, +3 -1: a.go +2 -1 · b.go +1 -0\n\nrefused\n  1. make · no\n     rm bash: · by you"; got != want {
		t.Errorf("it shows:\n%s\nwant:\n%s", got, want)
	}
}

// What is written for a new session may be a command as well, but for the model it has a field.
func TestThePageKnowsTheCommandsOfANewSession(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	r.waitState(r.start("begin"), fleet.Completed)
	folders, err := w.Folders(t.Context())
	if err != nil || len(folders) == 0 {
		t.Fatalf("the folders: %v, %v", folders, err)
	}
	fresh, err := w.Offers(t.Context(), "", folders[0].Path)
	if err != nil || !slices.ContainsFunc(fresh.Commands, func(c web.Offer) bool { return c.Name == "goal" }) || slices.ContainsFunc(fresh.Commands, func(c web.Offer) bool { return c.Name == "model" }) {
		t.Errorf("a new session offers %+v, %v", fresh.Commands, err)
	}
	if _, err := w.Offers(t.Context(), "", t.TempDir()); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("the commands of any folder: %v", err)
	}
}

// The page gives a session another model for itself alone, at once or for its next start, and
// shows what the commands say that it can use.
func TestThePageChoosesAModelAndUsesCommands(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	path, before := r.addModel("other-model")
	w := r.webOf()
	id := r.start("begin")
	s := r.follow(w, id)
	s.wait("the answer", answered("begin"))
	offers, err := w.Offers(t.Context(), id, "")
	if err != nil || len(offers.Models) != 2 || offers.Models[1].Name != "other-model" {
		t.Fatalf("it offers %+v, %v", offers.Models, err)
	}
	names := map[string]bool{}
	for _, c := range offers.Commands {
		names[c.Name] = true
	}
	if !names["compact"] || !names["cost"] || !names["clear"] || !names["model"] || names["config"] || names["mcp"] || names["remote-control"] {
		t.Errorf("the commands: %v", names)
	}
	if err := w.SetModel(t.Context(), id, "nobody-knows"); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("a model that is none of the user's: %v", err)
	}
	if err := w.SetModel(t.Context(), id, "other-model"); err != nil {
		t.Fatal(err)
	}
	s.wait("the model in the status", func(_ []fleet.Entry, now sessionStatus) bool { return now.Model == "other-model" })
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/cost"}); err != nil {
		t.Fatal(err)
	}
	s.wait("what /cost says", func(all []fleet.Entry, _ sessionStatus) bool {
		last := all[len(all)-1]
		return last.Kind == fleet.EntryShown && last.What == "/cost" && strings.Contains(last.Text, "token") && !strings.Contains(last.Text, "\x1b")
	})
	if _, err := w.Send(t.Context(), id, web.Message{Text: "and then"}); err != nil {
		t.Fatal(err)
	}
	s.wait("the next answer, below it", func(all []fleet.Entry, now sessionStatus) bool {
		return answered("and then")(all, now) && len(all) == 6 && all[3].Kind == fleet.EntryShown
	})
	if last := r.model.requests("and then"); len(last) != 1 || last[0].model != "other-model" {
		t.Errorf("the model was asked %+v", last)
	}
	if err := w.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.wait(id, "the end of its process", func(row fleet.Session) bool { return !row.Alive })
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/clear"}); err != nil {
		t.Fatal(err)
	}
	s.wait("an empty conversation with the same model", func(all []fleet.Entry, now sessionStatus) bool { return len(all) == 0 && now.Model == "other-model" })
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/model " + offers.Models[0].Name}); err != nil {
		t.Fatal(err)
	}
	s.wait("the model that was typed", func(_ []fleet.Entry, now sessionStatus) bool { return now.Model == offers.Models[0].Name })
	if _, err := w.Send(t.Context(), id, web.Message{Text: "/model"}); !errors.As(err, new(web.RefusedError)) {
		t.Errorf("/model alone opens a list that only a terminal shows: %v", err)
	}
	if now, err := os.ReadFile(path); err != nil || string(now) != before {
		t.Errorf("the config has changed: %v", err)
	}
}

// The computer was started again, and nobody is there to open the sessions. kode web, where it
// runs, has those go on that had something left.
func TestKodeWebHasSessionsGoOn(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	a := r.keeper()
	waiting := fleet.Report{State: fleet.Working, Summary: "looks again at 15:04: the build"}
	var ids []string
	for _, last := range []fleet.Report{waiting, {State: fleet.Stopped, Summary: "stopped by you"}, {State: fleet.Completed, Summary: "done"}} {
		id := r.start("begin")
		row := r.waitState(id, fleet.Completed)
		r.gone(id)
		a.keep(keptWake, row.SessionID, savedWake{Why: "the build", Due: time.Now().Add(time.Hour)})
		if err := r.s.store.Publish(t.Context(), id, last); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if row := r.webRow(w, ids[0]); !strings.Contains(row.Now, "it goes on when you open it: looks again at 15:04: the build") {
		t.Errorf("the list says %q", row.Now)
	}
	runs := func() (out []bool) {
		t.Helper()
		for _, id := range ids {
			out = append(out, r.row(id).Alive)
		}
		return out
	}
	now, tries := time.Now(), map[string]startTry{}
	for _, step := range []struct {
		when   string
		now    time.Time
		starts bool
	}{
		{"it was forgotten long ago", now.Add(goOnFor + time.Hour), false},
		{"at once", now, true},
		{"right after that", now.Add(time.Minute), false}, // its process has ended again
		{"later", now.Add(slower(0)), true},
		{"and then later still", now.Add(slower(0) + slower(0)), false},
	} {
		w.startCutOff(t.Context(), step.now, tries)
		if got := runs(); !slices.Equal(got, []bool{step.starts, false, false}) {
			t.Errorf("%s: %v have a process", step.when, got)
		}
		if step.starts {
			r.wait(ids[0], "waiting again", func(row fleet.Session) bool { return row.State == fleet.Working })
			r.gone(ids[0])
		}
	}
	r.follow(w, ids[0]) // who opens it there does not have to wait for that
	r.wait(ids[0], "waiting again", func(row fleet.Session) bool { return row.Alive && row.State == fleet.Working })
}

// serveOlderConn answers one socket frame as a session of an older kode (protocol version 1,
// only look, stop and yield are known).
func serveOlderConn(conn net.Conn, watchCalls *atomic.Int32) {
	defer func() { _ = conn.Close() }()
	var head [5]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		return
	}
	body := make([]byte, binary.BigEndian.Uint32(head[1:]))
	if _, err := io.ReadFull(conn, body); err != nil {
		return
	}
	var hi struct {
		Ask string `json:"ask"`
	}
	if json.Unmarshal(body, &hi) != nil {
		return
	}
	if hi.Ask == "watch" {
		watchCalls.Add(1)
	}
	re := `{"version":1}`
	if hi.Ask != "look" && hi.Ask != "stop" && hi.Ask != "yield" {
		raw, _ := json.Marshal(map[string]any{"version": 1, "error": "unknown request " + hi.Ask})
		re = string(raw)
	}
	frame := make([]byte, 5+len(re))
	frame[0] = 'R'
	binary.BigEndian.PutUint32(frame[1:], uint32(len(re)))
	copy(frame[5:], re)
	_, _ = conn.Write(frame)
}

// olderSessionInRig starts a fake session socket that speaks protocol version 1 of an older kode
// (only look, stop and yield are known) and records it as alive in the registry.
func olderSessionInRig(t *testing.T, r *fleetRig, id string, report fleet.Report) (watchCalls *atomic.Int32, release func()) {
	t.Helper()
	self, err := procgroup.Inspect(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "ko")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := new(net.ListenConfig).Listen(t.Context(), "unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	watchCalls = &atomic.Int32{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			serveOlderConn(conn, watchCalls)
		}
	}()
	launch, _ := json.Marshal(launchSettings{Mode: agent.ModeDefault})
	row := fleet.Session{
		ID: id, SessionID: memory.NewUUIDv7(), Name: "old session", Prompt: "old work",
		Origin: r.repo, CWD: r.repo, State: report.State, Summary: report.Summary,
		Provider: "default", Model: "test-main", Mode: string(agent.ModeDefault), Launch: launch,
	}
	if err := r.s.store.Create(t.Context(), row, nil); err != nil {
		t.Fatal(err)
	}
	release, err = r.s.store.Hold(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if err := r.s.store.Up(t.Context(), id, fleet.Process{PID: os.Getpid(), Birth: self.Started, Socket: ln.Addr().String(), Key: "key"}); err != nil {
		t.Fatal(err)
	}
	if err := r.s.store.Publish(t.Context(), id, report); err != nil {
		t.Fatal(err)
	}
	return watchCalls, release
}

// While a background session still runs in an older kode, mode, model and stop are refused in
// plain words without touching fleet.db or looking like a server fault.
func TestTheWebRefusesModeModelAndStopOnAnOlderSession(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.addModel("other-model")
	w := r.webOf()
	const id = "old123"
	olderSessionInRig(t, r, id, fleet.Report{State: fleet.Working, InTurn: true, Summary: "working"})

	var logged []string
	door := web.NewDoor(t.TempDir())
	code, err := door.NewCode()
	if err != nil {
		t.Fatal(err)
	}
	proof, _, err := door.SignIn(code, "iPhone")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := web.New(web.Options{Door: door, Listen: "127.0.0.1:7717", Machine: "test", Log: func(line string) { logged = append(logged, line) }, Sessions: w})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:7717"+path, strings.NewReader(body))
		req.Header.Set("Origin", "http://127.0.0.1:7717")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Kode-Page", proof.Page)
		req.AddCookie(&http.Cookie{Name: "kode", Value: proof.Cookie})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	for name, tc := range map[string]struct{ path, body string }{
		"mode":  {"/api/mode", fmt.Sprintf(`{"session":%q,"text":"auto"}`, id)},
		"model": {"/api/model", fmt.Sprintf(`{"session":%q,"text":"other-model"}`, id)},
		"stop":  {"/api/stop", fmt.Sprintf(`{"session":%q}`, id)},
		"send":  {"/api/send", fmt.Sprintf(`{"session":%q,"key":"0123456789abcdef","text":"hi","mode":"plan"}`, id)},
	} {
		rec := post(tc.path, tc.body)
		if rec.Code != http.StatusConflict {
			t.Errorf("%s: HTTP %d (%s), want 409", name, rec.Code, rec.Body.String())
		}
		var got struct{ Code, Text string }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v (%s)", name, err, rec.Body.String())
		}
		for _, want := range []string{"older kode", "finish", "kode respawn " + id} {
			if got.Code != "refused" || !strings.Contains(got.Text, want) {
				t.Errorf("%s: got %+v, want %q", name, got, want)
			}
		}
	}
	if len(logged) > 0 {
		t.Errorf("server logged faults: %v", logged)
	}
	row := r.row(id)
	if row.Mode != string(agent.ModeDefault) || row.Unwatched || launchOf(row).Mode != agent.ModeDefault || row.Model != "test-main" {
		t.Errorf("fleet.db changed: mode=%q unwatched=%v launch=%q model=%q", row.Mode, row.Unwatched, launchOf(row).Mode, row.Model)
	}
	if pending, err := r.s.store.Pending(t.Context(), id); err != nil || len(pending) != 0 {
		t.Errorf("inbox got messages after refused send: %v, %v", pending, err)
	}
}

// While a background session of an older kode waits on a question or permission, the page says
// what it asks, that it runs in an older kode, and what to do, without polling Watch every tick.
func TestTheWebShowsWhatAnOlderSessionAsks(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	const id = "old456"
	watchCalls, _ := olderSessionInRig(t, r, id, fleet.Report{
		State: fleet.NeedsInput, Waiting: fleet.WaitQuestion, InTurn: true, Summary: "Retry on 429?",
		Question: &fleet.Question{ID: "q1", Parts: []fleet.QuestionPart{{Text: "Retry on 429?"}}},
	})

	s := r.follow(w, id)
	s.wait("the question", func(_ []fleet.Entry, now sessionStatus) bool { return now.State == fleet.NeedsInput })
	for _, want := range []string{"Retry on 429?", "older kode", "kode attach " + id, "kode respawn " + id} {
		if !strings.Contains(s.status.Only, want) {
			t.Errorf("ask_user status.Only = %q, want %q", s.status.Only, want)
		}
	}
	if s.asks.ID != "" {
		t.Errorf("unexpected interactive asks for older session: %+v", s.asks)
	}

	if err := r.s.store.Publish(t.Context(), id, fleet.Report{
		State: fleet.NeedsInput, Waiting: fleet.WaitPermission, InTurn: true, Summary: asksForPermission + "Create file · out.txt",
	}); err != nil {
		t.Fatal(err)
	}
	s.wait("the permission", func(_ []fleet.Entry, now sessionStatus) bool { return now.Waiting == fleet.WaitPermission })
	for _, want := range []string{"Create out.txt?", "older kode", "kode attach " + id, "kode respawn " + id} {
		if !strings.Contains(s.status.Only, want) {
			t.Errorf("permission status.Only = %q, want %q", s.status.Only, want)
		}
	}

	if err := r.s.store.Publish(t.Context(), id, fleet.Report{State: fleet.Working, InTurn: true, Summary: "editing"}); err != nil {
		t.Fatal(err)
	}
	s.wait("back to working", func(_ []fleet.Entry, now sessionStatus) bool { return now.State == fleet.Working })
	if s.status.Only != "" {
		t.Errorf("working status.Only = %q, want empty", s.status.Only)
	}
	if got := watchCalls.Load(); got != 1 {
		t.Errorf("Watch called %d times for the same older process, want 1", got)
	}

	// Edge cases of olderAsks and sessionAskError: multi-part question without punctuation, empty
	// summary, and a session running in a newer protocol version.
	multi := fleet.Session{ID: id, Question: &fleet.Question{ID: "q2", Parts: []fleet.QuestionPart{{Text: "Pick a port"}, {Text: "Use TLS"}}}}
	if got := olderAsks(multi, fleet.ErrUnknownAsk); !strings.Contains(got, "It asks: Pick a port · Use TLS. This session runs in an older kode") {
		t.Errorf("multi-part olderAsks = %q", got)
	}
	if got := olderAsks(fleet.Session{ID: id}, fleet.ErrUnknownAsk); strings.HasPrefix(got, "It asks:") || !strings.Contains(got, "older kode") {
		t.Errorf("empty olderAsks = %q", got)
	}
	newer := &fleet.OtherVersionError{ID: id, Newer: true}
	if got := olderAsks(fleet.Session{ID: id, Summary: "Retry?"}, newer); !strings.Contains(got, "newer kode") {
		t.Errorf("newer olderAsks = %q", got)
	}
	if err := sessionAskError(id, newer); !errors.As(err, new(web.RefusedError)) || !strings.Contains(err.Error(), "newer kode") {
		t.Errorf("newer sessionAskError = %v", err)
	}
}

// CopyFiles counts the files waiting in a copy, caches across list polls, waits while a turn locks
// the worktree, and updates when changes are applied or the copy is removed.
func TestCopyFilesInListIsCachedAndFollowsWorktreeState(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	w, err := newWebSessions(r.home, func(line string) { t.Log(line) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)

	projectDir := filepath.Join(r.home, "projects", "p1")
	wtDir := filepath.Join(projectDir, "worktrees", "session-c11111")
	gitDir := filepath.Join(projectDir, "gitdir")
	appliedDir := filepath.Join(projectDir, "applied")
	for _, dir := range []string{wtDir, gitDir, appliedDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/worktree-session-c11111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.add(fleet.Session{ID: "a11111", Name: "in-place", Origin: r.home, CWD: r.home, State: fleet.Completed})
	r.add(fleet.Session{ID: "c11111", Name: "in-copy", Origin: r.home, CWD: wtDir, Worktree: wtDir, Branch: "worktree-session-c11111", State: fleet.Completed})

	calls, wantFiles := 0, 2
	w.countCopy = func(_ context.Context, row fleet.Session) (int, string, error) {
		calls++
		if row.ID != "c11111" {
			t.Errorf("unexpected copy count for %s", row.ID)
		}
		return wantFiles, gitDir, nil
	}

	rowOf := func(id string) web.Row {
		t.Helper()
		rows, err := w.List(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(rows, func(r web.Row) bool { return r.ID == id })
		if i < 0 {
			t.Fatalf("missing %s in %+v", id, rows)
		}
		return rows[i]
	}

	inPlace, inCopy := rowOf("a11111"), rowOf("c11111")
	if inPlace.CopyFiles != 0 || inCopy.CopyFiles != 2 || calls != 1 {
		t.Fatalf("first poll: inPlace=%d inCopy=%d calls=%d", inPlace.CopyFiles, inCopy.CopyFiles, calls)
	}
	raw, _ := json.Marshal(inCopy)
	if !strings.Contains(string(raw), `"copyFiles":2`) {
		t.Errorf("json = %s, want copyFiles:2", raw)
	}

	// Second poll with unchanged files hits the cache and spawns nothing.
	if got := rowOf("c11111"); got.CopyFiles != 2 || calls != 1 {
		t.Errorf("cached poll: copyFiles=%d calls=%d", got.CopyFiles, calls)
	}

	// Writing the applied patch invalidates the cache and drops the count to 0.
	wantFiles = 0
	if err := os.WriteFile(filepath.Join(appliedDir, "session-c11111.patch"), []byte("diff --git a/a.go b/a.go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := rowOf("c11111"); got.CopyFiles != 0 || calls != 2 {
		t.Errorf("after apply: copyFiles=%d calls=%d", got.CopyFiles, calls)
	}
	raw, _ = json.Marshal(rowOf("c11111"))
	if strings.Contains(string(raw), `"copyFiles"`) {
		t.Errorf("zero copyFiles should be omitted: %s", raw)
	}

	// While a turn holds the exclusive lock on the worktree, List keeps the last count without
	// freezing the new stamp, so once unlocked it recalculates.
	lock, err := config.LockDir(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles = 3
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("deadbeef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := rowOf("c11111"); got.CopyFiles != 0 || calls != 2 {
		t.Errorf("while locked: copyFiles=%d calls=%d", got.CopyFiles, calls)
	}
	lock.Unlock()
	if got := rowOf("c11111"); got.CopyFiles != 3 || calls != 3 {
		t.Errorf("after unlock: copyFiles=%d calls=%d", got.CopyFiles, calls)
	}

	// Removing the worktree clears CopyFiles without calling countCopy.
	if err := os.RemoveAll(wtDir); err != nil {
		t.Fatal(err)
	}
	if got := rowOf("c11111"); got.CopyFiles != 0 || calls != 3 {
		t.Errorf("after remove: copyFiles=%d calls=%d", got.CopyFiles, calls)
	}
}

func TestDiffAppliedCountsOnlyUnappliedFiles(t *testing.T) {
	t.Parallel()
	patchA := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"
	patchB := "diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1 +1 @@\n-1\n+2\n"
	patchB2 := "diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1 +1 @@\n-1\n+3\n"
	patchC := "diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n@@ -1 +1 @@\n-x\n+y\n"

	same := gitChanges{patch: []byte(patchA + patchB), files: []changedFile{{path: "a.go"}, {path: "b.go"}}}
	if _, fresh := diffApplied([]byte(patchA+patchB), same, nil); len(fresh) != 0 {
		t.Errorf("all applied: fresh=%q", fresh)
	}
	more := gitChanges{patch: []byte(patchA + patchB2 + patchC), files: []changedFile{{path: "a.go"}, {path: "b.go"}, {path: "c.go"}}}
	if _, fresh := diffApplied([]byte(patchA+patchB), more, nil); !slices.Equal(fresh, []string{"b.go", "c.go"}) {
		t.Errorf("changed and added since apply: fresh=%q", fresh)
	}
}

// The web recap reads the same diary story as /recap and requires folder trust.
func TestTheWebReadsARecap(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	if _, err := w.Recap(t.Context(), "zzzzzz", false); !errors.Is(err, fleet.ErrNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
	id := r.start("write a note")
	row := r.waitState(id, fleet.Completed)
	trust, err := filepath.Glob(filepath.Join(r.home, "projects", "*", "workspace-trust.yaml"))
	if err != nil || len(trust) != 1 {
		t.Fatal(trust, err)
	}
	if err := os.Remove(trust[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recap(t.Context(), id, false); !errors.As(err, new(web.RefusedError)) {
		t.Fatalf("untrusted folder: %v", err)
	}
	r.trusts()
	a := r.keeper()
	d := a.newDiary(func() string { return row.SessionID })
	startAt := time.Now().Add(time.Minute)
	d.note(happened{At: startAt.UnixMilli(), Kind: diaryTyped, What: "fix the shop overnight"})
	d.note(happened{At: startAt.Add(time.Second).UnixMilli(), Kind: diaryFile, What: "cart.py", Added: 18, Removed: 4})
	d.note(happened{At: startAt.Add(3 * time.Minute).UnixMilli(), Kind: diaryTurn, Took: 120_000, Cost: 0.25, In: 10_000, Cached: 5_000, Out: 500})

	got, err := w.Recap(t.Context(), id, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Empty || got.Folder != "notes" || !strings.Contains(got.Since, "fix the shop overnight") || !slices.ContainsFunc(got.Done, func(s string) bool { return strings.Contains(s, "cart.py +18 -4") }) || len(got.Figures) == 0 {
		t.Errorf("recap: %+v", got)
	}
}
