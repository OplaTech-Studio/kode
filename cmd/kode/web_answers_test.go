package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

// asked waits until the page shows a question about text.
func (s *screen) asked(text string) ui.PageQuestion {
	s.t.Helper()
	s.wait("a question about "+text, func(_ []fleet.Entry, now sessionStatus) bool {
		raw, _ := json.Marshal(s.asks)
		return s.asks.ID != "" && strings.Contains(string(raw), text) && now.State == fleet.NeedsInput
	})
	return s.asks
}

func (r *fleetRig) written() string {
	raw, err := os.ReadFile(filepath.Join(r.repo, "out.txt"))
	if err != nil {
		return ""
	}
	return string(raw)
}

// A permission is given on the page for exactly what it shows, once.
func TestThePageAnswersAPermission(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("WRITE a file")
	s := r.follow(w, id)
	q := s.asked("out.txt")
	if q.Asks != "Create out.txt?" || q.Body[0].Diff[0].Text != "written" || len(q.Options) != 3 || q.From != "" || r.webRow(w, id).Now != "Create out.txt?" {
		t.Errorf("it asks %+v; the list says %q", q, r.webRow(w, id).Now)
	}
	yes := ui.OutsideAnswer{Digest: q.Digest}
	for name, one := range map[string]struct {
		question string
		answer   ui.OutsideAnswer
	}{
		"to nothing":          {"", yes},
		"to another question": {"zz", yes},
		"to something else":   {q.ID, ui.OutsideAnswer{Digest: strings.Repeat("0", 64)}},
	} {
		if err := w.Answer(t.Context(), id, one.question, one.answer); !errors.Is(err, fleet.ErrAnswered) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if row := r.row(id); row.State != fleet.NeedsInput || r.written() != "" {
		t.Fatalf("after answers that are none it is %s, and the file has %q", row.State, r.written())
	}
	if err := w.Answer(t.Context(), id, q.ID, yes); err != nil {
		t.Fatal(err)
	}
	s.wait("end", answered("WRITE a file"))
	if r.written() != "written\n" || s.asks.ID != "" {
		t.Errorf("the file has %q, and it asks %+v", r.written(), s.asks)
	}
	if said := slices.Index(s.all, fleet.Entry{Kind: fleet.EntryNote, Text: "You said yes to the new file out.txt", State: fleet.NoteYes}); said != 1 || s.all[2].What != "Wrote" {
		t.Errorf("what was said stands at %d in %+v", said, s.all)
	}
	if err := w.Answer(t.Context(), id, q.ID, yes); !errors.Is(err, fleet.ErrAnswered) {
		t.Errorf("once more: %v", err)
	}
	if err := w.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	r.wait(id, "the end of the process", func(row fleet.Session) bool { return !row.Alive }) // it ends after the answer
	r.follow(w, id).wait("what was said, once the process has ended", func(all []fleet.Entry, _ sessionStatus) bool {
		return len(all) == 4 && all[1] == fleet.Entry{Kind: fleet.EntryNote, Text: "You said yes to the new file out.txt", State: fleet.NoteYes}
	})
	if len(r.model.requests("digest")) != 0 {
		t.Error("the answer went to the model as a message")
	}
}

// A question that a message from elsewhere opens after the turn stays until it is answered. That
// message told of itself while the turn ran, and is no more than that one: nothing waits behind the
// question, also where no terminal shows it and a list would stand back at once.
func TestTheQuestionOfAMessageDuringATurnStays(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	before := r.waitState(r.start("an old conversation"), fleet.Completed).SessionID
	release := r.model.holdAnswers()
	id := r.start("the work")
	r.waitAsked("the work")
	s := r.follow(w, id)
	r.send(id, "/resume delete "+before)
	release()
	q := s.asked("an old conversation")
	time.Sleep(unseenPatience + time.Second)
	if err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest, Option: len(q.Options) - 1}); err != nil {
		t.Fatalf("it has gone by itself: %v", err)
	}
	r.send(id, "go on")
	s.wait("answer", answered("go on"))
}

// Of two messages during a turn the first opens a list that nobody can see. It stands back for the
// second, although both have told of themselves only once.
func TestAListStandsBackForTheSecondMessage(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	release := r.model.holdAnswers()
	id := r.start("the work")
	r.waitAsked("the work")
	r.send(id, "/rewind")
	r.send(id, "go on")
	release()
	r.waitAsked("go on")
}

// A session that is busy does not look at its answers. What the page was told is not taken does
// not count once it looks again, and the user may say something else.
func TestAnAnswerThatIsNotTakenNeverCounts(t *testing.T) {
	t.Parallel()
	r := newViewRig(t, "")
	w, err := newWebSessions(r.home, func(line string) { t.Log(line) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	r.add(fleet.Session{ID: "a11111", Name: "bob", State: fleet.NeedsInput, Waiting: fleet.WaitQuestion,
		Question: &fleet.Question{ID: "q1", Parts: []fleet.QuestionPart{{Text: "Create out.txt?"}}}})
	release, err := r.s.store.Hold(t.Context(), "a11111")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	yes, no := ui.OutsideAnswer{Digest: "d"}, ui.OutsideAnswer{Digest: "d", Option: 2}
	soon := time.Now().Add(20 * time.Second)
	looks := func() string {
		m, _, err := r.s.store.Take(t.Context(), "a11111", "q1", 1)
		if time.Now().After(soon) {
			t.Fatal("no answer comes")
		}
		if err != nil {
			t.Fatal(err)
		}
		return m.Text
	}

	w.answerTime = 50 * time.Millisecond
	err = w.Answer(t.Context(), "a11111", "q1", yes)
	if _, refused := errors.AsType[web.RefusedError](err); !refused {
		t.Errorf("the page hears %v", err)
	}
	if got := looks(); got != "" {
		t.Errorf("after the time is over it takes %s", got)
	}

	w.answerTime = time.Minute
	ctx, leave := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { first <- w.Answer(ctx, "a11111", "q1", yes) }()
	for waits := false; !waits && time.Now().Before(soon); time.Sleep(time.Millisecond) {
		_, waits, _ = w.store.Answer(t.Context(), "a11111", "q1")
	}
	err = w.Answer(t.Context(), "a11111", "q1", no)
	if _, refused := errors.AsType[web.RefusedError](err); !refused {
		t.Errorf("another answer while one is on its way: %v", err)
	}
	leave()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("one that was given up: %v", err)
	}
	if got := looks(); got != "" {
		t.Errorf("after it was given up it takes %s", got)
	}

	go func() { first <- w.Answer(t.Context(), "a11111", "q1", no) }()
	got := ""
	for got == "" {
		got = looks()
	}
	if err := <-first; err != nil || !strings.Contains(got, `"option":2`) {
		t.Errorf("the No: %v, and the session takes %s", err, got)
	}
}

// The time is over in the moment in which the session looks. Whatever comes of it, the page is
// told the truth.
func TestAnAnswerInTheLastMoment(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("WRITE a file")
	s := r.follow(w, id)
	q := s.asked("out.txt")
	for tries := 1; tries < 200; tries++ {
		w.answerTime = answerPoll / 8
		err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest})
		if err == nil {
			t.Logf("taken at try %d", tries)
			break
		}
		if _, refused := errors.AsType[web.RefusedError](err); !refused {
			t.Fatalf("try %d: %v", tries, err)
		}
		if r.written() != "" {
			t.Fatalf("try %d was called not taken, and the file is there", tries)
		}
		time.Sleep(answerPoll / 7)
	}
	s.wait("end", answered("WRITE a file"))
	if r.written() != "written\n" {
		t.Errorf("the file has %q", r.written())
	}
}

// Who chooses Auto while kode asks has not said yes to what it asks.
func TestAutoIsNoAnswer(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("WRITE a file")
	s := r.follow(w, id)
	q := s.asked("out.txt")
	if err := w.SetMode(t.Context(), id, "auto"); err != nil {
		t.Fatal(err)
	}
	s.wait("the mode", func(_ []fleet.Entry, now sessionStatus) bool { return now.Mode == "auto" })
	time.Sleep(3 * answerPoll)
	if row := r.row(id); row.State != fleet.NeedsInput || s.asks.ID != q.ID || r.written() != "" {
		t.Errorf("it is %s, asks %q, and the file has %q", row.State, s.asks.ID, r.written())
	}
	if err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest, Option: 2}); err != nil || r.written() != "" {
		t.Errorf("the No: %v, and the file has %q", err, r.written())
	}
}

func TestThePageSaysNoAndWhatToDo(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("WRITE a file")
	s := r.follow(w, id)
	q := s.asked("out.txt")
	if err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest, Option: 2, Note: "use docs/"}); err != nil {
		t.Fatal(err)
	}
	s.wait("the word of the user", func(all []fleet.Entry, now sessionStatus) bool {
		return !now.InTurn && len(all) > 2 && strings.HasPrefix(all[len(all)-1].Text, "Did: ")
	})
	if r.written() != "" || s.all[1].State != fleet.StepDeclined || s.all[1].Text != "use docs/" {
		t.Errorf("the file has %q; the page shows %+v", r.written(), s.all)
	}
}

// The questions of the agent have several parts, and each of them an answer.
func TestThePageAnswersAQuestionOfTheAgent(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("ASK me")
	s := r.follow(w, id)
	q := s.asked("Retry on 429?")
	if len(q.Options) != 0 || len(q.Parts) != 1 || q.Parts[0].Options[0].Label != "Yes, retry" {
		t.Fatalf("it asks %+v", q)
	}
	part := ui.AskAnswer{Header: "Retry", Question: q.Parts[0].Question, Selected: []string{"No"}, Custom: "only at night"}
	if err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest}); !errors.Is(err, fleet.ErrAnswered) {
		t.Errorf("without an answer to a part: %v", err)
	}
	if err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest, Answers: []ui.AskAnswer{part}}); err != nil {
		t.Fatal(err)
	}
	s.wait("what it makes of it", func(all []fleet.Entry, now sessionStatus) bool {
		return !now.InTurn && strings.Contains(all[len(all)-1].Text, "only at night")
	})
}

// The terminal and the page show the same question, and the first answer closes it on both.
func TestTheTerminalAndThePageCloseTheQuestionOfEachOther(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("WRITE a file")
	s := r.follow(w, id)
	q := s.asked("out.txt")
	a := r.attach(id)
	waitForOutput(t, a.seen, "Do you want to create out.txt?")
	time.Sleep(dialogQuiet + 200*time.Millisecond) // a key that comes earlier is not meant for it
	a.typed <- "1"
	s.wait("end", answered("WRITE a file"))
	if err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest, Option: 2}); !errors.Is(err, fleet.ErrAnswered) || s.asks.ID != "" {
		t.Errorf("after the terminal: %v, and it asks %+v", err, s.asks)
	}
	if err := os.Remove(filepath.Join(r.repo, "out.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Send(t.Context(), id, web.Message{Text: "WRITE it again"}); err != nil {
		t.Fatal(err)
	}
	q = s.asked("out.txt")
	if err := w.Answer(t.Context(), id, q.ID, ui.OutsideAnswer{Digest: q.Digest, Option: 1}); err != nil {
		t.Fatal(err)
	}
	s.wait("end", answered("WRITE it again"))
	waitForOutput(t, a.seen, "Did: WRITE it again")
	if r.written() != "written\n" {
		t.Errorf("the file has %q", r.written())
	}
	a.typed <- "is it closed here\r" // an open question would take it for something else
	s.wait("a message from the terminal", answered("is it closed here"))
	if now := r.row(id).Mode; now != "default" && now != "acceptEdits" {
		t.Errorf("mode %q", now)
	}
}

// What a process did not get to use is no message for the next one, unless it is in words.
func TestOnlyWordsAreAnsweredLate(t *testing.T) {
	t.Parallel()
	words, _ := json.Marshal(ui.OutsideAnswer{Digest: "d", Answers: []ui.AskAnswer{{Question: "Which?", Selected: []string{"This"}}}})
	bare, _ := json.Marshal([]ui.AskAnswer{{Question: "Which?", Selected: []string{"This"}}})
	yes, _ := json.Marshal(ui.OutsideAnswer{Digest: "d", Option: 1, Note: "rm it"})
	late, _ := json.Marshal(ui.OutsideAnswer{Digest: "d", Option: 1, Until: time.Now().UnixMilli()})
	soon, _ := json.Marshal(ui.OutsideAnswer{Digest: "d", Option: 1, Until: time.Now().Add(time.Hour).UnixMilli()})
	for text, want := range map[string]string{string(words): "You asked: Which?\nMy answer: This", string(bare): "You asked: Which?\nMy answer: This", string(yes): "", "{": ""} {
		if got := lateAnswer(text); got != want {
			t.Errorf("%s says %q, want %q", text, got, want)
		}
	}
	approval, question := ui.PageQuestion{Digest: "d"}, ui.PageQuestion{Digest: "d", Parts: []ui.AskQuestion{{Question: "Which?"}}}
	for name, tc := range map[string]struct {
		q    ui.PageQuestion
		text []byte
		want bool
	}{
		"yes": {approval, yes, true}, "a yes of which the page was told that it is not taken": {approval, late, false}, "a yes in time": {approval, soon, true}, "words for an approval": {approval, words, false}, "a list for an approval": {approval, bare, false},
		"words": {question, words, true}, "a list": {question, bare, true}, "a yes for a question": {question, yes, false},
		"another digest": {ui.PageQuestion{Digest: "e"}, yes, false}, "nothing": {approval, nil, false},
	} {
		if _, ok := answerFor(tc.q, string(tc.text)); ok != tc.want {
			t.Errorf("%s: %v", name, ok)
		}
	}
}

func TestThePageShowsWhatChanged(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	id := r.start("WRITE a file", func(d *dispatch) { d.opts.PermissionMode = "acceptEdits" })
	r.waitState(id, fleet.Completed)
	changes, err := w.Changes(t.Context(), id)
	if err != nil || len(changes.Files) != 1 || changes.Summary != "1 file · +1 -0" || changes.Files[0].Diff[0] != (ui.PageDiffLine{Kind: "a", Number: 1, Text: "written"}) {
		t.Errorf("changes: %+v, %v", changes, err)
	}
	if _, err := w.Changes(t.Context(), "zz"); !errors.Is(err, fleet.ErrNotFound) {
		t.Errorf("of nothing: %v", err)
	}
}

func TestTheWordsForAnAnswer(t *testing.T) {
	t.Parallel()
	for title, want := range map[string]string{
		"Edit file · web/index.html": "the edit of web/index.html", "Bash(git push origin main)": "git push origin main", "Review the plan": "the plan", "Fetch example.com": "Fetch example.com", "explorer · Edit file · a.go": "explorer · the edit of a.go",
	} {
		if got := answeredWith(title, ui.PageQuestion{Options: []ui.PageOption{{Label: "Yes", Yes: true}}}, ui.OutsideAnswer{}); got != "You said yes to "+want {
			t.Errorf("%s: %q", title, got)
		}
	}
	// Which yes it was stands there in a few words, or in those of the button when it allows less than
	// the first one.
	for label, want := range map[string]string{
		"Yes, allow once": "", "Yes, this file once": "",
		"Yes, allow all edits this session":                ", and to the next ones",
		"Yes, and allow reading /x for this session":       ", and to the next ones",
		"Yes, and don't ask again in Notes this session":   ", and to the next ones",
		"Yes, but ask before each change":                  ": ask before each change",
		"Yes, auto-accept edits":                           ": auto-accept edits",
		"Yes, and don't ask again for `git push` commands": ", and to the next ones",
	} {
		q := ui.PageQuestion{Options: []ui.PageOption{{Number: 0, Label: "Yes"}, {Number: 2, Label: label, Yes: true}}}
		if got := answeredWith("Review the plan", q, ui.OutsideAnswer{Option: 2}); got != "You said yes to the plan"+want {
			t.Errorf("%s: %q", label, got)
		}
	}
	if got := answeredWith("Retry", ui.PageQuestion{}, ui.OutsideAnswer{Option: ui.NoAnswers}); got != "You gave no answer" {
		t.Error(got)
	}
	if got := answeredWith("Retry", ui.PageQuestion{}, ui.OutsideAnswer{Answers: []ui.AskAnswer{{Selected: []string{"No"}, Custom: "only at night"}, {Selected: []string{"5"}}}}); !strings.HasPrefix(got, "You answered: ") || !strings.Contains(got, "only at night") || !strings.HasSuffix(got, "; 5") {
		t.Error(got)
	}
}

// A page that follows one session can fetch the open question of another, with the same digest as
// an open conversation, and gets nothing once it is answered or only open in a terminal.
func TestThePageReadsTheOpenQuestionOfAnotherSession(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	w := r.webOf()
	first := r.start("WRITE a file")
	second := r.start("ASK me")
	s := r.follow(w, first)
	openFirst := s.asked("out.txt")

	rowFirst := r.webRow(w, first)
	if rowFirst.AsksID != openFirst.ID || strings.Contains(rowFirst.Wants, "out.txt") {
		t.Fatalf("first row: %+v, open %+v", rowFirst, openFirst)
	}
	gotFirst, err := w.Question(t.Context(), first)
	if err != nil {
		t.Fatalf("question of first: %v", err)
	}
	wantJSON, _ := json.Marshal(openFirst)
	gotJSON, _ := json.Marshal(gotFirst)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("open conversation has %s\nquestion endpoint has %s", wantJSON, gotJSON)
	}

	// second is never followed, yet its full question is readable and answerable.
	r.waitState(second, fleet.NeedsInput)
	rowSecond := r.webRow(w, second)
	if rowSecond.State != web.RowAsks || rowSecond.AsksID == "" {
		t.Fatalf("second row: %+v", rowSecond)
	}
	gotSecond, err := w.Question(t.Context(), second)
	if err != nil || gotSecond.ID != rowSecond.AsksID || gotSecond.Digest == "" || len(gotSecond.Parts) != 1 || gotSecond.Parts[0].Question != "Retry on 429?" {
		t.Fatalf("question of second: %+v, %v", gotSecond, err)
	}
	part := ui.AskAnswer{Header: "Retry", Question: gotSecond.Parts[0].Question, Selected: []string{"Yes, retry"}}
	if err := w.Answer(t.Context(), second, gotSecond.ID, ui.OutsideAnswer{Digest: gotSecond.Digest, Answers: []ui.AskAnswer{part}}); err != nil {
		t.Fatalf("answer second: %v", err)
	}
	r.waitState(second, fleet.Completed)
	if _, err := w.Question(t.Context(), second); !errors.Is(err, fleet.ErrAnswered) {
		t.Errorf("after answering second: %v", err)
	}
	if row := r.webRow(w, second); row.AsksID != "" {
		t.Errorf("after answering second, row still has AsksID %q", row.AsksID)
	}
	if _, err := w.Question(t.Context(), "zz"); !errors.Is(err, fleet.ErrNotFound) {
		t.Errorf("unknown session: %v", err)
	}

	// A question open only in a terminal has no AsksID and cannot be fetched as a web question.
	r.trusts()
	term := r.open()
	term.send("remember 7\r")
	waitForOutput(t, term.out, "Did: remember 7")
	term.send("WRITE a file\r")
	var termRow web.Row
	for deadline := time.Now().Add(20 * time.Second); termRow.State != web.RowAsks; time.Sleep(20 * time.Millisecond) {
		rows, err := w.List(t.Context())
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("terminal row never asked: %+v, %v", rows, err)
		}
		for _, row := range rows {
			if strings.HasPrefix(row.ID, savedMark) && row.State == web.RowAsks {
				termRow = row
			}
		}
	}
	if termRow.AsksID != "" {
		t.Errorf("terminal-only session has AsksID %q", termRow.AsksID)
	}
	if _, err := w.Question(t.Context(), termRow.ID); !errors.Is(err, fleet.ErrAnswered) {
		t.Errorf("terminal-only session question: %v", err)
	}
	term.send("\x03\x04")
	term.ends()
}
