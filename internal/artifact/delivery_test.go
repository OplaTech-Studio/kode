package artifact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// Comments that are marked as delivered must go out, also when those of the next
// artifact cannot be marked, which then wait for the next message.
func TestCommentsGoOutAlthoughTheNextOnesCannotBeMarked(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	first := mustWrite(t, s, KindPlan, "first.md", "alpha\nbeta\n")
	second := mustWrite(t, s, KindDoc, "second.md", "one\ntwo\n") // the newest is the first to be told
	for _, m := range []Meta{first, second} {
		if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "fix " + m.Name}); err != nil {
			t.Fatal(err)
		}
	}
	comments := filepath.Join(s.Dir(), first.ID, "comments.jsonl")
	saved, err := os.ReadFile(comments)
	if err != nil {
		t.Fatal(err)
	}
	lock := func(mode os.FileMode) {
		if err := os.Chmod(filepath.Dir(comments), mode); err != nil {
			t.Fatal(err)
		}
	}
	lock(0o500)
	t.Cleanup(func() { lock(0o700) })
	block, n, err := s.TakeContextBlock(t.Context())
	if err != nil || n != 1 || !strings.Contains(block, "fix second.md") || strings.Contains(block, "fix first.md") {
		t.Errorf("%d comments, %v:\n%s", n, err, block)
	}
	lock(0o700)
	if now, err := os.ReadFile(comments); err != nil || string(now) != string(saved) {
		t.Errorf("the comment that did not go out: %q, %v", now, err)
	}
	if block, n, err := s.TakeContextBlock(t.Context()); err != nil || n != 1 || !strings.Contains(block, "fix first.md") {
		t.Errorf("the next message: %d comments, %v:\n%s", n, err, block)
	}
}

// Another session in the same repository must not steal comments belonging to
// the session working on a plan, while a comment written from a session reaches
// that session.
func TestOtherSessionCannotStealPlanComments(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "artifacts")
	sessA := NewStore(dir)
	sessA.SetSession(func() string { return "sess-a" })
	sessB := NewStore(dir)
	sessB.SetSession(func() string { return "sess-b" })

	plan := mustWrite(t, sessA, KindPlan, "auth.md", "step 1\nstep 2\n")
	if _, err := sessA.Comment(plan.ID, Comment{LineStart: 2, LineEnd: 2, Body: "for session A"}); err != nil {
		t.Fatal(err)
	}
	if pending, err := sessB.Undelivered(t.Context()); err != nil || len(pending) != 0 {
		t.Fatalf("session B saw session A's pending comments: %+v, %v", pending, err)
	}
	if block, n, err := sessB.TakeContextBlock(t.Context()); err != nil || n != 0 || block != "" {
		t.Fatalf("session B stole session A's comments: n=%d, err=%v, block=%q", n, err, block)
	}
	// A comment added in session B belongs to session B, not session A.
	if _, err := sessB.Comment(plan.ID, Comment{LineStart: 1, LineEnd: 1, Body: "for session B"}); err != nil {
		t.Fatal(err)
	}
	blockA, nA, err := sessA.TakeContextBlock(t.Context())
	if err != nil || nA != 1 || !strings.Contains(blockA, "for session A") || strings.Contains(blockA, "for session B") {
		t.Fatalf("session A got n=%d, err=%v:\n%s", nA, err, blockA)
	}
	blockB, nB, err := sessB.TakeContextBlock(t.Context())
	if err != nil || nB != 1 || !strings.Contains(blockB, "for session B") || strings.Contains(blockB, "for session A") {
		t.Fatalf("session B got n=%d, err=%v:\n%s", nB, err, blockB)
	}
}

// TakeContextBlock must hold the cross-process store lock across both reading
// undelivered comments and marking them delivered so concurrent callers cannot
// duplicate them.
func TestTakeContextBlockWaitsForStoreLockBeforeReading(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess-a")
	m := mustWrite(t, s, KindDoc, "notes.md", "one\n")
	if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "once only"}); err != nil {
		t.Fatal(err)
	}
	unlock, err := config.LockFile(filepath.Join(s.Dir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	type res struct {
		block string
		n     int
		err   error
	}
	done := make(chan res, 1)
	go func() {
		b, n, err := s.TakeContextBlock(t.Context())
		done <- res{b, n, err}
	}()
	// Wait briefly, then mark the comment delivered directly while holding the
	// lock (simulating a concurrent process winning the race).
	time.Sleep(50 * time.Millisecond)
	all, err := s.Comments(m.ID)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	all[0].Delivered = true
	if err := s.writeCommentsLocked(m.ID, all); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()

	got := <-done
	if got.err != nil || got.n != 0 || got.block != "" {
		t.Fatalf("TakeContextBlock read before taking the store lock and duplicated delivery: %+v", got)
	}
}
