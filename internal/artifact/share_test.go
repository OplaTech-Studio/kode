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

func storeAt(dir string, session string, now *time.Time) *Store {
	s := NewStore(dir)
	s.SetClock(func() time.Time { return *now })
	s.SetSession(func() string { return session })
	return s
}

func packedPlan(t *testing.T, p sharedPlan) string {
	t.Helper()
	content, err := memory.PackWork(p)
	if err != nil {
		t.Fatalf("PackWork: %v", err)
	}
	return content
}

func workItem(id, machine, content string) memory.WorkItem {
	return memory.WorkItem{
		Kind:    memory.WorkPlan,
		ID:      id,
		Title:   "plan",
		Meta:    memory.WorkMeta{Machine: machine, Session: "old-session"},
		Content: content,
	}
}

func TestOwnPlansSelectsFreshLocalArtifactsAndStampsComments(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := storeAt(filepath.Join(t.TempDir(), "artifacts"), "sess", &now)
	old := mustWrite(t, s, KindDoc, "old.md", "old")
	now = now.Add(shareAge + time.Hour)
	plan := mustWrite(t, s, KindPlan, "KODE_API_KEY=fakevalue123.md", "one\ntwo\n")
	doc := mustWrite(t, s, KindDoc, "doc.md", "notes\n")
	if _, err := s.ImportMedia("shot.png", strings.NewReader("png")); err != nil {
		t.Fatal(err)
	}
	foreign := workItem("0000000000000000000b", "laptop", packedPlan(t, sharedPlan{
		Meta: Meta{ID: "0000000000000000000b", Name: "foreign.md", Kind: KindPlan, Status: StatusDraft},
		Text: "theirs\n",
	}))
	if err := s.PutPlan(foreign); err != nil {
		t.Fatal(err)
	}
	items, err := s.OwnPlans(t.Context())
	if err != nil {
		t.Fatalf("OwnPlans: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("OwnPlans returned %d items, want the plan and doc: %+v", len(items), items)
	}
	byID := map[string]memory.WorkItem{}
	for _, it := range items {
		byID[it.ID] = it
	}
	if _, ok := byID[old.ID]; ok {
		t.Error("an artifact older than the share age was offered")
	}
	p, ok := byID[plan.ID]
	if !ok {
		t.Fatalf("the fresh plan is missing: %+v", items)
	}
	if p.Kind != memory.WorkPlan || p.Meta.Session != "sess" || !p.Meta.CreatedAt.Equal(plan.CreatedAt) || !p.UpdatedAt.Equal(plan.UpdatedAt) {
		t.Errorf("plan work item = %+v", p)
	}
	if strings.Contains(p.Title, "fakevalue123") || !strings.Contains(p.Title, "[redacted]") {
		t.Errorf("title was not scrubbed: %q", p.Title)
	}
	if byID[doc.ID].Stamp == p.Stamp || p.Stamp == "" {
		t.Errorf("stamps plan=%q doc=%q", p.Stamp, byID[doc.ID].Stamp)
	}
	if _, err := s.Comment(plan.ID, Comment{LineStart: 1, LineEnd: 1, Body: "new note"}); err != nil {
		t.Fatal(err)
	}
	after, err := s.OwnPlans(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range after {
		if it.ID == plan.ID && it.Stamp == p.Stamp {
			t.Error("the stamp did not change after a comment was added")
		}
	}
}

func TestOwnPlansReportsAStoreItCannotList(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "artifacts")
	if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(dir).OwnPlans(t.Context()); err == nil {
		t.Fatal("OwnPlans succeeded over a store that is a file")
	}
}

func TestPlanContentScrubsCredentialsFromTheSharedCopy(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	s := storeAt(filepath.Join(t.TempDir(), "artifacts"), "sess", &now)
	m := mustWrite(t, s, KindDoc, "KODE_API_KEY=fakevalue123.md", "api_key=FAKEtext456\nplain\n")
	if _, err := s.Comment(m.ID, Comment{
		LineStart: 1, LineEnd: 1, Body: "GITHUB_TOKEN=abc.def-ghi",
		Quote: "ghp_FAKE0123456789abcdefFAKE",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus(m.ID, StatusRejected, "rejected with Authorization: Bearer FAKEreason789secret"); err != nil {
		t.Fatal(err)
	}
	content, err := s.PlanContent(m.ID)
	if err != nil {
		t.Fatalf("PlanContent: %v", err)
	}
	var got sharedPlan
	if err := memory.UnpackWork(content, &got); err != nil {
		t.Fatalf("UnpackWork: %v", err)
	}
	if got.Meta.ID != m.ID || got.Meta.Kind != KindDoc || got.Meta.Revision != m.Revision {
		t.Errorf("meta = %+v", got.Meta)
	}
	for _, secret := range []string{"fakevalue123", "FAKEtext456", "abc.def-ghi", "ghp_FAKE0123456789abcdefFAKE", "FAKEreason789secret"} {
		if strings.Contains(content, secret) || strings.Contains(got.Meta.Name+" "+got.Meta.Reason+" "+got.Text+" "+got.Comments[0].Body+got.Comments[0].Quote, secret) {
			t.Errorf("shared plan still holds %q", secret)
		}
	}
	if !strings.Contains(got.Meta.Reason, "[redacted]") {
		t.Errorf("reason was not scrubbed: %q", got.Meta.Reason)
	}
	if stored, err := s.Get(m.ID); err != nil || !strings.Contains(stored.Reason, "FAKEreason789secret") {
		t.Errorf("stored reason was changed: %+v, %v", stored, err)
	}
	if len(got.Comments) != 1 || !strings.Contains(got.Comments[0].Body, "[redacted]") || !strings.Contains(got.Comments[0].Quote, "[redacted]") {
		t.Errorf("comments = %+v", got.Comments)
	}
	text, err := s.Content(m.ID)
	if err != nil || !strings.Contains(text, "FAKEtext456") {
		t.Errorf("stored content was changed: %q, %v", text, err)
	}
	if _, err := s.PlanContent("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("PlanContent of missing id = %v, want ErrNotFound", err)
	}
}

func TestPutPlanKeepsAnotherMachinesArtifact(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	s := storeAt(filepath.Join(t.TempDir(), "artifacts"), "new-session", &now)
	id := "0000000000000000000b"
	content := packedPlan(t, sharedPlan{
		Meta: Meta{ID: id, Name: "shared.md", Kind: KindPlan, SessionID: "old", Status: StatusDraft},
		Text: "line one\nline two\n",
		Comments: []Comment{{
			ID: "c1", Revision: 1, LineStart: 1, LineEnd: 1, Body: "note", Author: AuthorAgent,
		}},
	})
	if err := s.PutPlan(workItem(id, "laptop", content)); err != nil {
		t.Fatalf("PutPlan: %v", err)
	}
	m, err := s.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if m.Name != "shared.md" || m.From != "laptop" || m.Revision != 1 || m.Lines != 2 || m.Size != int64(len("line one\nline two\n")) || m.Kind != KindPlan || m.Status != StatusDraft {
		t.Fatalf("meta = %+v", m)
	}
	if text, _ := s.Content(id); text != "line one\nline two\n" {
		t.Errorf("content = %q", text)
	}
	comments, err := s.Comments(id)
	if err != nil || len(comments) != 1 || comments[0].ID != "c1" || comments[0].Revision != 1 || !comments[0].Delivered {
		t.Fatalf("comments = %+v, %v", comments, err)
	}

	// The same foreign id can be refreshed by a newer copy.
	update := packedPlan(t, sharedPlan{
		Meta: Meta{ID: id, Name: "shared.md", Kind: KindDoc, Status: StatusDraft},
		Text: "changed\n",
	})
	if err := s.PutPlan(workItem(id, "", update)); err != nil {
		t.Fatalf("PutPlan update: %v", err)
	}
	m, _ = s.Get(id)
	if m.From != "another machine" || m.Kind != KindDoc || m.Revision != 1 {
		t.Fatalf("updated meta = %+v", m)
	}
	if text, _ := s.Content(id); text != "changed\n" {
		t.Errorf("updated content = %q", text)
	}
}

func TestPutPlanLeavesAnOwnArtifactAlone(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	own := mustWrite(t, s, KindPlan, "mine.md", "my text\n")
	content := packedPlan(t, sharedPlan{
		Meta: Meta{ID: own.ID, Name: "theirs.md", Kind: KindPlan, Status: StatusDraft},
		Text: "their text\n",
	})
	if err := s.PutPlan(workItem(own.ID, "laptop", content)); err != nil {
		t.Fatalf("PutPlan: %v", err)
	}
	if text, _ := s.Content(own.ID); text != "my text\n" {
		t.Errorf("own artifact was overwritten: %q", text)
	}
	if m, _ := s.Get(own.ID); m.Name != "mine.md" || m.From != "" {
		t.Errorf("own meta changed: %+v", m)
	}
}

func TestPutPlanRefusesBadSharedContent(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	validID := "0000000000000000000c"
	manyComments := make([]Comment, MaxComments+1)
	for i := range manyComments {
		manyComments[i] = Comment{ID: "c", Revision: 1, LineStart: 1, LineEnd: 1, Body: "x"}
	}
	cases := []struct {
		name string
		item memory.WorkItem
	}{
		{"broken packing", workItem(validID, "laptop", "not packed work")},
		{"bad name", workItem(validID, "laptop", packedPlan(t, sharedPlan{
			Meta: Meta{ID: validID, Name: "a/b.md", Kind: KindPlan},
			Text: "x",
		}))},
		{"bad id", workItem("short", "laptop", packedPlan(t, sharedPlan{
			Meta: Meta{ID: validID, Name: "ok.md", Kind: KindPlan},
			Text: "x",
		}))},
		{"media", workItem(validID, "laptop", packedPlan(t, sharedPlan{
			Meta: Meta{ID: validID, Name: "shot.png", Kind: KindMedia},
		}))},
		{"text over the limit", workItem(validID, "laptop", packedPlan(t, sharedPlan{
			Meta: Meta{ID: validID, Name: "big.md", Kind: KindDoc},
			Text: strings.Repeat("x", MaxContentBytes+1),
		}))},
		{"too many comments", workItem(validID, "laptop", packedPlan(t, sharedPlan{
			Meta: Meta{ID: validID, Name: "many.md", Kind: KindDoc},
			Text: "x", Comments: manyComments,
		}))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.PutPlan(tc.item); !errors.Is(err, memory.ErrUnusableWork) {
				t.Fatalf("PutPlan of %s: %v", tc.name, err)
			}
		})
	}
	if list, err := s.List(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("refused plans were stored: %v, %v", list, err)
	}
}

func TestRemovePlanOnlyForgetsOtherMachinesArtifacts(t *testing.T) {
	t.Parallel()
	s := newTestStore(t, "sess")
	own := mustWrite(t, s, KindPlan, "mine.md", "mine\n")
	id := "0000000000000000000d"
	content := packedPlan(t, sharedPlan{
		Meta: Meta{ID: id, Name: "theirs.md", Kind: KindPlan, Status: StatusDraft},
		Text: "theirs\n",
	})
	if err := s.PutPlan(workItem(id, "laptop", content)); err != nil {
		t.Fatal(err)
	}
	if err := s.RemovePlan(own.ID); err != nil {
		t.Fatalf("RemovePlan own: %v", err)
	}
	if _, err := s.Get(own.ID); err != nil {
		t.Errorf("own artifact was removed: %v", err)
	}
	if err := s.RemovePlan(id); err != nil {
		t.Fatalf("RemovePlan foreign: %v", err)
	}
	if _, err := s.Get(id); !errors.Is(err, ErrNotFound) {
		t.Errorf("foreign artifact still exists: %v", err)
	}
	if err := s.RemovePlan("missing"); err != nil {
		t.Errorf("RemovePlan missing = %v", err)
	}
}

func TestTakePlansCopiesAConversationForANewSessionHere(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	source := storeAt(filepath.Join(t.TempDir(), "source"), "old-session", &now)
	plan := mustWrite(t, source, KindPlan, "ported.md", "step 1\nstep 2\n")
	if _, err := source.Comment(plan.ID, Comment{LineStart: 1, LineEnd: 1, Body: "keep this"}); err != nil {
		t.Fatal(err)
	}
	otherSource := storeAt(filepath.Join(t.TempDir(), "other"), "other-session", &now)
	other := mustWrite(t, otherSource, KindDoc, "other.md", "other\n")
	planContent, err := source.PlanContent(plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	otherContent, err := otherSource.PlanContent(other.ID)
	if err != nil {
		t.Fatal(err)
	}

	target := storeAt(filepath.Join(t.TempDir(), "target"), "sess", &now)
	mine := mustWrite(t, target, KindDoc, "mine.md", "mine\n")
	if err := target.PutPlan(workItem(plan.ID, "laptop", planContent)); err != nil {
		t.Fatal(err)
	}
	if err := target.PutPlan(workItem(other.ID, "laptop", otherContent)); err != nil {
		t.Fatal(err)
	}
	before, err := target.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := target.TakePlans(t.Context(), "old-session", "new-session"); err != nil {
		t.Fatalf("TakePlans: %v", err)
	}
	after, err := target.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+1 {
		t.Fatalf("List grew from %d to %d, want one copy: %+v", len(before), len(after), after)
	}
	var copyMeta Meta
	for _, m := range after {
		if m.SessionID == "new-session" && m.From == "" && m.Name == "ported.md" {
			copyMeta = m
		}
	}
	if copyMeta.ID == "" || copyMeta.ID == plan.ID || copyMeta.Revision != 1 || copyMeta.Kind != KindPlan {
		t.Fatalf("copied artifact = %+v", copyMeta)
	}
	if text, _ := target.Content(copyMeta.ID); text != "step 1\nstep 2\n" {
		t.Errorf("copied content = %q", text)
	}
	comments, err := target.Comments(copyMeta.ID)
	if err != nil || len(comments) != 1 || comments[0].Body != "keep this" || !comments[0].Delivered {
		t.Fatalf("copied comments = %+v, %v", comments, err)
	}
	if m, _ := target.Get(mine.ID); m.SessionID != "sess" || m.From != "" {
		t.Errorf("own artifact changed: %+v", m)
	}
	if m, _ := target.Get(plan.ID); m.SessionID != "old-session" || m.From != "laptop" {
		t.Errorf("original foreign artifact changed: %+v", m)
	}
}

func TestTakePlansReportsAnUnreadableRevision(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	s := storeAt(filepath.Join(t.TempDir(), "artifacts"), "sess", &now)
	id := "0000000000000000000e"
	content := packedPlan(t, sharedPlan{
		Meta: Meta{ID: id, Name: "broken.md", Kind: KindPlan, SessionID: "old-session", Status: StatusDraft},
		Text: "lost\n",
	})
	if err := s.PutPlan(workItem(id, "laptop", content)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.Dir(), id, "revisions", "1.md")); err != nil {
		t.Fatal(err)
	}
	if err := s.TakePlans(t.Context(), "old-session", "new-session"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TakePlans = %v, want ErrNotFound", err)
	}
}

// Another kode may have other limits, or none. What arrives is cut to those of this one.
func TestPutPlanKeepsToTheLimits(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := storeAt(filepath.Join(t.TempDir(), "artifacts"), "sess", &now)
	long := strings.Repeat("é", 100_000)
	it := workItem("0000000000000000000b", long, packedPlan(t, sharedPlan{
		Meta:     Meta{Name: "a.md", Kind: KindPlan, Status: StatusRejected, Reason: long, SessionID: long},
		Text:     "x\n",
		Comments: []Comment{{ID: long, LineStart: 1, LineEnd: 1, Body: long, Quote: long, Author: long}, {ID: "c2", Body: "fine", Author: AuthorAgent}},
	}))
	if err := s.PutPlan(it); err != nil {
		t.Fatal(err)
	}
	m, err := s.Get(it.ID)
	if err != nil || len(m.Reason) != MaxCommentBytes || len(m.SessionID) != MaxNameBytes || len(m.From) != MaxNameBytes {
		t.Errorf("a reason of %d bytes, a session of %d, a machine of %d: %v", len(m.Reason), len(m.SessionID), len(m.From), err)
	}
	comments, err := s.Comments(it.ID)
	if err != nil || len(comments) != 2 {
		t.Fatalf("%d comments: %v", len(comments), err)
	}
	if c := comments[0]; len(c.Body) != MaxCommentBytes || len(c.Quote) != MaxQuoteBytes || len(c.ID) != MaxNameBytes || c.Author != AuthorUser || comments[1].Author != AuthorAgent || comments[1].Body != "fine" {
		t.Errorf("a comment of %d bytes, a quote of %d, an id of %d, by %.20q; and %+v", len(c.Body), len(c.Quote), len(c.ID), c.Author, comments[1])
	}
}

// PutPlan, RemovePlan and TakePlans must take the cross-process store flock so
// concurrent sync processes cannot interleave writes and removals.
func TestShareOpsWaitForCrossProcessStoreLock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "artifacts")
	s := storeAt(dir, "sess", &now)
	id := "0000000000000000001a"
	content := packedPlan(t, sharedPlan{
		Meta: Meta{ID: id, Name: "shared.md", Kind: KindPlan, SessionID: "old-sess", Status: StatusDraft},
		Text: "line one\n",
	})
	item := workItem(id, "laptop", content)

	for _, tc := range []struct {
		name string
		prep func()
		run  func() error
	}{
		{"PutPlan", func() {}, func() error { return s.PutPlan(item) }},
		{"TakePlans", func() {
			if err := s.PutPlan(item); err != nil {
				t.Fatal(err)
			}
		}, func() error { return s.TakePlans(t.Context(), "old-sess", "new-sess") }},
		{"RemovePlan", func() {
			if err := s.PutPlan(item); err != nil {
				t.Fatal(err)
			}
		}, func() error { return s.RemovePlan(id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.prep()
			unlock, err := config.LockFile(filepath.Join(dir, "store"))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- tc.run() }()
			select {
			case err := <-done:
				unlock()
				t.Fatalf("%s completed without waiting for the cross-process store lock (err=%v)", tc.name, err)
			case <-time.After(80 * time.Millisecond):
			}
			unlock()
			if err := <-done; err != nil {
				t.Fatalf("%s after unlock: %v", tc.name, err)
			}
		})
	}
}

// If writing comments.jsonl fails during PutPlan, meta.json must not be written
// or the artifact appears in List with missing or stale comments.
func TestPutPlanDoesNotWriteMetaWhenCommentsWriteFails(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	s := storeAt(filepath.Join(t.TempDir(), "artifacts"), "sess", &now)
	id := "0000000000000000001b"
	if err := os.MkdirAll(filepath.Join(s.Dir(), id, "comments.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	content := packedPlan(t, sharedPlan{
		Meta:     Meta{ID: id, Name: "broken.md", Kind: KindPlan, Status: StatusDraft},
		Text:     "step 1\n",
		Comments: []Comment{{ID: "c1", LineStart: 1, LineEnd: 1, Body: "note"}},
	})
	if err := s.PutPlan(workItem(id, "laptop", content)); err == nil {
		t.Fatal("PutPlan succeeded when comments.jsonl could not be written")
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), id, "meta.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("meta.json was written despite comments.jsonl failure: err=%v", err)
	}
	if _, err := s.Get(id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("broken artifact is visible via Get: err=%v", err)
	}
}

// Updating an existing foreign artifact via PutPlan with oversized comments
// must fail before overwriting revisions/1.md so the old revision stays intact.
func TestPutPlanUpdateWithOversizedCommentsKeepsOldRevision(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC)
	s := storeAt(filepath.Join(t.TempDir(), "artifacts"), "sess", &now)
	id := "0000000000000000001c"
	initial := packedPlan(t, sharedPlan{
		Meta: Meta{ID: id, Name: "plan.md", Kind: KindPlan, Status: StatusDraft},
		Text: "old plan\n",
	})
	if err := s.PutPlan(workItem(id, "laptop", initial)); err != nil {
		t.Fatal(err)
	}
	heavy := strings.Repeat(`"`, MaxCommentBytes)
	tooBig := make([]Comment, 400)
	for i := range tooBig {
		tooBig[i] = Comment{ID: "c", Revision: 1, LineStart: 1, LineEnd: 1, Body: heavy, Author: AuthorUser}
	}
	update := packedPlan(t, sharedPlan{
		Meta:     Meta{ID: id, Name: "plan.md", Kind: KindPlan, Status: StatusDraft},
		Text:     "new text that must not land\n",
		Comments: tooBig,
	})
	if err := s.PutPlan(workItem(id, "laptop", update)); !errors.Is(err, memory.ErrUnusableWork) {
		t.Fatalf("PutPlan update = %v, want ErrUnusableWork", err)
	}
	if text, err := s.Content(id); err != nil || text != "old plan\n" {
		t.Fatalf("Content after failed update = %q, %v; want %q", text, err, "old plan\n")
	}
}
