package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	if q.Asks != "Create out.txt?" || q.Body[0].Diff[0].Text != "written" || len(q.Options) != 3 || r.webRow(w, id).Now != "Create file · out.txt?" {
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
	if err := w.Answer(t.Context(), id, q.ID, yes); !errors.Is(err, fleet.ErrAnswered) {
		t.Errorf("once more: %v", err)
	}
	if len(r.model.requests("digest")) != 0 {
		t.Error("the answer went to the model as a message")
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
	if r.written() != "" || s.all[1].State != fleet.StepRefused || s.all[1].Text != "use docs/" {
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
		"yes": {approval, yes, true}, "words for an approval": {approval, words, false}, "a list for an approval": {approval, bare, false},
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
