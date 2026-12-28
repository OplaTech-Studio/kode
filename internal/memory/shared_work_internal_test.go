package memory

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func newSharedWorkStore(t *testing.T) (*SharedWork, *SessionStore, *sql.DB) {
	t.Helper()
	db := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), Migrations())
	t.Cleanup(func() { _ = db.Close() })
	sqlDB, err := db.DB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return NewSharedWork(db), NewSessionStore(db), sqlDB
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func countWork(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestSharedWorkSeenApplyAndForget(t *testing.T) {
	w, sessions, db := newSharedWorkStore(t)
	ctx := t.Context()
	if seq, err := w.WorkSeen(ctx, "source-a"); err != nil || seq != 0 {
		t.Fatalf("WorkSeen new source = %d, %v", seq, err)
	}
	if n := countWork(t, db, `SELECT count(*) FROM shared_work_seen WHERE source = 'source-a' AND seq = 0;`); n != 1 {
		t.Fatalf("seen row count = %d", n)
	}
	if seq, err := w.WorkSeen(ctx, "source-b"); err != nil || seq != 0 {
		t.Fatalf("WorkSeen other source = %d, %v", seq, err)
	}
	if err := w.ApplyWork(ctx, 7, nil); err != nil {
		t.Fatal(err)
	}
	if seq, err := w.WorkSeen(ctx, "source-b"); err != nil || seq != 7 {
		t.Fatalf("WorkSeen = %d, %v, want 7", seq, err)
	}

	updated := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	own := saveMessages(t, sessions, SaveSessionInput{ID: "own-session"}, llm.Message{Role: llm.RoleUser, Content: "hello"})
	items := []WorkItem{
		{Kind: WorkSession, ID: "remote-session", Title: "Remote Title",
			Meta:    WorkMeta{Machine: "laptop", Folder: "/there", Messages: 3, CreatedAt: updated.Add(-time.Hour)},
			Content: "dropped for sessions", UpdatedAt: updated},
		{Kind: WorkSummary, ID: "remote-summary", Title: "Summary", Meta: WorkMeta{Machine: "desktop"},
			Content: "summary text", UpdatedAt: updated},
		{Kind: WorkSession, ID: own.ID, Title: "own news must not overwrite", UpdatedAt: updated},
	}
	if err := w.ApplyWork(ctx, 9, items); err != nil {
		t.Fatal(err)
	}
	var title, meta, content string
	if err := db.QueryRowContext(ctx, `SELECT title, meta_json, content FROM shared_work WHERE kind = 'session' AND id = 'remote-session';`).Scan(&title, &meta, &content); err != nil {
		t.Fatal(err)
	}
	if title != "Remote Title" || content != "" || !strings.Contains(meta, `"machine":"laptop"`) || !strings.Contains(meta, `"messages":3`) {
		t.Errorf("stored session = %q, %q, %q", title, meta, content)
	}
	if content := countWork(t, db, `SELECT count(*) FROM shared_work WHERE kind = 'summary' AND id = 'remote-summary' AND content = 'summary text';`); content != 1 {
		t.Errorf("summary content rows = %d", content)
	}
	if n := countWork(t, db, `SELECT count(*) FROM shared_work WHERE kind = 'session' AND id = ?;`, own.ID); n != 0 {
		t.Errorf("news about an own session was stored: %d rows", n)
	}

	// A deleted foreign item forgets its row.
	if err := w.ApplyWork(ctx, 10, []WorkItem{{Kind: WorkSummary, ID: "remote-summary", Deleted: true}}); err != nil {
		t.Fatal(err)
	}
	if n := countWork(t, db, `SELECT count(*) FROM shared_work WHERE kind = 'summary' AND id = 'remote-summary';`); n != 0 {
		t.Errorf("deleted foreign summary remains: %d rows", n)
	}

	// A deleted own summary clears its episodes and its sent row.
	mustExec(t, db, `INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES ('ep-own', ?, 'old', ?);`, own.ID, FormatStoredTime(updated))
	if err := w.WorkSent(ctx, WorkItem{Kind: WorkSummary, ID: own.ID, Stamp: "ep-own"}); err != nil {
		t.Fatal(err)
	}
	if err := w.ApplyWork(ctx, 11, []WorkItem{{Kind: WorkSummary, ID: own.ID, Deleted: true}}); err != nil {
		t.Fatal(err)
	}
	if n := countWork(t, db, `SELECT count(*) FROM mem_episodes WHERE session_id = ?;`, own.ID); n != 0 {
		t.Errorf("own deleted summary left %d episodes", n)
	}
	if n := countWork(t, db, `SELECT count(*) FROM shared_work WHERE kind = 'summary' AND id = ?;`, own.ID); n != 0 {
		t.Errorf("own deleted summary left %d work rows", n)
	}

	// A newer copy of a foreign item replaces the old one.
	updated = updated.Add(time.Hour)
	items[0].Title, items[0].UpdatedAt = "Newer Title", updated
	if err := w.ApplyWork(ctx, 12, items[:1]); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT title FROM shared_work WHERE kind = 'session' AND id = 'remote-session';`).Scan(&title); err != nil || title != "Newer Title" {
		t.Errorf("updated title = %q, %v", title, err)
	}
}

func TestSharedWorkSentAndDeletedWork(t *testing.T) {
	w, sessions, db := newSharedWorkStore(t)
	ctx := t.Context()
	saveMessages(t, sessions, SaveSessionInput{ID: "kept-session"}, llm.Message{Role: llm.RoleUser, Content: "hi"})

	if err := w.WorkSent(ctx, WorkItem{Kind: WorkPlan, ID: "plan-1", Stamp: "v1"}); err != nil {
		t.Fatal(err)
	}
	sent, err := w.SentWork(ctx, WorkPlan)
	if err != nil || len(sent) != 1 || sent["plan-1"] != "v1" {
		t.Fatalf("SentWork = %v, %v", sent, err)
	}
	if err := w.WorkSent(ctx, WorkItem{Kind: WorkPlan, ID: "plan-1", Stamp: "v2"}); err != nil {
		t.Fatal(err)
	}
	if sent, _ = w.SentWork(ctx, WorkPlan); sent["plan-1"] != "v2" {
		t.Errorf("stamp was not updated: %v", sent)
	}
	for _, id := range []string{"plan-1"} {
		if err := w.WorkGone(ctx, WorkPlan, id); err != nil {
			t.Fatal(err)
		}
	}
	if sent, _ = w.SentWork(ctx, WorkPlan); len(sent) != 0 {
		t.Errorf("gone plan is still sent: %v", sent)
	}

	for _, it := range []WorkItem{
		{Kind: WorkSession, ID: "ghost-session", Stamp: "s"},
		{Kind: WorkSummary, ID: "ghost-summary", Stamp: "s"},
		{Kind: WorkPlan, ID: "own-plan", Stamp: "s"},
	} {
		if err := w.WorkSent(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := w.DeletedWork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, it := range deleted {
		got[it.Kind+":"+it.ID] = true
	}
	if !got["session:ghost-session"] || !got["summary:ghost-summary"] || got["plan:own-plan"] {
		t.Errorf("DeletedWork = %v", got)
	}
	if n := countWork(t, db, `SELECT count(*) FROM shared_work WHERE id = 'kept-session';`); n != 0 {
		t.Errorf("unexpected row: %d", n)
	}
}

func TestUnsentSummariesAndSessions(t *testing.T) {
	w, sessions, db := newSharedWorkStore(t)
	ctx := t.Context()
	now := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	w.nowFn = func() time.Time { return now }
	old := now.Add(-sessionShareAge - time.Hour)
	sessions.nowFn = func() time.Time { return old }
	saveMessages(t, sessions, SaveSessionInput{ID: "old-session", Name: "old"}, llm.Message{Role: llm.RoleUser, Content: "old"})
	at := now
	sessions.nowFn = func() time.Time { at = at.Add(time.Second); return at }
	saveMessages(t, sessions, SaveSessionInput{ID: "sess-a", Name: "KODE_API_KEY=fakevalue123-plan"}, llm.Message{Role: llm.RoleUser, Content: "hello"})
	if _, err := sessions.Save(ctx, SaveSessionInput{ID: "sess-b", CWD: "/w/sub", WorktreeRoot: "/w",
		History: []llm.Message{{Role: llm.RoleUser, Content: "subdir work"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Save(ctx, SaveSessionInput{ID: "sess-other", CWD: "/other", WorktreeRoot: "/other",
		History: []llm.Message{{Role: llm.RoleUser, Content: "elsewhere"}}}); err != nil {
		t.Fatal(err)
	}

	items, err := w.UnsentSessions(ctx, "/w")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != "sess-b" || items[1].ID != "sess-a" {
		t.Fatalf("UnsentSessions = %+v, want sess-b then sess-a", items)
	}
	if items[0].Kind != WorkSession || items[0].Meta.Messages != 1 || items[0].Stamp != "1:" {
		t.Errorf("session item = %+v", items[0])
	}
	if strings.Contains(items[1].Title, "fakevalue123") || !strings.Contains(items[1].Title, "[redacted]") {
		t.Errorf("session title was not scrubbed: %q", items[1].Title)
	}
	if err := w.WorkSent(ctx, items[1]); err != nil {
		t.Fatal(err)
	}
	items, err = w.UnsentSessions(ctx, "/w")
	if err != nil || len(items) != 1 || items[0].ID != "sess-b" {
		t.Fatalf("after WorkSent = %+v, %v", items, err)
	}

	mustExec(t, db, `INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES (?, ?, ?, ?);`,
		"ep-a", "sess-a", "KODE_API_KEY=fakevalue123 summary", FormatStoredTime(now))
	mustExec(t, db, `INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES (?, ?, ?, ?);`,
		"ep-b", "sess-b", "plain summary", FormatStoredTime(now.Add(time.Minute)))
	mustExec(t, db, `INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES (?, ?, ?, ?);`,
		"ep-empty", "", "ignored", FormatStoredTime(now))
	summaries, err := w.UnsentSummaries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 2 || summaries[0].ID != "sess-b" || summaries[1].ID != "sess-a" {
		t.Fatalf("UnsentSummaries = %+v", summaries)
	}
	if summaries[1].Meta.Session != "sess-a" || summaries[1].Stamp != "ep-a" || !summaries[1].UpdatedAt.Equal(now) {
		t.Errorf("summary item = %+v", summaries[1])
	}
	if strings.Contains(summaries[1].Content, "fakevalue123") || !strings.Contains(summaries[1].Content, "[redacted]") {
		t.Errorf("summary content was not scrubbed: %q", summaries[1].Content)
	}
	if err := w.WorkSent(ctx, WorkItem{Kind: WorkSummary, ID: "sess-a", Stamp: "ep-a"}); err != nil {
		t.Fatal(err)
	}
	summaries, err = w.UnsentSummaries(ctx)
	if err != nil || len(summaries) != 1 || summaries[0].ID != "sess-b" {
		t.Fatalf("after WorkSent summary = %+v, %v", summaries, err)
	}
}

func TestSessionContentPortableAndMissing(t *testing.T) {
	w, sessions, _ := newSharedWorkStore(t)
	ctx := t.Context()
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "open /project/root/a.go KODE_API_KEY=fakevalue123"},
		{Role: llm.RoleAssistant, Content: "done", ReasoningContent: "token=FAKEsecret999",
			Images: []llm.Image{{}}, State: &llm.ProviderState{Protocol: "anthropic", Model: "m", Data: []byte("sig")},
			ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read", Arguments: `{"path":"/project/root/a.go","token":"KODE_API_KEY=fakevalue123"}`}}},
	}
	if _, err := sessions.Save(ctx, SaveSessionInput{
		ID: "sess-export", CWD: "/w", WorktreeRoot: "/project/root", Name: "KODE_API_KEY=fakevalue123 plan",
		History: history, Todos: []ui.TodoItem{{ID: "1", Content: "edit KODE_API_KEY=fakevalue123", Status: ui.TodoPending}},
	}); err != nil {
		t.Fatal(err)
	}
	content, err := w.SessionContent(ctx, "sess-export")
	if err != nil {
		t.Fatalf("SessionContent: %v", err)
	}
	var got SharedSession
	if err := UnpackWork(content, &got); err != nil {
		t.Fatalf("UnpackWork: %v", err)
	}
	if got.Root != "/project/root" || strings.Contains(got.Name, "fakevalue123") || !strings.Contains(got.Name, "[redacted]") {
		t.Errorf("root/name = %q, %q", got.Root, got.Name)
	}
	if len(got.History) != 2 || len(got.Todos) != 1 {
		t.Fatalf("history/todos = %d/%d", len(got.History), len(got.Todos))
	}
	m := got.History[1]
	if strings.Contains(got.History[0].Content, "fakevalue123") || strings.Contains(m.Content+m.ReasoningContent, "FAKEsecret") {
		t.Errorf("secret left in messages: %+v", got.History)
	}
	if m.Images != nil || m.State != nil {
		t.Errorf("images/state were shared: %+v", m)
	}
	if len(m.ToolCalls) != 1 || strings.Contains(m.ToolCalls[0].Arguments, "fakevalue123") || !json.Valid([]byte(m.ToolCalls[0].Arguments)) {
		t.Errorf("tool call arguments = %+v", m.ToolCalls)
	}
	if strings.Contains(got.Todos[0].Content, "fakevalue123") {
		t.Errorf("todo still has secret: %+v", got.Todos)
	}
	if _, err := w.SessionContent(ctx, "missing-session"); err == nil || !strings.Contains(err.Error(), "find session") {
		t.Errorf("SessionContent missing = %v", err)
	}
}

func TestMapJSONStringsWalksJSONAndFallsBackOnBadText(t *testing.T) {
	raw := `{"a":"secret","b":[1,"secret",true,null],"n":12345678901234567890}`
	got := mapJSONStrings(raw, func(s string) string { return strings.ReplaceAll(s, "secret", "[redacted]") })
	if strings.Contains(got, "secret") || !strings.Contains(got, "[redacted]") {
		t.Errorf("mapped = %q", got)
	}
	if !strings.Contains(got, "12345678901234567890") {
		t.Errorf("large number changed: %q", got)
	}
	if got := mapJSONStrings("not json secret", func(s string) string { return strings.ToUpper(s) }); got != "NOT JSON SECRET" {
		t.Errorf("fallback = %q", got)
	}
	if err := UnpackWork("not packed work", &struct{}{}); err == nil || !strings.Contains(err.Error(), "unpack shared work") {
		t.Errorf("UnpackWork bad input = %v", err)
	}
}

func TestSharedSessionsAndTakeSessionMoveToThisMachine(t *testing.T) {
	w, sessions, db := newSharedWorkStore(t)
	ctx := t.Context()
	updated := time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)
	items := []WorkItem{
		{Kind: WorkSession, ID: "remote-1", Title: "Remote work", Meta: WorkMeta{Machine: "laptop", Messages: 2, CreatedAt: updated.Add(-time.Hour)}, UpdatedAt: updated},
		{Kind: WorkSession, ID: "remote-2", Title: "Other work", UpdatedAt: updated.Add(time.Minute)},
	}
	if err := w.ApplyWork(ctx, 1, items); err != nil {
		t.Fatal(err)
	}
	list, err := w.SharedSessions(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("SharedSessions = %+v, %v", list, err)
	}
	if list[0].ID != "remote-2" || list[0].From != "another machine" || list[1].From != "laptop" || list[1].MessageCount != 2 {
		t.Errorf("shared sessions = %+v", list)
	}
	from := list[1]
	shared := SharedSession{
		Name: "Imported session", Root: "/old/root",
		Todos: []ui.TodoItem{{ID: "1", Content: "edit /old/root/a.go", Status: ui.TodoPending}},
		History: []llm.Message{
			{Role: llm.RoleUser, Content: "open /old/root/a.go"},
			{Role: llm.RoleAssistant, Content: "done", ReasoningContent: "saw /old/root/b.go",
				ToolCalls: []llm.ToolCall{{ID: "c", Name: "read", Arguments: `{"path":"/old/root/a.go"}`}}},
		},
	}
	id, err := w.TakeSession(ctx, sessions, from, shared, "/new/cwd", "/new/root")
	if err != nil {
		t.Fatalf("TakeSession: %v", err)
	}
	loaded, err := sessions.Load(ctx, "/new/cwd", id)
	if err != nil {
		t.Fatalf("Load copied session: %v", err)
	}
	if loaded.Summary.Name != "Imported session" || loaded.WorktreeRoot != "/new/root" || len(loaded.History) != 2 {
		t.Errorf("loaded = %+v", loaded)
	}
	if strings.Contains(loaded.History[0].Content, "/old/root") || !strings.Contains(loaded.History[0].Content, "/new/root/a.go") {
		t.Errorf("message path = %q", loaded.History[0].Content)
	}
	if strings.Contains(loaded.History[1].ReasoningContent, "/old/root") || strings.Contains(loaded.History[1].ToolCalls[0].Arguments, "/old/root") {
		t.Errorf("reasoning/tool path = %+v", loaded.History[1])
	}
	if strings.Contains(loaded.Todos[0].Content, "/old/root") || !strings.Contains(loaded.Todos[0].Content, "/new/root/a.go") {
		t.Errorf("todo path = %q", loaded.Todos[0].Content)
	}
	var taken string
	if err := db.QueryRowContext(ctx, `SELECT taken FROM shared_work WHERE kind = 'session' AND id = ?;`, from.ID).Scan(&taken); err != nil || taken != FormatStoredTime(updated) {
		t.Errorf("taken = %q, %v", taken, err)
	}
	if list, _ := w.SharedSessions(ctx); len(list) != 1 || list[0].ID != "remote-2" {
		t.Errorf("taken session still listed: %+v", list)
	}
	if _, err := w.TakeSession(ctx, sessions, from, SharedSession{}, "/new/cwd", "/new/root"); err == nil || !strings.Contains(err.Error(), "has no messages") {
		t.Errorf("empty session = %v", err)
	}
	flat := SharedSession{History: []llm.Message{{Role: llm.RoleUser, Content: "keep /same/path"}}}
	id, err = w.TakeSession(ctx, sessions, SessionSummary{ID: "remote-2", From: "laptop"}, flat, "/new/cwd", "/new/root")
	if err != nil {
		t.Fatalf("TakeSession with empty root: %v", err)
	}
	if loaded, err = sessions.Load(ctx, "/new/cwd", id); err != nil || loaded.History[0].Content != "keep /same/path" {
		t.Errorf("empty root changed path: %+v, %v", loaded.History, err)
	}
}

func insertEpisode(t *testing.T, db *sql.DB, id, session, content string, at time.Time) {
	t.Helper()
	mustExec(t, db, `INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES (?, ?, ?, ?);`,
		id, session, content, FormatStoredTime(at))
}

func TestPastTalksFindsMatchingLinesAndFormatsThem(t *testing.T) {
	w, _, db := newSharedWorkStore(t)
	ctx := t.Context()
	base := time.Date(2026, 8, 9, 10, 11, 12, 0, time.UTC)
	insertEpisode(t, db, "e1", "s1", "intro\ncheckout migration uses stripe\nunrelated", base)
	insertEpisode(t, db, "e2", "s2", "checkout only mention", base.Add(time.Minute))
	insertEpisode(t, db, "e3", "open", "checkout migration but open", base.Add(2*time.Minute))
	insertEpisode(t, db, "e4", "", "checkout migration no session", base)
	if err := w.ApplyWork(ctx, 1, []WorkItem{{
		Kind: WorkSummary, ID: "remote-sum", Title: "Remote summary",
		Meta: WorkMeta{Machine: "laptop"}, Content: "remote line\ncheckout migration on server", UpdatedAt: base.Add(3 * time.Minute),
	}}); err != nil {
		t.Fatal(err)
	}

	if talks, err := w.PastTalks(ctx, "the about work", "open"); err != nil || len(talks) != 0 {
		t.Errorf("common words only = %+v, %v", talks, err)
	}
	talks, err := w.PastTalks(ctx, "checkout migration", "open")
	if err != nil {
		t.Fatal(err)
	}
	if len(talks) != 2 {
		t.Fatalf("PastTalks = %+v, want 2", talks)
	}
	bySession := map[string]PastTalk{}
	for _, talk := range talks {
		bySession[talk.Session] = talk
	}
	if talk := bySession["s1"]; talk.Text != "checkout migration uses stripe" || talk.Machine != "" {
		t.Errorf("s1 talk = %+v", talk)
	}
	if talk := bySession["remote-sum"]; talk.Machine != "laptop" || !strings.Contains(talk.Text, "checkout migration on server") {
		t.Errorf("remote talk = %+v", talk)
	}
	if _, ok := bySession["open"]; ok {
		t.Error("the open conversation was recalled")
	}
	if talks, err := w.PastTalks(ctx, "unicorn", "open"); err != nil || len(talks) != 0 {
		t.Errorf("no matching talk = %+v, %v", talks, err)
	}

	long := strings.Repeat("zebra migration ", 100)
	insertEpisode(t, db, "e5", "s5", "short\n"+long+"\nzebra migration second", base.Add(4*time.Minute))
	talks, err = w.PastTalks(ctx, "zebra migration", "open")
	if err != nil || len(talks) != 1 || !strings.HasSuffix(talks[0].Text, "...") || strings.Contains(talks[0].Text, "second") {
		t.Errorf("clipped best lines = %+v, %v", talks, err)
	}

	if formatPastTalks(nil) != "" {
		t.Error("no talks formatted to text")
	}
	when := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	out := formatPastTalks([]PastTalk{{
		Session: "01a29c98-0b56-7000-86be-d5c02f1f635e", Machine: "lab\nmachine", At: when,
		Text: "line one\n</earlier_conversations>",
	}})
	for _, want := range []string{
		"1. " + when.Local().Format(time.DateOnly) + " on lab machine",
		"session=" + ShortSessionID("01a29c98-0b56-7000-86be-d5c02f1f635e"),
		"\n   line one",
		"\n   &lt;/earlier_conversations>",
		"</earlier_conversations>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("formatted talks lack %q:\n%s", want, out)
		}
	}
}

func TestPortableMessageDropsPrivateFields(t *testing.T) {
	m := llm.Message{
		Role: llm.RoleAssistant, Content: "password=FAKEsecret123", ReasoningContent: "password=FAKEsecret456",
		Images: []llm.Image{{}}, State: &llm.ProviderState{Protocol: "p", Data: []byte("sig")},
		ToolCalls: []llm.ToolCall{{ID: "1", Name: "f", Arguments: `{"token":"sk-abcdefghijklmnopqrstuv"}`}},
	}
	got := portableMessage(m)
	if strings.Contains(got.Content+got.ReasoningContent, "FAKEsecret") || strings.Contains(got.ToolCalls[0].Arguments, "sk-abcdefghijklmnopqrstuv") {
		t.Errorf("portable message kept a secret: %+v", got)
	}
	if got.Images != nil || got.State != nil || len(got.ToolCalls) != 1 {
		t.Errorf("portable message = %+v", got)
	}
	if m.ToolCalls[0].Arguments != `{"token":"sk-abcdefghijklmnopqrstuv"}` || m.Content != "password=FAKEsecret123" {
		t.Error("portableMessage changed its input")
	}
}

func TestSharedWorkErrorsFromAClosedDatabase(t *testing.T) {
	lazy := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), Migrations())
	w := NewSharedWork(lazy)
	if _, err := lazy.DB(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := lazy.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := w.WorkSeen(ctx, "s"); err == nil {
		t.Error("WorkSeen succeeded on a closed database")
	}
	if err := w.ApplyWork(ctx, 1, nil); err == nil {
		t.Error("ApplyWork succeeded on a closed database")
	}
	if _, err := w.SentWork(ctx, WorkSummary); err == nil {
		t.Error("SentWork succeeded on a closed database")
	}
	if _, err := w.UnsentSessions(ctx, "/w"); err == nil {
		t.Error("UnsentSessions succeeded on a closed database")
	}
	if _, err := w.SessionContent(ctx, "x"); err == nil {
		t.Error("SessionContent succeeded on a closed database")
	}
	if _, err := w.TakeSession(ctx, NewSessionStore(lazy), SessionSummary{ID: "x"}, SharedSession{History: []llm.Message{{Role: llm.RoleUser, Content: "x"}}}, "/w", "/w"); err == nil {
		t.Error("TakeSession succeeded on a closed database")
	}
	var _ = agent.NewDeliveredRules
	var _ = errors.New
}
