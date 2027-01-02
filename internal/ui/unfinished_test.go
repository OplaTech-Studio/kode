package ui

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const answerOfEveryKind = "Here are **three ways** to do it, each with `code`:\n\n" +
	"# First\n\n1. Use the *cache*, which is the fastest of them all and needs nothing but memory\n2. Split the work\n\n" +
	"```go\nfunc main() {\n\tfmt.Println(\"xin chào\")\n}\n```\n\n" +
	"| Way | Time |\n|---|---:|\n| cache | 2 s |\n| split | 5 s |\n\n" +
	"> quoted\n\n$$\n\\frac{a}{b}\n$$\n\nWhich one do you want?"

// TestAnAnswerIsVisibleWordByWord: every word shows as soon as it has come, and what
// stays on the screen in the end is what a stream without this prints.
func TestAnAnswerIsVisibleWordByWord(t *testing.T) {
	t.Parallel()
	final := func(live bool) (string, []string) {
		var out lockedBuffer
		width := func() int { return 60 }
		r := NewRenderer(&out, NewStyles(true))
		r.SetInteractive(width)
		a := NewActivity(r, live, width)
		a.now = func() time.Time { return time.Unix(1000, 0) }
		r.OnStreamOutput(a.Streaming)
		a.Thinking(1)
		s := r.BeginStream()
		var unseen []string
		for word := range strings.SplitAfterSeq(answerOfEveryKind, " ") {
			if err := s.WriteText(word); err != nil {
				t.Fatal(err)
			}
			shown := scrollback(&out)
			if plain := strings.TrimSpace(word); !strings.ContainsAny(plain, "\n|*`#>$") && !strings.Contains(shown, plain) {
				unseen = append(unseen, plain)
			}
		}
		if err := s.Finish(); err != nil {
			t.Fatal(err)
		}
		a.Finish()
		return scrollback(&out), unseen
	}
	without, _ := final(false)
	with, unseen := final(true)
	if len(unseen) > 0 {
		t.Errorf("these words did not show when they came: %q", unseen)
	}
	if with != without {
		t.Errorf("the answer ends as\n%s\nwant\n%s", with, without)
	}
}

// TestAnAnswerThatStandsStillSaysSo: a provider that stops in the middle of an answer is
// told from one that has finished, and the note leaves nothing behind.
func TestAnAnswerThatStandsStillSaysSo(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var out lockedBuffer
		width := func() int { return 80 }
		r := NewRenderer(&out, NewStyles(true))
		r.SetInteractive(width)
		a := NewActivity(r, true, width)
		r.OnStreamOutput(a.Streaming)
		a.Thinking(1)
		s := r.BeginStream()
		_ = s.WriteText("The answer is\n\nfor")
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if got := scrollback(&out); !strings.Contains(got, "for") || !strings.Contains(got, "no more from the provider for 25s · ctrl+c to stop") {
			t.Errorf("after 25 seconds the screen shows\n%s", got)
		}
		_ = s.WriteText("ty-two")
		if got := scrollback(&out); !strings.Contains(got, "forty-two") || strings.Contains(got, "no more") {
			t.Errorf("when it goes on the screen shows\n%s", got)
		}
		_ = s.Finish()
		a.Finish()
		want := []string{"⏺ The answer is", "", "  forty-two"}
		if got := strings.Split(strings.TrimRight(scrollback(&out), "\n"), "\n"); !slices.Equal(got, want) {
			t.Errorf("in the end the screen shows %q, want %q", got, want)
		}
	})
}

// TestAnAnswerThatComesAgainStandsThereOnce: the unfinished line of one that broke off
// goes, the rows that were printed stay.
func TestAnAnswerThatComesAgainStandsThereOnce(t *testing.T) {
	t.Parallel()
	var out lockedBuffer
	r := NewRenderer(&out, NewStyles(true))
	r.SetInteractive(func() int { return 60 })
	for _, answer := range []string{"The ans", "First line\nthe se", "First line\nthe second"} {
		s := r.BeginStream()
		_ = s.WriteText(answer)
		if strings.HasSuffix(answer, "second") {
			_ = s.Finish()
		} else if err := s.Drop(); err != nil || !s.WroteText() {
			t.Errorf("%q: %v, printed %t", answer, err, s.WroteText())
		}
	}
	got := scrollback(&out)
	if strings.Contains(got, "The ans") || strings.Count(got, "the se") != 1 || strings.Count(got, "First line") != 2 {
		t.Errorf("the screen shows\n%s", got)
	}
}

func TestQuotedTableStreamsWordByWord(t *testing.T) {
	t.Parallel()
	src := strings.Join([]string{
		"> Coding agent, window 3.000 token:",
		"> | Mảnh | Nội dung | Token |",
		"> |---|---|---:|",
		"> | 1 | system prompt | 250 |",
		"> - ghi chú đầu",
		"> ```go",
		"> x := 1",
		"> ```",
		"",
		"Xong.",
	}, "\n")
	run := func(live bool) string {
		var out lockedBuffer
		width := func() int { return 64 }
		r := NewRenderer(&out, NewStyles(true))
		r.SetInteractive(width)
		a := NewActivity(r, live, width)
		a.now = func() time.Time { return time.Unix(1000, 0) }
		r.OnStreamOutput(a.Streaming)
		a.Thinking(1)
		s := r.BeginStream()
		for word := range strings.SplitAfterSeq(src, " ") {
			if err := s.WriteText(word); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Finish(); err != nil {
			t.Fatal(err)
		}
		a.Finish()
		return scrollback(&out)
	}
	want, got := run(false), run(true)
	if got != want {
		t.Errorf("live quoted stream ended as:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(got, "│ ┌") || strings.Contains(got, "|---|---|") {
		t.Errorf("quoted table not drawn:\n%s", got)
	}
}

func TestQuotedTableReflowsOnScreenResize(t *testing.T) {
	t.Parallel()

	tty := newResizableTTY(80, 18)
	buf := &syncBuf{}
	scr := NewScreen(buf, tty, NewStyles(true))
	if err := scr.enter(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scr.exit)

	r := NewRenderer(scr, NewStyles(true))
	r.SetInteractive(func() int {
		cols, _ := scr.size()
		return cols
	})
	s := r.BeginStream()
	src := "> Intro:\n> | Mảnh | Nội dung | Tổng token |\n> |---|---|---:|\n> | 1 | system prompt | 250 |\n"
	if err := s.WriteText(src); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	wide := strings.Join(frame(scr, buf), "\n")
	if !strings.Contains(wide, "│ ┌") || !strings.Contains(wide, "│ │ 1") {
		t.Fatalf("wide screen frame missing quoted table:\n%s", wide)
	}
	// Shrink so the table switches to wrapped rows, still inside the quote bar.
	tty.resize(22, 18)
	scr.resized()
	narrow := strings.Join(frame(scr, buf), "\n")
	if !strings.Contains(narrow, "│ - Mảnh: 1") {
		t.Fatalf("narrow reflow lost quote bar:\n%s", narrow)
	}
	// Widen again so the bordered table returns inside the quote bar.
	tty.resize(80, 18)
	scr.resized()
	again := strings.Join(frame(scr, buf), "\n")
	if !strings.Contains(again, "│ ┌") || !strings.Contains(again, "│ │ 1") {
		t.Fatalf("wide reflow lost quoted table:\n%s", again)
	}
}
