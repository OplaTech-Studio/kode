package slash_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/slash"
)

func TestCopy(t *testing.T) {
	t.Parallel()
	const withCode = "Run this:\n\n```sh\nmake check\n```\n\nand in Go:\n\n~~~go\n\tx := 1\n~~~"
	answers := []slash.Answer{{Text: "**the last**"}, {Text: withCode, Redacted: true}}
	for _, tc := range []struct {
		name, line string
		picks      []int
		sure       bool
		copied     string
		says       string
		fails      string
	}{
		{name: "the last answer, without a question", line: "/copy", sure: true, copied: "**the last**", says: "copied the last answer, 12 characters (**the last**); /copy 2 takes the one before"},
		{name: "all of one with code", line: "/copy 2", picks: []int{0}, sure: true, copied: withCode, says: "copied answer 2 from the end, 62 characters; known secrets are left out"},
		{name: "a block, without a line end that a shell would run", line: "/copy 2", picks: []int{1}, sure: true, copied: "make check", says: "copied code block 1 of answer 2 from the end, 10 characters (make check)"},
		{name: "a block between other fences keeps its tabs", line: "/copy 2", picks: []int{2}, sure: true, copied: "\tx := 1", says: "code block 2"},
		{name: "nothing chosen", line: "/copy 2", picks: []int{-1}, sure: true, says: "nothing copied"},
		{name: "only the terminal was asked", line: "/copy", copied: "**the last**", says: "/export writes the conversation to a file"},
		{name: "further back than there are", line: "/copy 3", fails: "there are only 2 answers so far"},
		{name: "no number", line: "/copy all", fails: "usage: /copy"},
		{name: "zero", line: "/copy 0", fails: "usage: /copy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			copied := ""
			picker := &scriptPicker{picks: tc.picks}
			sr := slash.NewRouter(slash.Options{
				Picker:       picker,
				CopyText:     func(s string) (bool, error) { copied = s; return tc.sure, nil },
				Conversation: slash.ConversationCommands{Answers: func() []slash.Answer { return answers }},
			})
			res, err := sr.Dispatch(context.Background(), tc.line)
			if tc.fails != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fails) {
					t.Errorf("error %v, want %q", err, tc.fails)
				}
				return
			}
			if err != nil || !strings.Contains(res.Output, tc.says) || copied != tc.copied {
				t.Errorf("says %q, %v and copies %q", res.Output, err, copied)
			}
			if len(tc.picks) != len(picker.items) {
				t.Errorf("asked %d times", len(picker.items))
			}
			for _, items := range picker.items {
				if len(items) != 3 || items[1].Detail != "code 1 sh" || items[1].Label != "make check" || items[2].Label != "x := 1" {
					t.Errorf("offers %+v", items)
				}
			}
		})
	}
}

func TestCopyWithoutAnAnswerOrAClipboard(t *testing.T) {
	t.Parallel()
	none := slash.ConversationCommands{Answers: func() []slash.Answer { return nil }}
	sr := slash.NewRouter(slash.Options{CopyText: func(string) (bool, error) { return true, nil }, Conversation: none})
	if res, err := sr.Dispatch(context.Background(), "/copy"); err != nil || res.Output != "there is no answer to copy yet" {
		t.Errorf("in a new conversation: %q, %v", res.Output, err)
	}
	if _, err := slash.NewRouter(slash.Options{Conversation: none}).Dispatch(context.Background(), "/copy"); err == nil {
		t.Error("without a terminal it has to say so")
	}
	one := slash.ConversationCommands{Answers: func() []slash.Answer { return []slash.Answer{{Text: "x"}} }}
	broken := slash.NewRouter(slash.Options{CopyText: func(string) (bool, error) { return false, errors.New("the terminal is gone") }, Conversation: one})
	if _, err := broken.Dispatch(context.Background(), "/copy"); err == nil || !strings.Contains(err.Error(), "/export") {
		t.Errorf("a copy that failed says %v", err)
	}
}
