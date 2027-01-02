package memory

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func saveMessages(t *testing.T, s *SessionStore, in SaveSessionInput, history ...llm.Message) SaveResult {
	t.Helper()
	in.CWD, in.WorktreeRoot, in.History = cmp.Or(in.CWD, "/w"), cmp.Or(in.WorktreeRoot, "/w"), history
	res, err := s.Save(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func countRows(t *testing.T, s *SessionStore, query string, args ...any) int {
	t.Helper()
	db, err := s.dbProv.DB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSessionNameOutlivesLaterSaves(t *testing.T) {
	s := newInternalSessionStore(t)
	ctx := context.Background()
	hello := llm.Message{Role: llm.RoleUser, Content: "hello"}
	res := saveMessages(t, s, SaveSessionInput{ID: "a"}, hello)
	saveMessages(t, s, SaveSessionInput{ID: "b", Name: "from\n the start"}, hello)

	if err := s.Rename(ctx, "/w", "a", "  the login \n bug "); err != nil {
		t.Fatal(err)
	}
	saveMessages(t, s, SaveSessionInput{ID: "a", Revision: res.Revision, Name: "ignored"}, hello, llm.Message{Role: llm.RoleAssistant, Content: "hi"})

	got := map[string]string{}
	list, err := s.ListByCWD(ctx, "/w", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range list {
		got[x.ID] = x.Title
	}
	if got["a"] != "the login bug" || got["b"] != "from the start" {
		t.Errorf("titles = %q", got)
	}
	loaded, err := s.Resume(ctx, "/w", "THE LOGIN BUG", agent.PrefixOptions{})
	if err != nil || loaded.Session.Summary.ID != "a" || loaded.Session.Summary.Title != "the login bug" {
		t.Errorf("resume by name = %+v, %v", loaded.Session.Summary, err)
	}

	for name, err := range map[string]error{
		"an empty name":            s.Rename(ctx, "/w", "a", " \n "),
		"a session that is not":    s.Rename(ctx, "/w", "nope", "x"),
		"a session of another dir": s.Rename(ctx, "/other", "a", "x"),
	} {
		if err == nil {
			t.Errorf("renaming with %s did not fail", name)
		}
	}
	if err := s.Rename(ctx, "/w", "b", "The Login Bug"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Find(ctx, "/w", "THE LOGIN BUG"); !errors.Is(err, ErrAmbiguousSessionPrefix) {
		t.Errorf("two sessions of one name: %v", err)
	}
}

func TestSessionTitleIsWhatTheUserTyped(t *testing.T) {
	s := newInternalSessionStore(t)
	note := "<worktree_update>\nThe user applied changes.\n</worktree_update>"
	saveMessages(t, s, SaveSessionInput{ID: "a"},
		llm.Message{Role: llm.RoleUser, Content: note + "\nrun the tests"}, llm.Message{Role: llm.RoleAssistant, Content: "ok"})
	list, err := s.ListByCWD(context.Background(), "/w", 10)
	if err != nil || len(list) != 1 || list[0].Title != "run the tests" {
		t.Errorf("sessions = %+v, %v", list, err)
	}
}

func TestRemoveLeavesNothingOfTheSession(t *testing.T) {
	s := newInternalSessionStore(t)
	ctx := context.Background()
	secretWord := llm.Message{Role: llm.RoleUser, Content: "aardvark"}
	saveMessages(t, s, SaveSessionInput{ID: "gone"}, secretWord)
	saveMessages(t, s, SaveSessionInput{ID: "stays"}, secretWord)
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"gone", "stays"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES (?, ?, 'x', '');`, "e-"+id, id); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.Remove(ctx, "/other", "gone"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("removing from another directory: %v", err)
	}
	if err := s.Remove(ctx, "/w", "gone"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"session_messages", "mem_episodes"} {
		if n := countRows(t, s, `SELECT count(*) FROM `+table+` WHERE session_id = 'gone';`); n != 0 {
			t.Errorf("%s keeps %d rows of the removed session", table, n)
		}
		if n := countRows(t, s, `SELECT count(*) FROM `+table+` WHERE session_id = 'stays';`); n != 1 {
			t.Errorf("%s has %d rows of the other session, want 1", table, n)
		}
	}
	if n := countRows(t, s, `SELECT count(*) FROM session_messages_fts WHERE session_messages_fts MATCH 'aardvark';`); n != 1 {
		t.Errorf("the search index finds %d messages, want that of the other session only", n)
	}

	// A process that still has it open saves it whole again.
	saveMessages(t, s, SaveSessionInput{ID: "gone", Revision: 1}, secretWord, llm.Message{Role: llm.RoleAssistant, Content: "still here"})
	if back, err := s.Resume(ctx, "/w", "gone", agent.PrefixOptions{}); err != nil || len(back.Session.History) != 2 {
		t.Errorf("the session saved again has %d messages, %v", len(back.Session.History), err)
	}
}

func TestDeleteKeepsWhatAnotherProcessSaved(t *testing.T) {
	s := newInternalSessionStore(t)
	ctx := context.Background()
	hello := llm.Message{Role: llm.RoleUser, Content: "hello"}
	first := saveMessages(t, s, SaveSessionInput{ID: "a"}, hello)
	second := saveMessages(t, s, SaveSessionInput{ID: "a", Revision: first.Revision}, hello, hello)
	for _, revision := range []int64{0, first.Revision} {
		if err := s.Delete(ctx, "/w", "a", revision); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Find(ctx, "/w", "a"); err != nil || got.MessageCount != 2 {
			t.Fatalf("deleting revision %d of a session at %d left %+v, %v", revision, second.Revision, got, err)
		}
	}
	if err := s.Delete(ctx, "/w", "a", second.Revision); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM session_messages;`); n != 0 {
		t.Errorf("%d messages remain", n)
	}
}

func TestSearchSessions(t *testing.T) {
	s := newInternalSessionStore(t)
	ctx := context.Background()
	saveMessages(t, s, SaveSessionInput{ID: "retry"},
		llm.Message{Role: llm.RoleUser, Content: "why does the upload fail?"},
		llm.Message{Role: llm.RoleAssistant, Content: "The client gives up early.\nThe retry budget in upload_client.go is spent after 3 tries."},
		llm.Message{Role: llm.RoleTool, ToolCallID: "1", Content: "zebra 斑马 only in a tool result"})
	saveMessages(t, s, SaveSessionInput{ID: "viet"}, llm.Message{Role: llm.RoleUser, Content: "sửa lỗi đăng nhập"})
	saveMessages(t, s, SaveSessionInput{ID: "chinese"}, llm.Message{Role: llm.RoleUser, Content: "修复登录页面的错误"})
	saveMessages(t, s, SaveSessionInput{ID: "named", Name: "payment 100% work"}, llm.Message{Role: llm.RoleUser, Content: "go on"})
	if _, err := s.Save(ctx, SaveSessionInput{ID: "elsewhere", CWD: "/other", WorktreeRoot: "/other", History: []llm.Message{{Role: llm.RoleUser, Content: "retry budget"}}}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query, excerpt string
		want           []string
	}{
		{query: "retry budget", want: []string{"retry"}, excerpt: "…gives up early. The retry budget in upload_client.go"},
		{query: "BUDG", want: []string{"retry"}, excerpt: "budget"},
		{query: "retry nothing", want: nil},
		{query: "upload client.go", want: []string{"retry"}, excerpt: "upload_client.go"},
		{query: "zebra", want: nil},
		{query: "斑马", want: nil},
		{query: "dang nhap", want: []string{"viet"}, excerpt: "sửa lỗi đăng nhập"},
		{query: "Đăng nhập", want: []string{"viet"}, excerpt: "sửa lỗi đăng nhập"},
		{query: "登录", want: []string{"chinese"}, excerpt: "修复登录页面的错误"},
		{query: "payment", want: []string{"named"}},
		{query: "100%", want: []string{"named"}},
		{query: `" OR retry*) --`, want: nil},
		{query: "--", want: nil},
		{query: "  ", want: nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			found, err := s.Search(ctx, "/w", tc.query, 10)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, m := range found {
				ids = append(ids, m.ID)
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("found %q, want %q", ids, tc.want)
			}
			if len(found) > 0 && !strings.Contains(found[0].Excerpt, tc.excerpt) {
				t.Errorf("excerpt = %q, want it to show %q", found[0].Excerpt, tc.excerpt)
			}
		})
	}
	if found, err := s.Search(ctx, "/w", "o", 1); err != nil || len(found) > 1 {
		t.Errorf("a limit of 1 gave %d sessions, %v", len(found), err)
	}
}

func TestExcerptIsShortAndCutAtRunes(t *testing.T) {
	long := strings.Repeat("ấ ", 200) + "İstanbul needle" + strings.Repeat(" ộ", 200)
	got := excerptAround(long, []string{"NEEDLE"})
	if !strings.Contains(got, "needle") || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") {
		t.Errorf("excerpt = %q", got)
	}
	if n := len([]rune(got)); n > excerptRunes+2 {
		t.Errorf("excerpt has %d runes", n)
	}
}

// Sessions saved before the search table existed are found, and damaged
// or orphaned messages do not keep the database from opening.
func TestSearchIndexesOlderSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	old := slices.DeleteFunc(Migrations(), func(m sqlite.Migration) bool { return m.Version >= 10 })
	ctx := context.Background()
	before := sqlite.NewLazy(path, old)
	db, err := before.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, db,
		`INSERT INTO sessions (id, cwd, worktree_root, title, prefix_json, tool_specs_sha256, message_count, revision, created_at, updated_at)
			VALUES ('old', '/w', '/w', 'an old one', '{}', '', 3, 4, '', ''), ('broken', '/w', '/w', 'broken', '{}', '', 1, 1, '', '');`,
		`INSERT INTO session_messages (session_id, seq, message_json, created_at) VALUES
			('old', 1, '{"role":"assistant","content":"an ocelot"}', ''),
			('old', 0, '{"role":"user","content":"which cat?"}', ''),
			('old', 2, '{"role":"tool","content":"a lynx"}', ''),
			('broken', 0, 'not json', ''),
			('nowhere', 0, '{"role":"user","content":"left behind"}', '');`)
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}

	after := sqlite.NewLazy(path, Migrations())
	t.Cleanup(func() { _ = after.Close() })
	s := NewSessionStore(after)
	found, err := s.Search(ctx, "/w", "ocelot", 10)
	if err != nil || len(found) != 1 || found[0].Title != "an old one" {
		t.Fatalf("found %+v, %v", found, err)
	}
	if found, err = s.Search(ctx, "/w", "lynx", 10); err != nil || len(found) != 0 {
		t.Errorf("a tool result was found: %+v, %v", found, err)
	}
	res, err := s.Resume(ctx, "/w", "old", agent.PrefixOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, m := range res.Session.History {
		said = append(said, m.Content)
	}
	if !slices.Equal(said, []string{"which cat?", "an ocelot", "a lynx"}) || res.Session.Revision != 4 {
		t.Errorf("the old session holds %q at revision %d", said, res.Session.Revision)
	}
}

func execAll(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), "PRAGMA foreign_keys = OFF;"); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stmts {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSessionNamesThatResumeCannotFindAreRefused(t *testing.T) {
	s := newInternalSessionStore(t)
	ctx := context.Background()
	saveMessages(t, s, SaveSessionInput{ID: "a", Name: "kept"}, llm.Message{Role: llm.RoleUser, Content: "hello"})
	for _, name := range []string{
		"", " \n ", "1", " 2 ", "0", "-1", "+1", "007", "1000", "latest", "LATEST", " Latest\t",
		"delete", "Delete old logs", "search", "SEARCH  the bug",
	} {
		if err := s.Rename(ctx, "/w", "a", name); err == nil {
			t.Errorf("the name %q was accepted", name)
		}
	}
	if got, err := s.Find(ctx, "/w", "a"); err != nil || got.Name != "kept" {
		t.Errorf("after refused names the session is %+v, %v", got, err)
	}
	for _, name := range []string{"1 more", "v2", "1.5", "latest fix", "deleted files", "research", "fork: 1", "１"} {
		if err := s.Rename(ctx, "/w", "a", name); err != nil {
			t.Errorf("the name %q: %v", name, err)
		}
		if got, err := s.Find(ctx, "/w", name); err != nil || got.ID != "a" {
			t.Errorf("resume %q found %+v, %v", name, got, err)
		}
	}
}

// A conversation that was begun in another folder of the repository is not gone.
func TestASessionOfAnotherFolderIsNamedWithIt(t *testing.T) {
	s := newInternalSessionStore(t)
	hello := llm.Message{Role: llm.RoleUser, Content: "hello"}
	saveMessages(t, s, SaveSessionInput{ID: "abc-1", Name: "Giỏ hàng", CWD: "/w/thư mục", WorktreeRoot: "/w"}, hello)
	saveMessages(t, s, SaveSessionInput{ID: "def-2", Name: "in a copy", CWD: "/copies/one", WorktreeRoot: "/copies/one"}, hello)
	for selector, want := range map[string]string{
		"Giỏ hàng": `"Giỏ hàng" is a session of /w/thư mục: open kode there`, "giỏ hàng": "is a session of /w/thư mục", "abc": "is a session of /w/thư mục",
		"in a copy": `no session of this directory is called "in a copy"`, "abd": "no session of this directory",
	} {
		if _, err := s.Find(t.Context(), "/w/khác", selector); !errors.Is(err, ErrSessionNotFound) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", selector, err, want)
		}
	}
}

func TestSessionIsFoundByItsName(t *testing.T) {
	s := newInternalSessionStore(t)
	long := strings.Repeat("đăng nhập ", 20)
	for _, x := range []struct{ id, name string }{
		{"aaa", "Foo"}, {"bbb", "foo"}, {"ccc", "Twin"}, {"ddd", "Twin"}, {"eee", "twin"},
		{"fff", long}, {"ggg", "aaa"}, {"hhh", "Solo"},
	} {
		saveMessages(t, s, SaveSessionInput{ID: x.id, Name: x.name}, llm.Message{Role: llm.RoleUser, Content: "hello"})
	}
	for _, tc := range []struct {
		selector, want string
		err            error
	}{
		{selector: "Foo", want: "aaa"},
		{selector: "  foo ", want: "bbb"},
		{selector: "FOO", err: ErrAmbiguousSessionPrefix},
		{selector: "Twin", err: ErrAmbiguousSessionPrefix},
		{selector: "twin", want: "eee"},
		{selector: "solo", want: "hhh"},
		{selector: long, want: "fff"},
		{selector: SessionName(long), want: "fff"},
		{selector: "aaa", want: "aaa"}, // an id wins over a name
		{selector: "fo", err: ErrSessionNotFound},
	} {
		got, err := s.Find(context.Background(), "/w", tc.selector)
		if got.ID != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%q found %q, %v; want %q, %v", tc.selector, got.ID, err, tc.want, tc.err)
		}
	}
}

func TestRemoveLeavesNoTextInTheDatabaseFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	lazy := sqlite.NewLazy(path, Migrations())
	t.Cleanup(func() { _ = lazy.Close() })
	s := NewSessionStore(lazy)
	ctx := context.Background()
	said := func(role llm.Role, text string) llm.Message { return llm.Message{Role: role, Content: text} }
	saveMessages(t, s, SaveSessionInput{ID: "stays"}, said(llm.RoleUser, "keepsake"))

	// The first history is replaced by a shorter one, as a compaction does, so
	// some of the text was freed long before the session is removed.
	long := strings.Repeat("filler ", 2000)
	first := saveMessages(t, s, SaveSessionInput{ID: "gone", Name: "qqname"},
		said(llm.RoleUser, "qqtitle "+long), said(llm.RoleAssistant, long+" qqcompacted"))
	saveMessages(t, s, SaveSessionInput{ID: "gone", Revision: first.Revision},
		said(llm.RoleUser, "qqtitle qqmessage"), said(llm.RoleAssistant, "qqanswer"), said(llm.RoleTool, "qqoutput"))
	db, err := lazy.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, db, "PRAGMA foreign_keys = ON;",
		`INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES ('e', 'gone', 'qqsummary', '');`,
		`INSERT INTO mem_sync_outbox (job_id, op, payload_json, created_at) VALUES
			('j', 'add_episode', '{"message":"qqqueued","session_id":"gone"}', ''),
			('k', 'add_episode', '{"message":"otherqueued","session_id":"stays"}', '');`)
	if err := s.Remove(ctx, "/w", "gone"); err != nil {
		t.Fatal(err)
	}

	var raw []byte
	for _, file := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(file)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		raw = append(raw, bytes.ToLower(data)...)
	}
	for _, word := range []string{"qqname", "qqtitle", "qqcompacted", "qqmessage", "qqanswer", "qqoutput", "qqsummary", "qqqueued"} {
		if bytes.Contains(raw, []byte(word)) {
			t.Errorf("the database files still hold %q", word)
		}
	}
	for _, word := range []string{"keepsake", "otherqueued"} {
		if !bytes.Contains(raw, []byte(word)) {
			t.Errorf("the database files lost %q of another session", word)
		}
	}
	if found, err := s.Search(ctx, "/w", "keepsake", 10); err != nil || len(found) != 1 {
		t.Errorf("the other session is found as %+v, %v", found, err)
	}
}

// Another process reading the database keeps it from being rewritten. The
// session is removed all the same.
func TestRemoveWhileTheDatabaseIsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	mine, other := sqlite.NewLazy(path, Migrations()), sqlite.NewLazy(path, Migrations())
	t.Cleanup(func() { _, _ = mine.Close(), other.Close() })
	s := NewSessionStore(mine)
	ctx := context.Background()
	saveMessages(t, s, SaveSessionInput{ID: "gone"}, llm.Message{Role: llm.RoleUser, Content: "hello"})
	db, err := other.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions;`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("no session to read", rows.Err())
	}
	if err := s.Remove(ctx, "/w", "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Find(ctx, "/w", "gone"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("the session is still there: %v", err)
	}
}

// Names are found as people type them: in any letters and without accents.
func TestSessionNamesAreFoundHoweverTheyAreTyped(t *testing.T) {
	t.Parallel()
	s := newInternalSessionStore(t)
	names := map[string]string{"01a29c98-0b56-7000-86be-d5c02f1f635e": "Đà Nẵng", "01a29c98-9b56-7000-8e90-6a22a25224e9": "Báo cáo quý"}
	for id, name := range names {
		saveMessages(t, s, SaveSessionInput{ID: id, Name: name}, llm.Message{Role: llm.RoleUser, Content: "hi"})
	}
	for typed, want := range map[string]string{"đà nẵng": "Đà Nẵng", "ĐÀ NẴNG": "Đà Nẵng", "da nang": "Đà Nẵng", "bao cao quy": "Báo cáo quý"} {
		if got, err := s.Find(t.Context(), "/w", typed); err != nil || names[got.ID] != want {
			t.Errorf("/resume %s: %q, %v; want %s", typed, names[got.ID], err, want)
		}
	}
	for query, want := range map[string]int{"bao cao": 1, "BÁO CÁO": 1, "nang": 1, "quy bao": 1, "bao gia": 0} {
		if got, err := s.Search(t.Context(), "/w", query, 5); err != nil || len(got) != want {
			t.Errorf("/resume search %s: %d sessions, %v; want %d", query, len(got), err, want)
		}
	}
	if title := SessionName(strings.Repeat("a", 94) + "\U0001F468\u200d\U0001F469\u200d\U0001F467 x"); strings.Contains(title, "\u200d") || !strings.HasSuffix(title, "a...") {
		t.Errorf("the title ends inside a picture: %q", title[90:])
	}
}
