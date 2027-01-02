package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What a rewind leaves, for the next message and for the next rewind.

// A conversation that went back alone leaves the files as the turns that are gone wrote them,
// and a rewind to before an earlier turn takes those back as well.
func TestFilesCanStillGoBackAfterOnlyTheConversationDid(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	if err := os.WriteFile(filepath.Join(r.repo, "a.txt"), []byte("of the user\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.read(t, "a.txt")
	r.runTurn(t, "first", turnWrite{"a.txt", "one\n"})
	r.runTurn(t, "second", turnWrite{"a.txt", "two\n"}, turnWrite{"b.txt", "new\n"})
	r.runTurn(t, "third", turnWrite{"b.txt", "newer\n"})
	id := r.active.currentID()
	rewind := func(turn int, mode ui.RewindMode) string {
		t.Helper()
		u := r.ui()
		turns := u.turns()
		plan, err := u.rewindPlan(id, turns[len(turns)-turn])
		if err != nil {
			t.Fatal(err)
		}
		out, err := u.applyRewind(t.Context(), turns[len(turns)-turn], mode, plan)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	rewind(2, ui.RewindConversationOnly)
	if got := r.ui().turns(); len(got) != 1 || got[0].changedFiles != 2 {
		t.Errorf("turns after it = %+v, want the first with both files", got)
	}
	r.read(t, "b.txt")
	r.runTurn(t, "another second", turnWrite{"b.txt", "once more\n"})
	rewind(2, ui.RewindCodeOnly)
	if got, err := os.ReadFile(filepath.Join(r.repo, "b.txt")); string(got) != "newer\n" {
		t.Errorf("before the new second turn b.txt had the work of the third, and now %q, %v", got, err)
	}
	if out := rewind(1, ui.RewindBoth); strings.Contains(out, "skipped") {
		t.Errorf("rewind to the start = %q", out)
	}
	if got, err := os.ReadFile(filepath.Join(r.repo, "a.txt")); string(got) != "of the user\n" {
		t.Errorf("a.txt = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(r.repo, "b.txt")); !os.IsNotExist(err) {
		t.Errorf("b.txt is still there: %v", err)
	}
}

// What a rewind has taken back is not changed any more, and /recap does not count it.
func TestTheRecapForgetsWhatWentBack(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	r.app.sessionID = r.active.currentID
	r.app.diary = &diary{dir: t.TempDir(), session: r.app.sessionID, clean: scrubSecretsOnly, now: time.Now}
	r.runTurn(t, "first", turnWrite{"a.txt", "one\n"})
	r.runTurn(t, "second", turnWrite{"a.txt", "two\nlines\n"}, turnWrite{"b.txt", "new\n"})
	back := func(mode ui.RewindMode) string {
		t.Helper()
		u := r.ui()
		plan, err := u.rewindPlan(r.active.currentID(), u.turns()[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := u.applyRewind(t.Context(), u.turns()[0], mode, plan); err != nil {
			t.Fatal(err)
		}
		return r.app.story(t.Context(), true, time.Now()).lay(100)
	}
	if got := back(ui.RewindBoth); !strings.Contains(got, "1 file edited, +1 -0: a.txt +1 -0") || strings.Contains(got, "b.txt") {
		t.Errorf("before the second turn:\n%s", got)
	}
	if got := back(ui.RewindCodeOnly); strings.Contains(got, "edited") {
		t.Errorf("before the first turn:\n%s", got)
	}
}

// A goal and what ends in the background begin turns in which the user has written nothing.
func TestATurnThatNobodyTypedIsNamedSo(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	r.runTurn(t, "first")
	r.runTurn(t, ui.ContextBlock("goal_status", "go through it once more"))
	if out, err := r.ui().command(t.Context(), ""); err != nil || !strings.HasSuffix(out, "\n  #2  (0 files)  (kode went on by itself)\n  #1  (0 files)  first") {
		t.Errorf("the turns are\n%s (%v)", out, err)
	}
}

// What the user has written at the lines of a diff or an artifact is a part of their message, and
// comes back with it. So does what waits for the next one.
func TestCommentsComeBackWithTheMessage(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	r.runTurn(t, "first")
	comment := ui.ContextBlock("diff_comments", "- a.txt\n  why?")
	r.runTurn(t, comment+"\n\n"+ui.ContextBlock("files_changed", "b.txt")+"\n\nsecond")
	later := ui.ContextBlock("artifact_comments", "- line 4\n  clearer")
	r.sess.AddUserContext(later)
	u := r.ui()
	out, err := u.applyRewind(t.Context(), u.turns()[0], ui.RewindConversationOnly, tools.RestorePlan{})
	if err != nil || !strings.Contains(out, "your comments go with your next message") {
		t.Errorf("the rewind says %q, %v", out, err)
	}
	hist := r.sess.History()
	if last := hist[len(hist)-1]; len(hist) != 3 || last.Content != comment+"\n"+later {
		t.Errorf("%d messages, the last one %q", len(hist), last.Content)
	}
	if turns := u.turns(); len(turns) != 1 {
		t.Errorf("turns = %+v, want the first alone", turns)
	}
	if out, err := u.applyRewind(t.Context(), u.turns()[0], ui.RewindConversationOnly, tools.RestorePlan{}); err != nil || !strings.Contains(out, "your comments") {
		t.Errorf("the next rewind says %q, %v", out, err)
	}
}
