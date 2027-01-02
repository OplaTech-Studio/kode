package artifact

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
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

// HTML characters (<, >, &) must not expand 6x in comments.jsonl, and encoded
// comments that would exceed maxCommentsFileBytes must be refused before write
// instead of poisoning subsequent reads.
func TestCommentsEncodingBoundsAndHTMLChars(t *testing.T) {
	t.Parallel()
	t.Run("HTML characters stay compact and readable", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t, "sess")
		m := mustWrite(t, s, KindDoc, "html.md", "line\n")
		body := strings.Repeat("<a>&", 1000) // 4000 bytes
		all := make([]Comment, 300)
		for i := range all {
			all[i] = Comment{ID: "c", Revision: 1, LineStart: 1, LineEnd: 1, Body: body, Author: AuthorUser}
		}
		if err := s.writeCommentsLocked(m.ID, all); err != nil {
			t.Fatalf("writeCommentsLocked: %v", err)
		}
		if got, err := s.Comments(m.ID); err != nil || len(got) != len(all) {
			t.Fatalf("Comments after writing HTML-heavy comments: %d, %v", len(got), err)
		}
	})

	t.Run("oversized escaped comments are refused before write", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t, "sess")
		m := mustWrite(t, s, KindDoc, "quotes.md", "line\n")
		if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "initial"}); err != nil {
			t.Fatal(err)
		}
		heavy := strings.Repeat(`"`, MaxCommentBytes) // escapes 2x to 8192 bytes each
		tooBig := make([]Comment, 400)                // ~3.3 MB > maxCommentsFileBytes
		for i := range tooBig {
			tooBig[i] = Comment{ID: "c", Revision: 1, LineStart: 1, LineEnd: 1, Body: heavy, Author: AuthorUser}
		}
		if err := s.writeCommentsLocked(m.ID, tooBig); err == nil {
			t.Fatal("writeCommentsLocked wrote a comments.jsonl larger than maxCommentsFileBytes")
		}
		// Existing comments.jsonl must stay intact and readable.
		if got, err := s.Comments(m.ID); err != nil || len(got) != 1 || got[0].Body != "initial" {
			t.Fatalf("existing comments damaged: %+v, %v", got, err)
		}
		// PutPlan must refuse an incoming plan whose escaped comments exceed the file bound as unusable.
		id := "0000000000000000002a"
		it := workItem(id, "laptop", packedPlan(t, sharedPlan{
			Meta:     Meta{ID: id, Name: "remote.md", Kind: KindPlan, Status: StatusDraft},
			Text:     "line\n",
			Comments: tooBig,
		}))
		if err := s.PutPlan(it); !errors.Is(err, memory.ErrUnusableWork) {
			t.Fatalf("PutPlan with oversized escaped comments = %v, want ErrUnusableWork", err)
		}
	})
}

// One artifact with a damaged comments.jsonl must not stop Undelivered or
// TakeContextBlock from delivering comments on other healthy artifacts.
func TestBrokenCommentsFileDoesNotBlockOtherArtifacts(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	good := mustWrite(t, s, KindDoc, "good.md", "one\n")
	if _, err := s.Comment(good.ID, Comment{LineStart: 1, LineEnd: 1, Body: "deliver me"}); err != nil {
		t.Fatal(err)
	}
	bad := mustWrite(t, s, KindDoc, "bad.md", "one\n")
	if err := os.WriteFile(filepath.Join(s.Dir(), bad.ID, "comments.jsonl"), []byte("{not json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pending, err := s.Undelivered(t.Context())
	if err == nil {
		t.Error("Undelivered hid the broken artifact error")
	}
	if len(pending) != 1 || pending[0].Meta.ID != good.ID {
		t.Fatalf("Undelivered = %+v, want good.md pending despite bad.md", pending)
	}
	block, n, err := s.TakeContextBlock(t.Context())
	if err == nil {
		t.Error("TakeContextBlock hid the broken artifact error")
	}
	if n != 1 || !strings.Contains(block, "deliver me") {
		t.Fatalf("TakeContextBlock = n=%d, err=%v:\n%s", n, err, block)
	}
}

// Adding comments near maxCommentsFileBytes must reserve room for flipping
// delivered and resolved from false (omitted) to true so existing comments can
// always be marked delivered and resolved.
func TestMarkDeliveredAndResolveSucceedNearCommentsFileLimit(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	m := mustWrite(t, s, KindDoc, "full.md", "line\n")
	heavy := strings.Repeat(`"`, MaxCommentBytes) // escapes 2x to 8192 bytes per comment
	seed := make([]Comment, 330)
	ids := make([]string, 0, len(seed))
	for i := range seed {
		id := strings.Repeat("a", 8) + string([]byte{'0' + byte(i/100), '0' + byte((i/10)%10), '0' + byte(i%10), '0'})
		seed[i] = Comment{ID: id, Revision: 1, LineStart: 1, LineEnd: 1, Body: heavy, Author: AuthorUser}
		ids = append(ids, id)
	}
	if err := s.writeCheckedCommentsLocked(m.ID, seed); err != nil {
		t.Fatalf("seed writeCheckedCommentsLocked: %v", err)
	}
	// Pack right up against the limit via Store.Comment.
	for size := MaxCommentBytes; size >= 64; size /= 2 {
		for {
			c, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: strings.Repeat(`"`, size)})
			if err != nil {
				break
			}
			ids = append(ids, c.ID)
		}
	}
	if err := s.MarkDelivered(m.ID, ids); err != nil {
		t.Fatalf("MarkDelivered failed near file limit (%d comments): %v", len(ids), err)
	}
	yes := true
	for _, cid := range ids[len(ids)-3:] {
		if err := s.UpdateComment(m.ID, cid, nil, &yes); err != nil {
			t.Fatalf("UpdateComment(resolved=true) failed near file limit: %v", err)
		}
	}
}
