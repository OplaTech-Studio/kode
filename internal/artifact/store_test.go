package artifact

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestStore(t *testing.T, session string) *Store {
	t.Helper()
	s := NewStore(filepath.Join(t.TempDir(), "artifacts"))
	clock := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { clock = clock.Add(time.Second); return clock })
	s.SetSession(func() string { return session })
	return s
}

func TestStoreWriteReadRoundTripWithPrivateAtomicFiles(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess-1")
	m, err := s.Write(KindPlan, "auth-plan.md", "# Plan\n\n1. do it\n")
	if err != nil {
		t.Fatal(err)
	}
	if m.Kind != KindPlan || m.Revision != 1 || m.Status != StatusDraft || m.Lines != 3 || m.SessionID != "sess-1" {
		t.Fatalf("meta = %+v", m)
	}
	got, err := s.Get(m.ID)
	if err != nil || got != m {
		t.Fatalf("Get = %+v, %v; want %+v", got, err, m)
	}
	if text, err := s.Content(m.ID); err != nil || text != "# Plan\n\n1. do it\n" {
		t.Fatalf("Content = %q, %v", text, err)
	}
	list, err := s.List(context.Background())
	if err != nil || len(list) != 1 || list[0].ID != m.ID {
		t.Fatalf("List = %+v, %v", list, err)
	}
	err = filepath.WalkDir(s.Dir(), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := os.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", p, info.Mode().Perm(), want)
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			t.Errorf("temporary file left behind: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("../../etc"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get with a path for an id = %v, want ErrNotFound", err)
	}
}

func TestStoreRevisionsBySessionAndName(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	first, err := s.Write(KindPlan, "plan.md", "v1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus(first.ID, StatusApproved, ""); err != nil {
		t.Fatal(err)
	}
	same, err := s.Write(KindPlan, "plan.md", "v1")
	if err != nil || same.Revision != 1 {
		t.Fatalf("identical content made a revision: %+v, %v", same, err)
	}
	second, err := s.Write(KindPlan, "plan.md", "v2")
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.Revision != 2 || second.Status != StatusDraft {
		t.Fatalf("second write = %+v, want revision 2 of %s back to draft", second, first.ID)
	}
	if old, err := s.Revision(first.ID, 1); err != nil || old != "v1" {
		t.Fatalf("revision 1 = %q, %v", old, err)
	}
	if text, _ := s.Content(first.ID); text != "v2" {
		t.Fatalf("latest = %q", text)
	}
	if _, err := s.Revision(first.ID, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revision 3 = %v, want ErrNotFound", err)
	}

	// Another session writing the same name starts its own artifact.
	s.SetSession(func() string { return "b" })
	other, err := s.Write(KindDoc, "plan.md", "theirs")
	if err != nil || other.ID == first.ID || other.Revision != 1 {
		t.Fatalf("other session = %+v, %v", other, err)
	}
	if found, err := s.Find(context.Background(), "plan.md"); err != nil || found.ID != other.ID {
		t.Fatalf("Find prefers the current session: %+v, %v", found, err)
	}
	// Revise ignores sessions: the user's own edit of an older artifact.
	rev, err := s.Revise(first.ID, "v3")
	if err != nil || rev.Revision != 3 {
		t.Fatalf("Revise = %+v, %v", rev, err)
	}
}

func TestStoreRefusesOversizedOrBadInput(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	for _, tc := range []struct {
		name, art, content string
		kind               Kind
	}{
		{"empty name", " ", "x", KindDoc},
		{"slash in name", "a/b.md", "x", KindDoc},
		{"line break in name", "a\nb", "x", KindDoc},
		{"long name", strings.Repeat("n", MaxNameBytes+1), "x", KindDoc},
		{"content over 1 MiB", "big.md", strings.Repeat("x", MaxContentBytes+1), KindDoc},
		{"invalid UTF-8", "bad.md", "\xff\xfe", KindDoc},
		{"media through Write", "m.png", "x", KindMedia},
	} {
		if _, err := s.Write(tc.kind, tc.art, tc.content); err == nil {
			t.Errorf("%s: Write accepted it", tc.name)
		}
	}
	if _, err := s.ImportMedia("huge.png", bytes.NewReader(make([]byte, MaxMediaBytes+1))); err == nil {
		t.Error("ImportMedia accepted more than 20 MiB")
	}
	m, err := s.ImportMedia("shot.PNG", strings.NewReader("\x89PNG"))
	if err != nil || m.Kind != KindMedia || m.MediaFile != "media.png" {
		t.Fatalf("ImportMedia = %+v, %v", m, err)
	}
	if p, err := s.MediaPath(m.ID); err != nil || filepath.Dir(p) != filepath.Join(s.Dir(), m.ID) {
		t.Fatalf("MediaPath = %q, %v", p, err)
	}
	if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "x"}); err == nil {
		t.Error("a media artifact took a comment")
	}
}

func TestStoreCommentsCRUDAndBounds(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	m, err := s.Write(KindDoc, "doc.md", "one\ntwo\nthree\n")
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Comment(m.ID, Comment{LineStart: 3, LineEnd: 2, Body: "  merge these  "})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == "" || c.LineStart != 2 || c.LineEnd != 3 || c.Quote != "two\nthree" || c.Body != "merge these" || c.Author != AuthorUser || c.Revision != 1 {
		t.Fatalf("comment = %+v", c)
	}
	for _, bad := range []Comment{
		{LineStart: 1, LineEnd: 1, Body: "   "},
		{LineStart: 0, LineEnd: 1, Body: "x"},
		{LineStart: 1, LineEnd: 9, Body: "x"},
		{LineStart: 1, LineEnd: 1, Body: strings.Repeat("b", MaxCommentBytes+1)},
		{LineStart: 1, LineEnd: 1, Body: "x", Revision: 7},
	} {
		if _, err := s.Comment(m.ID, bad); err == nil {
			t.Errorf("Comment(%+v) was accepted", bad)
		}
	}
	long, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "q", Quote: strings.Repeat("é", MaxQuoteBytes)})
	if err != nil || len(long.Quote) > MaxQuoteBytes || !strings.HasPrefix(long.Quote, "é") {
		t.Fatalf("quote not bounded on a rune boundary: %d bytes, %v", len(long.Quote), err)
	}

	body, yes := "rewritten", true
	if err := s.UpdateComment(m.ID, c.ID, &body, &yes); err != nil {
		t.Fatal(err)
	}
	all, _ := s.Comments(m.ID)
	if len(all) != 2 || all[0].Body != "rewritten" || !all[0].Resolved {
		t.Fatalf("after update: %+v", all)
	}
	if err := s.DeleteComment(m.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteComment(m.ID, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v", err)
	}
	if all, _ = s.Comments(m.ID); len(all) != 1 || all[0].ID != long.ID {
		t.Fatalf("after delete: %+v", all)
	}
	info, err := os.Stat(filepath.Join(s.Dir(), m.ID, "comments.jsonl"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("comments.jsonl mode = %v, %v", info, err)
	}
}

// Hundreds of comments must not fill the context at once: the rest waits for
// the next messages, and none is lost.
func TestTakeContextBlockSpreadsManyCommentsOverMessages(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	want := map[string]bool{}
	for _, name := range []string{"one.md", "two.md"} {
		m, err := s.Write(KindDoc, name, "alpha\n")
		if err != nil {
			t.Fatal(err)
		}
		for i := range 15 {
			body := fmt.Sprintf("%s-%02d %s", name, i, strings.Repeat("x", 3000))
			if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: body}); err != nil {
				t.Fatal(err)
			}
			want[body[:9]] = true
		}
	}
	total := 0
	for total < 30 {
		block, n, err := s.TakeContextBlock(context.Background())
		if err != nil || n == 0 {
			t.Fatalf("after %d comments: %d more, %v", total, n, err)
		}
		if len(block) > maxContextBlockBytes+512 {
			t.Fatalf("one message carries %d bytes of comments", len(block))
		}
		total += n
		if left := strings.Contains(block, fmt.Sprintf("(%d more comments", 30-total)); left != (total < 30) {
			t.Errorf("after %d of 30 the block says: %s", total, block[len(block)-120:])
		}
		for id := range want {
			if strings.Contains(block, id) {
				delete(want, id)
			}
		}
	}
	if len(want) != 0 {
		t.Errorf("comments never sent: %v", want)
	}
}

func TestTakeContextBlockDeliversEachCommentOnce(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	m, _ := s.Write(KindDoc, "report.md", "alpha\nbeta\n")
	if _, err := s.Comment(m.ID, Comment{LineStart: 2, LineEnd: 2, Body: "say why"}); err != nil {
		t.Fatal(err)
	}
	resolved, _ := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "done already"})
	yes := true
	_ = s.UpdateComment(m.ID, resolved.ID, nil, &yes)

	block, _, err := s.TakeContextBlock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"<artifact_comments>", `doc "report.md"`, `line 2: "beta"`, "say why"} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "done already") {
		t.Errorf("a resolved comment was sent:\n%s", block)
	}
	if again, _, _ := s.TakeContextBlock(context.Background()); again != "" {
		t.Fatalf("comments sent twice:\n%s", again)
	}
	// An edit sends the comment again.
	all, _ := s.Comments(m.ID)
	body := "say why, with numbers"
	_ = s.UpdateComment(m.ID, all[0].ID, &body, nil)
	if again, _, _ := s.TakeContextBlock(context.Background()); !strings.Contains(again, "with numbers") {
		t.Fatalf("edited comment not sent again: %q", again)
	}
}

// Two kode processes in one project have a store each, and neither loses what the other adds.
func TestTwoStoresOfOneProjectKeepAllComments(t *testing.T) {
	t.Parallel()
	first := newTestStore(t, "a")
	m := mustWrite(t, first, KindDoc, "notes.md", "one\n")
	second := NewStore(first.Dir())
	const each = 20
	var wg sync.WaitGroup
	for _, s := range []*Store{first, second} {
		wg.Go(func() {
			for range each {
				if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "x"}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if all, err := first.Comments(m.ID); err != nil || len(all) != 2*each {
		t.Errorf("%d comments are left of %d, %v", len(all), 2*each, err)
	}
}
