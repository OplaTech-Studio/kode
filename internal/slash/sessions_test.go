package slash_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestResumeSearch(t *testing.T) {
	t.Parallel()
	found := []memory.SessionMatch{
		{SessionSummary: memory.SessionSummary{ID: "aaaaaaaa-0001", Title: "a title that is much longer than what fits before it\x1b[2J"}, Excerpt: "the retry\x1b[31m budget"},
		{SessionSummary: memory.SessionSummary{ID: "bbbbbbbb-0002", Title: "budget"}},
	}
	run := func(t *testing.T, resumer *fakeResumer, picker *fakePicker, line string) (string, error) {
		t.Helper()
		sr := slash.NewRouter(slash.Options{Resumer: resumer, Picker: picker, Workspace: config.WorkspacePaths{CWD: "/repo"}})
		res, err := sr.Dispatch(context.Background(), line)
		return res.Output, err
	}

	t.Run("picked", func(t *testing.T) {
		resumer, picker := &fakeResumer{found: found}, &fakePicker{canAnswer: true, ok: true, idx: 1}
		if _, err := run(t, resumer, picker, "/resume search  retry budget "); err != nil {
			t.Fatal(err)
		}
		if resumer.words != "retry budget" || resumer.lastID != "bbbbbbbb-0002" {
			t.Errorf("searched %q and resumed %q", resumer.words, resumer.lastID)
		}
		if it := picker.items[0]; len([]rune(it.Label)) > 32 || it.Note != found[0].Excerpt {
			t.Errorf("row = %+v, want the title cut so that the excerpt fits", it)
		}
		if picker.items[1].Label != "budget" {
			t.Errorf("row = %+v", picker.items[1])
		}
	})
	t.Run("without a terminal", func(t *testing.T) {
		out, err := run(t, &fakeResumer{found: found}, &fakePicker{}, "/resume SEARCH budget")
		if err != nil || !strings.Contains(out, "aaaaaaaa-0001") || !strings.Contains(out, `the retry\x1b[31m budget`) {
			t.Errorf("output = %q, %v", out, err)
		}
		// /resume 1 is the first of all sessions, not of those found.
		if strings.Contains(out, "1.") || strings.Contains(out, "#") {
			t.Errorf("the list offers numbers that /resume reads otherwise: %q", out)
		}
	})
	t.Run("nothing found", func(t *testing.T) {
		out, err := run(t, &fakeResumer{}, &fakePicker{canAnswer: true}, "/resume search zebra\x1b[2J")
		if err != nil || !strings.HasPrefix(out, `no saved session has zebra\x1b[2J`) {
			t.Errorf("output = %q, %v", out, err)
		}
	})
	t.Run("no words", func(t *testing.T) {
		if _, err := run(t, &fakeResumer{}, &fakePicker{canAnswer: true}, "/resume search"); err == nil || !strings.Contains(err.Error(), "usage: /resume search <words>") {
			t.Errorf("err = %v", err)
		}
	})
}

func TestResumeDeleteAsksFirst(t *testing.T) {
	t.Parallel()
	list := []memory.SessionSummary{{ID: "aaaaaaaa-0001", Title: "keep"}, {ID: "bbbbbbbb-0002", Title: "old\x1b[2J", MessageCount: 7}}
	for _, tc := range []struct {
		name, line      string
		picker          *fakePicker
		removed, output string
		fails           bool
	}{
		{name: "by id", line: "/resume delete bbbbbbbb-0002", picker: &fakePicker{canAnswer: true, yes: true}, removed: "bbbbbbbb-0002", output: `deleted session old\x1b[2J`},
		{name: "picked", line: "/resume delete", picker: &fakePicker{canAnswer: true, ok: true, idx: 1, yes: true}, removed: "bbbbbbbb-0002", output: "deleted"},
		{name: "not confirmed", line: "/resume delete bbbbbbbb-0002", picker: &fakePicker{canAnswer: true}, output: "cancelled"},
		{name: "ctrl+c at the question", line: "/resume delete bbbbbbbb-0002", picker: &fakePicker{canAnswer: true, yes: true, err: ui.ErrInputInterrupted}, output: "cancelled"},
		{name: "nothing picked", line: "/resume delete", picker: &fakePicker{canAnswer: true, yes: true}, output: "cancelled"},
		{name: "unknown", line: "/resume delete zzz", picker: &fakePicker{canAnswer: true, yes: true}, fails: true},
		{name: "nobody to confirm", line: "/resume delete bbbbbbbb-0002", picker: &fakePicker{yes: true}, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resumer := &fakeResumer{list: list}
			sr := slash.NewRouter(slash.Options{Resumer: resumer, Picker: tc.picker})
			res, err := sr.Dispatch(context.Background(), tc.line)
			if (err != nil) != tc.fails || !strings.Contains(res.Output, tc.output) {
				t.Errorf("%s = %q, %v", tc.line, res.Output, err)
			}
			if resumer.removed != tc.removed || resumer.lastID != "" {
				t.Errorf("removed %q, want %q; resumed %q", resumer.removed, tc.removed, resumer.lastID)
			}
			if tc.removed != "" && tc.picker.question != `Delete "old\\x1b[2J" (7 messages) for good?` {
				t.Errorf("asked %q", tc.picker.question)
			}
		})
	}
}

func TestSessionCommandsReachTheSession(t *testing.T) {
	t.Parallel()
	var got []string
	record := func(name string) func(context.Context, string) (string, error) {
		return func(_ context.Context, args string) (string, error) {
			got = append(got, name+" "+args)
			return "done", nil
		}
	}
	picker := &fakePicker{canAnswer: true, line: " typed name "}
	sr := slash.NewRouter(slash.Options{Picker: picker, Conversation: slash.ConversationCommands{
		Rename: record("rename"), Fork: record("fork"), Export: record("export"),
	}})
	for _, line := range []string{"/rename  my work ", "/rename", "/fork", "/fork 3", "/export a b.md"} {
		if res, err := sr.Dispatch(context.Background(), line); err != nil || res.Output != "done" {
			t.Errorf("%s = %q, %v", line, res.Output, err)
		}
	}
	if want := "rename my work|rename typed name|fork |fork 3|export a b.md"; strings.Join(got, "|") != want {
		t.Errorf("ran %q, want %q", got, want)
	}

	picker.line = ""
	if res, err := sr.Dispatch(context.Background(), "/rename"); err != nil || res.Output != "cancelled" {
		t.Errorf("no name typed = %q, %v", res.Output, err)
	}
	picker.canAnswer = false
	if _, err := sr.Dispatch(context.Background(), "/rename"); err == nil {
		t.Error("/rename without a name or a terminal did not fail")
	}
	picker.canAnswer, picker.err = true, errors.New("broken terminal")
	if _, err := sr.Dispatch(context.Background(), "/rename"); !errors.Is(err, picker.err) {
		t.Errorf("err = %v", err)
	}
	for _, line := range []string{"/rename x", "/fork", "/export", "/rewind"} {
		if _, err := slash.NewRouter(slash.Options{}).Dispatch(context.Background(), line); err == nil {
			t.Errorf("%s without a session did not fail", line)
		}
	}
}
