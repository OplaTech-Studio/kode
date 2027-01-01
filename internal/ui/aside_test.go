package ui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// asideRig is a box during a turn whose side questions are answered by answer.
func asideRig(t *testing.T, rows int, answer func(question string, earlier []AsideExchange, said func(string)) (string, error)) *fullscreenRig {
	t.Helper()
	r := newFullscreenRig(t, 70, rows)
	r.ed.SetAtOnce(func(line string) bool {
		question := strings.TrimSpace(strings.TrimPrefix(line, "/btw"))
		go r.ed.OpenAside("s1", question, func(earlier []AsideExchange, said func(string)) (string, error) {
			return answer(question, earlier, said)
		})
		return true
	})
	writeLines(r.scr, 1, 3)
	r.waitScreen(t, "the box", shows("────"))
	return r
}

func emptyBox(rows []string) bool { return slices.Contains(rows, ">") }

// The panel covers the box and leaves no trace: not in the conversation, and what was
// typed is there again.
func TestASideQuestionOpensAPanelOverTheBox(t *testing.T) {
	t.Parallel()
	goOn := make(chan struct{})
	r := asideRig(t, 24, func(question string, _ []AsideExchange, said func(string)) (string, error) {
		said("It is **bl")
		<-goOn
		return "It is **blue**.", nil
	})
	r.typeKeys(t, "/btw which colour?\r")
	r.waitScreen(t, "what is written so far", shows("It is"))
	close(goOn)
	got := r.waitScreen(t, "the answer", shows("It is blue."))
	if at := slices.IndexFunc(got, func(row string) bool { return strings.Contains(row, "/btw which colour?") }); at < 0 ||
		!strings.HasPrefix(got[at-1], "────") || !shows("line 03")(got) || !shows("esc closes · ctrl+y copies")(got) || emptyBox(got) {
		t.Errorf("the panel is not at the place of the box:\n%s", strings.Join(got, "\n"))
	}
	for _, closes := range []string{" ", "\r", "\x1b\x1b[99~"} {
		r.typeKeys(t, closes)
		got = r.waitScreen(t, "the box", func(rows []string) bool { return emptyBox(rows) && !shows("It is blue.")(rows) })
		if shows("which colour?")(got) {
			t.Errorf("%q leaves the question in the conversation:\n%s", closes, strings.Join(got, "\n"))
		}
		r.typeKeys(t, "/btw\r")
		r.waitScreen(t, "the panel again", shows("It is blue."))
	}
	r.typeKeys(t, "c") // a letter is text, also the first one
	r.typeKeys(t, "ho xem")
	r.waitScreen(t, "the text in the box", func(rows []string) bool { return shows("> cho xem")(rows) && !shows("It is blue.")(rows) })
}

// What came of an answer that broke off stays above the reason, and is no answer to go on
// from. The command is one in capitals too.
func TestAnAnswerThatBrokeOffStaysInThePanel(t *testing.T) {
	t.Parallel()
	r := asideRig(t, 30, func(question string, earlier []AsideExchange, said func(string)) (string, error) {
		if question == "second" {
			return fmt.Sprintf("%d before it", len(earlier)), nil
		}
		said("The first half")
		return "", errors.New("the connection broke")
	})
	r.typeKeys(t, "/BTW first\r")
	r.waitScreen(t, "both", func(rows []string) bool { return shows("The first half")(rows) && shows("the connection broke")(rows) })
	r.typeKeys(t, " ")
	r.waitScreen(t, "the box", emptyBox)
	r.typeKeys(t, "/btw second\r")
	r.waitScreen(t, "the next answer", shows("0 before it"))
}

func TestThePanelStepsThroughEarlierQuestions(t *testing.T) {
	t.Parallel()
	var known []int
	r := asideRig(t, 30, func(question string, earlier []AsideExchange, _ func(string)) (string, error) {
		known = append(known, len(earlier))
		if question == "q3" {
			return "", errors.New("no answer today")
		}
		return "the answer to " + question, nil
	})
	r.typeKeys(t, "/btw\r")
	r.waitScreen(t, "how to ask", shows("/btw <question> asks something beside the work"))
	for i := range 8 {
		r.typeKeys(t, fmt.Sprintf("/btw q%d\r", i+1))
		want := fmt.Sprintf("the answer to q%d", i+1)
		if i == 2 {
			want = "no answer today"
		}
		r.waitScreen(t, want, shows(want))
		if i < 7 {
			r.typeKeys(t, " ")
			r.waitScreen(t, "the box", emptyBox)
		}
	}
	if want := []int{0, 1, 2, 2, 3, 4, 5, 6}; !slices.Equal(known, want) {
		t.Errorf("the model knew %v earlier questions, want %v", known, want)
	}
	r.waitScreen(t, "five of the earlier ones", func(rows []string) bool {
		return shows("… 2 older")(rows) && shows("/btw q3")(rows) && shows("/btw q7")(rows) && !shows("/btw q2")(rows) && shows("(8 of 8)")(rows)
	})
	for _, step := range []struct{ keys, want string }{
		{"\x1b[1;2D", "the answer to q7"}, {"\x1b[Z", "the answer to q6"},
		{"\x1b[1;2C", "the answer to q7"}, {"\t\t", "the answer to q1"},
	} {
		r.typeKeys(t, step.keys)
		r.waitScreen(t, step.want, shows(step.want))
	}
	r.typeKeys(t, "\x18\t\x1b[Z\x18") // another key between them takes the first one back
	r.waitScreen(t, "the question whether to forget", func(rows []string) bool {
		return shows("press ctrl+x again to forget 7 other questions")(rows) && shows("the answer to q1")(rows)
	})
	r.typeKeys(t, "\x18")
	r.waitScreen(t, "what it forgot", shows("forgot 7 other questions"))
	r.typeKeys(t, "\t")
	r.waitScreen(t, "no other question", func(rows []string) bool { return shows("the answer to q1")(rows) && !shows("tab other")(rows) })
}

func TestALongAnswerScrollsInThePanel(t *testing.T) {
	t.Parallel()
	var lines []string
	for i := range 60 {
		lines = append(lines, fmt.Sprintf("- point %02d", i+1))
	}
	r := asideRig(t, 24, func(string, []AsideExchange, func(string)) (string, error) { return strings.Join(lines, "\n"), nil })
	r.typeKeys(t, "/btw all?\r")
	first := r.waitScreen(t, "the start", func(rows []string) bool { return shows("point 01")(rows) && !shows("point 30")(rows) })
	if !shows("line 01")(first) || !shows("↑/↓ 1-10 of 60")(first) {
		t.Errorf("the work above it is gone:\n%s", strings.Join(first, "\n"))
	}
	for _, step := range []struct{ keys, is, not string }{
		{"\x1b[B", "point 02", "point 01"}, {"\x1b[A\x1b[A", "point 01", "point 30"}, {"\x1b[6~", "point 12", "point 01"},
		{"\x1b[F", "point 60", "point 01"}, {"\x1b[B", "point 60", "point 01"}, {"\x1b[5~", "point 45", "point 60"}, {"\x1b[H", "point 01", "point 60"},
	} {
		r.typeKeys(t, step.keys)
		r.waitScreen(t, step.is, func(rows []string) bool { return shows(step.is)(rows) && !shows(step.not)(rows) })
	}
}

// An answer that comes when the panel is closed is not lost, and another conversation
// does not know the questions of this one.
func TestAnAnswerWaitsForThePanel(t *testing.T) {
	t.Parallel()
	goOn := make(chan struct{})
	r := asideRig(t, 24, func(string, []AsideExchange, func(string)) (string, error) {
		<-goOn
		return "it is late", nil
	})
	r.typeKeys(t, "/btw when?\r")
	r.waitScreen(t, "the panel", shows("kode is answering"))
	r.typeKeys(t, " ")
	r.waitScreen(t, "the box", emptyBox)
	close(goOn)
	r.waitScreen(t, "the word about it", shows("/btw shows the answer to what you asked"))
	r.typeKeys(t, "/btw\r")
	r.waitScreen(t, "the answer", shows("it is late"))
	r.typeKeys(t, " ")
	r.waitScreen(t, "the box again", emptyBox) // or the key would close the next panel
	r.ed.OpenAside("s2", "", nil)
	r.waitScreen(t, "nothing of the other conversation", shows("asks something beside the work"))
}

// The panel of one command may open over the next one, which the user is just typing. The enter that ends
// that line was taken to close the panel, and the command stood in the box for good.
func TestAnEnterRightBehindThePanelSendsTheLine(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 70, 24)
	line := r.readLine()
	r.waitPrompt(t)
	over := func(since time.Duration) {
		t.Helper()
		r.ed.showAnswer("/cost", "it was cheap")
		r.ed.mu.Lock()
		r.ed.aside.since = r.ed.aside.since.Add(-since)
		r.ed.mu.Unlock()
		r.typeKeys(t, "\r")
	}
	r.typeKeys(t, "half a though")
	r.waitScreen(t, "the line", shows("> half a though"))
	over(asideUnread) // who has had the time to read it means the panel
	r.waitScreen(t, "the box", func(rows []string) bool { return shows("> half a though")(rows) && !shows("it was cheap")(rows) })
	r.typeKeys(t, "t")
	r.waitScreen(t, "the whole line", shows("> half a thought"))
	over(0)
	if got := <-line; got != "half a thought" {
		t.Errorf("it sent %q", got)
	}
}

// A question of the work covers the panel, which is there again after the answer.
func TestADialogCoversThePanel(t *testing.T) {
	t.Parallel()
	r := asideRig(t, 24, func(string, []AsideExchange, func(string)) (string, error) { return "it is blue", nil })
	r.typeKeys(t, "/btw which?\r")
	r.waitScreen(t, "the answer", shows("it is blue"))
	done := make(chan ApprovalResult, 1)
	go func() {
		res, _ := r.p.ApproveShell(r.ctx, ShellPrompt{Command: "make"})
		done <- res
	}()
	r.waitScreen(t, "the question", func(rows []string) bool {
		return shows("Do you want to proceed?")(rows) && !shows("it is blue")(rows)
	})
	if r.ed.viewShown() {
		t.Error("the keys that scroll are for the panel under the dialog")
	}
	if res := refuse(t, r, done); res.Approved {
		t.Error("a no approves")
	}
	r.waitScreen(t, "the panel again", shows("it is blue"))
}

// A long question leaves room for its answer.
func TestALongQuestionIsCutInThePanel(t *testing.T) {
	t.Parallel()
	r := asideRig(t, 20, func(string, []AsideExchange, func(string)) (string, error) { return "it is short", nil })
	r.typeKeys(t, "/btw "+strings.Repeat("why ", 500)+"\r")
	got := r.waitScreen(t, "the answer", shows("it is short"))
	if n := strings.Count(strings.Join(got, "\n"), "why why"); !shows("…")(got) || !shows("line 01")(got) || n > 200 {
		t.Errorf("the question covers the work:\n%s", strings.Join(got, "\n"))
	}
}

func TestANoteStaysUpToDateInThePanel(t *testing.T) {
	t.Parallel()
	r := asideRig(t, 24, nil)
	var asked atomic.Int32
	go r.ed.OpenNote("/goal", func() string { return fmt.Sprintf("looked %d times", asked.Add(1)) })
	r.waitScreen(t, "the note", func(rows []string) bool { return shows("/goal")(rows) && shows("looked")(rows) })
	first := asked.Load()
	r.waitScreen(t, "the note again", func([]string) bool { return asked.Load() > first })
	r.typeKeys(t, "\t\x18 ") // it has no others
	r.waitScreen(t, "the box", emptyBox)
}
