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
	"testing"
)

// mustWrite stores an artifact the test expects to be accepted.
func mustWrite(t *testing.T, s *Store, kind Kind, name, content string) Meta {
	t.Helper()
	m, err := s.Write(kind, name, content)
	if err != nil {
		t.Fatalf("Write(%s, %q): %v", kind, name, err)
	}
	return m
}

// noTempFiles fails when a write that gave up left its temporary file behind.
func noTempFiles(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".tmp-") {
			t.Errorf("temporary file left behind: %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// errReader is a media source that breaks off: the file it stood for went
// away while the import was reading it.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("source went away") }

// A store whose directory is a plain file has nothing to list and nowhere to
// put anything: every caller is told, none is handed an empty project.
func TestStoreDirectoryThatIsNotADirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "artifacts")
	if err := os.WriteFile(dir, []byte("a file where the store should be"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewStore(dir)
	if _, err := s.List(context.Background()); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("List = %v, want the read error", err)
	}
	if _, err := s.Find(context.Background(), "notes.md"); err == nil {
		t.Error("Find reported a missing artifact in a store it could not read")
	}
	if _, err := s.Write(KindDoc, "notes.md", "one\n"); err == nil {
		t.Error("Write stored an artifact in a store that is not a directory")
	}
	if _, err := s.Undelivered(context.Background()); err == nil {
		t.Error("Undelivered reported no comments in a store it could not read")
	}
	if _, err := s.ImportMedia("shot.png", strings.NewReader("png")); err == nil {
		t.Error("ImportMedia stored a media artifact in a store that is not a directory")
	}
	if entries, err := os.ReadDir(filepath.Dir(dir)); err != nil || len(entries) != 1 {
		t.Errorf("the store left files next to %s: %v, %v", dir, entries, err)
	}
}

func TestStoreListSkipsWhatIsNotAnArtifactAndSortsMediaLast(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	first := mustWrite(t, s, KindDoc, "one.md", "one\n")
	second := mustWrite(t, s, KindDoc, "two.md", "two\n")
	shot, err := s.ImportMedia("shot.png", strings.NewReader("png"))
	if err != nil {
		t.Fatal(err)
	}
	// Things that live next to the artifacts but are not artifacts: a stray
	// file, a directory that is not named like an id, and an id whose meta
	// file never got written.
	empty := "0000000000000000000a"
	for _, d := range []struct {
		name string
		dir  bool
	}{{"notes.txt", false}, {"not-an-artifact", true}, {empty, true}} {
		p := filepath.Join(s.Dir(), d.name)
		var err error
		if d.dir {
			err = os.Mkdir(p, 0o700)
		} else {
			err = os.WriteFile(p, []byte("x"), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("List = %+v, want the two documents and the media", list)
	}
	// Newest document first, and the media after every document although it is
	// the newest artifact of all.
	if list[0].ID != second.ID || list[1].ID != first.ID || list[2].ID != shot.ID {
		t.Errorf("List order = %s, %s, %s; want %s, %s, %s", list[0].Name, list[1].Name, list[2].Name,
			second.Name, first.Name, shot.Name)
	}
	if got, err := s.Get(empty); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get of a directory without a meta file = %+v, %v; want ErrNotFound", got, err)
	}
}

func TestStoreFindWithoutASessionTakesTheNewestOfThatName(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	mustWrite(t, s, KindDoc, "notes.md", "from a")
	s.SetSession(func() string { return "b" })
	newer := mustWrite(t, s, KindDoc, "notes.md", "from b")
	// A store with no session, and one whose session wrote nothing, both fall
	// back to the newest artifact of that name.
	for _, session := range []string{"", "c"} {
		s.SetSession(func() string { return session })
		got, err := s.Find(context.Background(), "notes.md")
		if err != nil || got.ID != newer.ID {
			t.Errorf("Find from session %q = %+v, %v; want the newest %s", session, got, err, newer.ID)
		}
	}
}

// A turn that was cancelled must not keep walking the artifacts.
func TestStoreStopsForACancelledCaller(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	mustWrite(t, s, KindDoc, "notes.md", "one\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.List(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("List = %v, want context.Canceled", err)
	}
	if _, err := s.Find(ctx, "notes.md"); !errors.Is(err, context.Canceled) {
		t.Errorf("Find = %v, want context.Canceled", err)
	}
	if _, err := s.Undelivered(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Undelivered = %v, want context.Canceled", err)
	}
}

func TestStoreRefusesArtifactsThatAreMissingOrNotText(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	doc := mustWrite(t, s, KindDoc, "notes.md", "one\ntwo\n")
	shot, err := s.ImportMedia("shot.png", strings.NewReader("png"))
	if err != nil {
		t.Fatal(err)
	}
	missing := "ffffffffffffffffffff"
	cases := []struct {
		name string
		run  func() error
		want error
	}{
		{"the content of a missing artifact", func() error { _, err := s.Content(missing); return err }, ErrNotFound},
		{"revision 0", func() error { _, err := s.Revision(doc.ID, 0); return err }, ErrNotFound},
		{"a revision of something that is not an id", func() error { _, err := s.Revision("nope", 1); return err }, ErrNotFound},
		{"the media path of a missing artifact", func() error { _, err := s.MediaPath(missing); return err }, ErrNotFound},
		{"the media path of a document", func() error { _, err := s.MediaPath(doc.ID); return err }, nil},
		{"a new revision of a missing artifact", func() error { _, err := s.Revise(missing, "x"); return err }, ErrNotFound},
		{"a new revision of media", func() error { _, err := s.Revise(shot.ID, "x"); return err }, nil},
		{"a status on a missing artifact", func() error { _, err := s.SetStatus(missing, StatusApproved, ""); return err }, ErrNotFound},
		{"a status that does not exist", func() error { _, err := s.SetStatus(doc.ID, Status("maybe"), ""); return err }, nil},
		{"a comment on a missing artifact", func() error {
			_, err := s.Comment(missing, Comment{LineStart: 1, LineEnd: 1, Body: "x"})
			return err
		}, ErrNotFound},
		{"the comments of something that is not an id", func() error { _, err := s.Comments("nope"); return err }, ErrNotFound},
		{"an edit to a comment that is gone", func() error {
			body := "changed"
			return s.UpdateComment(doc.ID, "gone", &body, nil)
		}, ErrNotFound},
		{"a delete of a comment that is gone", func() error { return s.DeleteComment(doc.ID, "gone") }, ErrNotFound},
		{"an artifact kind that does not exist", func() error { _, err := ParseKind("slides"); return err }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("%s = %v, want %v", tc.name, err, tc.want)
			}
		})
	}
}

func TestStoreRefusesBadInputAndLeavesTheArtifactAsItWas(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	doc := mustWrite(t, s, KindPlan, "plan.md", "one\n")
	c, err := s.Comment(doc.ID, Comment{LineStart: 1, LineEnd: 1, Body: "ask why"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		run  func() error
	}{
		{"a document name that is not UTF-8", func() error { _, err := s.Write(KindDoc, "\xff\xfe.md", "x"); return err }},
		{"a media name that is not UTF-8", func() error { _, err := s.ImportMedia("\xff\xfe.png", strings.NewReader("x")); return err }},
		{"media without a name", func() error { _, err := s.ImportMedia("  ", strings.NewReader("x")); return err }},
		{"media whose source fails", func() error { _, err := s.ImportMedia("shot.png", errReader{}); return err }},
		{"a revision over 1 MiB", func() error {
			_, err := s.Revise(doc.ID, strings.Repeat("x", MaxContentBytes+1))
			return err
		}},
		{"a revision that is not UTF-8", func() error { _, err := s.Revise(doc.ID, "\xff"); return err }},
		{"a comment that is not UTF-8", func() error {
			_, err := s.Comment(doc.ID, Comment{LineStart: 1, LineEnd: 1, Body: "\xff"})
			return err
		}},
		{"a quoted line that is not UTF-8", func() error {
			_, err := s.Comment(doc.ID, Comment{LineStart: 1, LineEnd: 1, Body: "x", Quote: "\xff"})
			return err
		}},
		{"an edit that is empty", func() error { body := "  "; return s.UpdateComment(doc.ID, c.ID, &body, nil) }},
		{"an edit over the limit", func() error {
			body := strings.Repeat("b", MaxCommentBytes+1)
			return s.UpdateComment(doc.ID, c.ID, &body, nil)
		}},
		{"an edit that is not UTF-8", func() error { body := "\xff"; return s.UpdateComment(doc.ID, c.ID, &body, nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
		})
	}
	if got, err := s.Get(doc.ID); err != nil || got.Revision != 1 || got.Status != StatusDraft {
		t.Fatalf("artifact after the refusals = %+v, %v; want revision 1, draft", got, err)
	}
	if text, err := s.Content(doc.ID); err != nil || text != "one\n" {
		t.Fatalf("content after the refusals = %q, %v", text, err)
	}
	if all, err := s.Comments(doc.ID); err != nil || len(all) != 1 || all[0].Body != "ask why" {
		t.Fatalf("comments after the refusals = %+v, %v", all, err)
	}
}

func TestStoreMediaKeepsItsNameAndExtension(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	for _, tc := range []struct{ name, file string }{
		{"diagram.svg", "media.svg"},
		{"photo", "media.bin"},
		{"scan.photo-too-long", "media.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := s.ImportMedia(tc.name, strings.NewReader(tc.name))
			if err != nil {
				t.Fatal(err)
			}
			path, err := s.MediaPath(m.ID)
			if err != nil || filepath.Base(path) != tc.file {
				t.Fatalf("MediaPath = %q, %v; want the file %s", path, err, tc.file)
			}
			stored, err := os.ReadFile(path)
			if err != nil || string(stored) != tc.name {
				t.Errorf("stored bytes = %q, %v", stored, err)
			}
		})
	}
	// A document under the name of an image would shadow it in the session.
	if _, err := s.Write(KindDoc, "diagram.svg", "text"); err == nil || !strings.Contains(err.Error(), "media") {
		t.Fatalf("Write under a media name = %v, want a refusal that says it is media", err)
	}
	// Media takes no comments, so the agent is not offered any.
	doc := mustWrite(t, s, KindDoc, "notes.md", "one\ntwo\n")
	if _, err := s.Comment(doc.ID, Comment{LineStart: 1, LineEnd: 1, Body: "say more"}); err != nil {
		t.Fatal(err)
	}
	pending, err := s.Undelivered(context.Background())
	if err != nil || len(pending) != 1 || pending[0].Meta.ID != doc.ID {
		t.Fatalf("Undelivered = %+v, %v; want the document's comment only", pending, err)
	}
}

func TestStoreCommentsFileIsReadTolerantlyAndRefusesDamage(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	doc := mustWrite(t, s, KindDoc, "notes.md", "one\ntwo\n")
	first, err := s.Comment(doc.ID, Comment{LineStart: 1, LineEnd: 1, Body: "first"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Comment(doc.ID, Comment{LineStart: 2, LineEnd: 2, Body: "second"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir(), doc.ID, "comments.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A blank line between the records is skipped, like the one a trailing
	// newline could leave.
	if err := os.WriteFile(path, append([]byte("\n"), raw...), 0o600); err != nil {
		t.Fatal(err)
	}
	if all, err := s.Comments(doc.ID); err != nil || len(all) != 2 || all[0].ID != first.ID || all[1].ID != second.ID {
		t.Fatalf("Comments with a blank line = %+v, %v; want both comments", all, err)
	}

	// A damaged comments file is reported, and no caller writes over it.
	damaged := append([]byte("{not json}\n"), raw...)
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Comments(doc.ID); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Comments of a damaged file = %v, want a read error", err)
	}
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"adding a comment", func() error {
			_, err := s.Comment(doc.ID, Comment{LineStart: 1, LineEnd: 1, Body: "third"})
			return err
		}},
		{"editing a comment", func() error { body := "changed"; return s.UpdateComment(doc.ID, first.ID, &body, nil) }},
		{"deleting a comment", func() error { return s.DeleteComment(doc.ID, first.ID) }},
		{"the comments the agent has not seen", func() error { _, err := s.Open(doc.ID); return err }},
		{"marking comments delivered", func() error { return s.MarkDelivered(doc.ID, []string{first.ID}) }},
		{"collecting what the agent is owed", func() error { _, err := s.Undelivered(context.Background()); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); err == nil || errors.Is(err, ErrNotFound) {
				t.Fatalf("%s over a damaged file = %v, want a read error", tc.name, err)
			}
		})
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, damaged) {
		t.Errorf("the damaged comments file was rewritten: %q, %v", after, err)
	}

	t.Run("a comments path that is not a file", func(t *testing.T) {
		other := mustWrite(t, s, KindDoc, "broken.md", "one\n")
		if err := os.Mkdir(filepath.Join(s.Dir(), other.ID, "comments.jsonl"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Comments(other.ID); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("Comments of a directory = %v, want a read error", err)
		}
	})
	t.Run("a comments file over the size the store reads", func(t *testing.T) {
		big := mustWrite(t, s, KindDoc, "huge.md", "one\n")
		if err := os.WriteFile(filepath.Join(s.Dir(), big.ID, "comments.jsonl"),
			bytes.Repeat([]byte("\n"), maxCommentsFileBytes+1), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Comments(big.ID); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("Comments of an oversized file = %v, want a read error", err)
		}
	})
}

// An artifact whose meta file cannot be trusted is refused by Get and left
// out by List, so one broken directory never hides the others.
func TestStoreReportsAMetaFileItCannotTrust(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		damage func(t *testing.T, dir string)
		gone   bool
	}{
		{"that is not JSON", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "meta.json"), "{oops")
		}, false},
		{"that names another artifact", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "meta.json"), `{"id":"ffffffffffffffffffff","name":"x.md","kind":"doc"}`)
		}, false},
		{"that is missing", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "meta.json")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"that is not a file", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "meta.json")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "meta.json"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"over the size the store reads", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "meta.json"), strings.Repeat(" ", maxMetaBytes+1))
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t, "a")
			m := mustWrite(t, s, KindDoc, "notes.md", "one\n")
			tc.damage(t, filepath.Join(s.Dir(), m.ID))
			_, err := s.Get(m.ID)
			if err == nil {
				t.Fatalf("Get read a meta file %s", tc.name)
			}
			if errors.Is(err, ErrNotFound) != tc.gone {
				t.Fatalf("Get = %v, want ErrNotFound %v", err, tc.gone)
			}
			if list, lerr := s.List(context.Background()); lerr != nil || len(list) != 0 {
				t.Fatalf("List = %+v, %v; want the broken artifact left out", list, lerr)
			}
		})
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A revision that cannot be stored is reported and leaves the artifact on the
// revision it had, with no temporary file lying around.
func TestStoreReportsARevisionItCannotWrite(t *testing.T) {
	t.Parallel()
	t.Run("the latest revision is gone", func(t *testing.T) {
		s := newTestStore(t, "a")
		m := mustWrite(t, s, KindPlan, "plan.md", "v1")
		if err := os.Remove(filepath.Join(s.Dir(), m.ID, "revisions", "1.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write(KindPlan, "plan.md", "v2"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Write over a missing revision = %v, want ErrNotFound", err)
		}
		if _, err := s.Revise(m.ID, "v2"); !errors.Is(err, ErrNotFound) {
			t.Errorf("Revise over a missing revision = %v, want ErrNotFound", err)
		}
		if got, err := s.Get(m.ID); err != nil || got.Revision != 1 {
			t.Fatalf("artifact after the failed writes = %+v, %v; want revision 1", got, err)
		}
	})
	t.Run("the next revision file cannot be replaced", func(t *testing.T) {
		s := newTestStore(t, "a")
		m := mustWrite(t, s, KindDoc, "notes.md", "v1")
		if err := os.Mkdir(filepath.Join(s.Dir(), m.ID, "revisions", "2.md"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Revise(m.ID, "v2"); err == nil || !strings.Contains(err.Error(), "2.md") {
			t.Fatalf("Revise = %v, want a refusal naming 2.md", err)
		}
		noTempFiles(t, filepath.Join(s.Dir(), m.ID))
		if got, err := s.Get(m.ID); err != nil || got.Revision != 1 {
			t.Fatalf("artifact after the failed revision = %+v, %v; want revision 1", got, err)
		}
		if text, err := s.Content(m.ID); err != nil || text != "v1" {
			t.Fatalf("content after the failed revision = %q, %v; want v1", text, err)
		}
	})
	t.Run("content.md cannot be replaced", func(t *testing.T) {
		s := newTestStore(t, "a")
		m := mustWrite(t, s, KindDoc, "notes.md", "v1")
		content := filepath.Join(s.Dir(), m.ID, "content.md")
		if err := os.Remove(content); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(content, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Revise(m.ID, "v2"); err == nil || !strings.Contains(err.Error(), "content.md") {
			t.Fatalf("Revise = %v, want a refusal naming content.md", err)
		}
		noTempFiles(t, filepath.Join(s.Dir(), m.ID))
		if got, err := s.Get(m.ID); err != nil || got.Revision != 1 {
			t.Fatalf("artifact after the failed revision = %+v, %v; want revision 1", got, err)
		}
	})
}

// A comment keeps the revision it was written on: moved to a newer revision
// the agent is told which text the quoted line came from.
func TestCommentsCarryTheRevisionTheyWereWrittenOn(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	m := mustWrite(t, s, KindDoc, "notes.md", "one\ntwo\nthree\n")
	if _, err := s.Comment(m.ID, Comment{LineStart: 2, LineEnd: 2, Body: "say why"}); err != nil {
		t.Fatal(err)
	}
	second := mustWrite(t, s, KindDoc, "notes.md", "one\ntwo\n")
	if second.Revision != 2 {
		t.Fatalf("second write = revision %d, want 2", second.Revision)
	}
	block, n, err := s.TakeContextBlock(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("TakeContextBlock = %d comments, %v; want the one comment", n, err)
	}
	for _, want := range []string{`Comments on doc "notes.md" (revision 2):`, "line 2 of revision 1", "say why"} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}
}

func TestStoreCountsLinesAsAnEditorNumbersThem(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "a")
	for i, tc := range []struct {
		content string
		lines   int
	}{{"", 0}, {"one", 1}, {"one\n", 1}, {"one\ntwo\n", 2}} {
		m := mustWrite(t, s, KindDoc, fmt.Sprintf("doc%d.md", i), tc.content)
		got, err := s.Get(m.ID)
		if err != nil || got.Lines != tc.lines || got.Size != int64(len(tc.content)) {
			t.Errorf("%q: lines %d, size %d, %v; want %d lines", tc.content, got.Lines, got.Size, err, tc.lines)
		}
	}
}

func TestStoreLimitsRevisionsAndCommentsPerArtifact(t *testing.T) {
	t.Parallel()
	t.Run("revisions", func(t *testing.T) {
		s := newTestStore(t, "a")
		for i := 1; i <= MaxRevisions; i++ {
			m, err := s.Write(KindPlan, "plan.md", fmt.Sprintf("revision %d\n", i))
			if err != nil || m.Revision != i {
				t.Fatalf("revision %d: %+v, %v", i, m, err)
			}
		}
		if _, err := s.Write(KindPlan, "plan.md", "one too many"); err == nil || !strings.Contains(err.Error(), fmt.Sprint(MaxRevisions)) {
			t.Fatalf("the write after the last revision = %v, want a refusal naming the limit", err)
		}
		// Writing the latest revision again still adds nothing, so it is
		// accepted at the limit.
		if m, err := s.Write(KindPlan, "plan.md", fmt.Sprintf("revision %d\n", MaxRevisions)); err != nil || m.Revision != MaxRevisions {
			t.Fatalf("rewriting the latest revision = %+v, %v", m, err)
		}
	})
	t.Run("comments", func(t *testing.T) {
		s := newTestStore(t, "a")
		m := mustWrite(t, s, KindDoc, "notes.md", "one\n")
		for i := range MaxComments {
			if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: fmt.Sprintf("comment %d", i)}); err != nil {
				t.Fatalf("comment %d: %v", i+1, err)
			}
		}
		if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "one too many"}); err == nil || !strings.Contains(err.Error(), fmt.Sprint(MaxComments)) {
			t.Fatalf("the comment after the last one = %v, want a refusal naming the limit", err)
		}
		if all, err := s.Comments(m.ID); err != nil || len(all) != MaxComments {
			t.Fatalf("stored comments = %d, %v; want %d", len(all), err, MaxComments)
		}
	})
}

// A store the process cannot write to refuses the work and says so; nothing
// is reported as saved or delivered. Root ignores the mode, and then there is
// nothing to see.
func TestStoreReportsThatItCannotWrite(t *testing.T) {
	t.Parallel()
	t.Run("a new artifact", func(t *testing.T) {
		s := newTestStore(t, "a")
		if err := os.MkdirAll(s.Dir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(s.Dir(), 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(s.Dir(), 0o700) })
		_, err := s.Write(KindDoc, "notes.md", "one\n")
		if err == nil && os.Geteuid() != 0 {
			t.Fatal("Write stored an artifact in a directory it cannot write in")
		}
		if err != nil && !strings.Contains(err.Error(), "create artifact") {
			t.Errorf("Write = %v, want the error that says the artifact could not be created", err)
		}
	})
	t.Run("comments that cannot be marked delivered", func(t *testing.T) {
		s := newTestStore(t, "a")
		m := mustWrite(t, s, KindDoc, "notes.md", "one\ntwo\n")
		if _, err := s.Comment(m.ID, Comment{LineStart: 1, LineEnd: 1, Body: "say more"}); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(s.Dir(), m.ID)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		block, n, err := s.TakeContextBlock(context.Background())
		if err == nil && os.Geteuid() != 0 {
			t.Fatalf("TakeContextBlock reported %d comments it could not mark delivered: %q", n, block)
		}
		if err != nil {
			if block != "" || n != 0 {
				t.Errorf("a failed delivery returned %q, %d; want nothing taken", block, n)
			}
			if open, oerr := s.Open(m.ID); oerr != nil || len(open) != 1 {
				t.Errorf("after a failed delivery the open comments = %+v, %v; want the comment still waiting", open, oerr)
			}
		}
	})
}
