package artifact

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
