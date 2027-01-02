package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func newMemoryTestApp(t *testing.T, extraConfig string) *app {
	t.Helper()
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")
	if extraConfig != "" {
		f, err := os.OpenFile(filepath.Join(homeDir, "config.yaml"), os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(extraConfig)
		_ = f.Close()
	}
	instance, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	return instance
}

func attachTestActivity(instance *app) *bytes.Buffer {
	var out bytes.Buffer
	instance.activity = ui.NewActivity(ui.NewRenderer(&out, ui.NewStyles(true)), false, nil)
	return &out
}

func sessionWithHistory(t *testing.T, instance *app, hist []llm.Message) *agent.Session {
	t.Helper()
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{
		BaseSystemPrompt: "sys",
		HomeKodeDir:      instance.Workspace.HomeDir,
		WorktreeRoot:     instance.Workspace.WorktreeRoot,
		ProjectStateDir:  instance.Workspace.ProjectStateDir,
	}})
	if err != nil {
		t.Fatal(err)
	}
	sess.Restore(sess.Prefix(), hist)
	return sess
}

func checkpointHistory(summary string) []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Content: "[Session Compaction Checkpoint]\nnote\n<checkpoint>\n" + summary + "\n</checkpoint>"},
		{Role: llm.RoleAssistant, Content: "Checkpoint loaded."},
		{Role: llm.RoleUser, Content: "next task"},
	}
}

func countEpisodes(t *testing.T, instance *app) int {
	t.Helper()
	db, err := instance.StateDB.DB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mem_episodes;`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEveryCompactionSummaryIsRecordedOnceAsAnEpisodeInLocalMode(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	active := newActiveSession()
	ctx := context.Background()

	sess := sessionWithHistory(t, instance, checkpointHistory("Goal: first checkpoint"))
	active.saveBestEffort(ctx, instance, sess)
	active.saveBestEffort(ctx, instance, sess)
	if n := countEpisodes(t, instance); n != 1 {
		t.Fatalf("episodes after one compaction = %d, want 1", n)
	}

	sess.Restore(sess.Prefix(), checkpointHistory("Goal: second checkpoint"))
	active.saveBestEffort(ctx, instance, sess)
	if n := countEpisodes(t, instance); n != 2 {
		t.Fatalf("episodes after a second compaction = %d, want 2", n)
	}
}

// failingDB makes every session save fail.
type failingDB struct{}

func (failingDB) DB(context.Context) (*sql.DB, error) { return nil, errors.New("disk is full") }

func TestSessionSaveFailureIsShownOnce(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	out := attachTestActivity(instance)
	instance.Sessions = memory.NewSessionStore(failingDB{})
	active := newActiveSession()
	sess := sessionWithHistory(t, instance, []llm.Message{{Role: llm.RoleUser, Content: "hello"}})

	active.saveBestEffort(context.Background(), instance, sess)
	active.saveBestEffort(context.Background(), instance, sess)
	if got := strings.Count(out.String(), "session not saved: disk is full"); got != 1 {
		t.Fatalf("save failure shown %d times, want once:\n%s", got, out.String())
	}
}

func TestSessionUsageCountsOnlyThisSession(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "")
	_, spec, err := instance.LLMRouter.Main()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	active := newActiveSession()

	instance.LLMRouter.RecordUsage(spec, llm.TokenUsage{InputTokens: 100, OutputTokens: 10})
	first := sessionWithHistory(t, instance, []llm.Message{{Role: llm.RoleUser, Content: "first session"}})
	active.saveBestEffort(ctx, instance, first)

	active.reset() // /clear
	instance.LLMRouter.RecordUsage(spec, llm.TokenUsage{InputTokens: 7, OutputTokens: 3})
	second := sessionWithHistory(t, instance, []llm.Message{{Role: llm.RoleUser, Content: "second session"}})
	active.saveBestEffort(ctx, instance, second)

	list, err := instance.Sessions.ListByCWD(ctx, instance.Workspace.CWD, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]memory.SessionUsage{}
	for _, s := range list {
		got[s.Title] = s.Usage
	}
	if u := got["first session"]; u.InputTokens != 100 || u.OutputTokens != 10 {
		t.Fatalf("first session usage = %+v, want 100/10", u)
	}
	if u := got["second session"]; u.InputTokens != 7 || u.OutputTokens != 3 {
		t.Fatalf("second session usage = %+v, want only its own 7/3", u)
	}
}

func TestDoctorMemoryLineShowsDeadLettersAndSingularCounts(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, "remote:\n  mode: sync\n  url: \"http://127.0.0.1:1\"\n")
	ctx := context.Background()
	if _, err := instance.MemoryGraph.UpsertFact(ctx, memory.FactInput{Subject: "Api", Relation: "uses", Object: "Redis"}); err != nil {
		t.Fatal(err)
	}
	rows, err := instance.MemoryGraph.PendingOutbox(ctx, instance.memoryRepoKey(ctx), 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("PendingOutbox = (%+v, %v)", rows, err)
	}
	if err := instance.MemoryGraph.DeadLetterOutbox(ctx, rows[0].Seq, "422 rejected"); err != nil {
		t.Fatal(err)
	}
	line, err := instance.memoryDoctorStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 active fact (0 server)", "0 waiting to be sent, 1 that the server does not take"} {
		if !strings.Contains(line, want) {
			t.Fatalf("/doctor memory line %q missing %q", line, want)
		}
	}
}

type fakeRemoteApprover struct {
	trust, drop, renamed bool
	everywhere           bool
	prompts              []ui.RemoteRepoPrompt
	codePrompts          []ui.CodeUploadPrompt
}

func (f *fakeRemoteApprover) ApproveCodeUpload(_ context.Context, req ui.CodeUploadPrompt) (share, everywhere bool, err error) {
	f.codePrompts = append(f.codePrompts, req)
	return f.trust, f.everywhere, nil
}

func (f *fakeRemoteApprover) CanAnswer() bool { return true }

func (f *fakeRemoteApprover) ApproveRemoteRepo(_ context.Context, req ui.RemoteRepoPrompt) (trust, renamed bool, err error) {
	f.prompts = append(f.prompts, req)
	return f.trust, f.renamed, nil
}

func (f *fakeRemoteApprover) ApproveDropRemotePending(_ context.Context, req ui.RemoteRepoPrompt) (bool, error) {
	f.prompts = append(f.prompts, req)
	return f.drop, nil
}

func TestRemoteConfirmerAsksKeepOrDropForTheOldKeysRows(t *testing.T) {
	t.Parallel()
	ap := &fakeRemoteApprover{trust: true, drop: true}
	got, err := remoteConfirmerAdapter{approver: ap}.ConfirmRemoteRepo(context.Background(), remotesync.ConfirmRequest{
		RemoteRepoKey: "github.com/org/new", PreviousKey: "github.com/org/old", PendingForPreviousKey: 3,
	})
	if err != nil || !got.Trust || !got.DropPrevious {
		t.Fatalf("decision = (%+v, %v), want trust and drop", got, err)
	}
	if len(ap.prompts) != 2 || ap.prompts[0].PendingForPreviousKey != 3 || ap.prompts[0].PreviousKey != "github.com/org/old" {
		t.Fatalf("prompts = %+v, want the count shown and the drop question asked", ap.prompts)
	}

	ap = &fakeRemoteApprover{trust: true}
	if got, _ := (remoteConfirmerAdapter{approver: ap}).ConfirmRemoteRepo(context.Background(), remotesync.ConfirmRequest{RemoteRepoKey: "k"}); !got.Trust || len(ap.prompts) != 1 {
		t.Fatalf("with nothing pending only the trust question is asked: %+v %+v", got, ap.prompts)
	}
}

func TestRemoteConfirmerAsksForCodeUploadSeparately(t *testing.T) {
	t.Parallel()
	ap := &fakeRemoteApprover{trust: true}
	ok, err := remoteConfirmerAdapter{approver: ap}.ConfirmCodeUpload(context.Background(), remotesync.CodeUploadRequest{
		WorktreeRoot: "/w", RemoteURL: "https://kode.example", RemoteRepoKey: "github.com/org/repo",
	})
	if err != nil || !ok {
		t.Fatalf("ConfirmCodeUpload = %v, %v", ok, err)
	}
	if len(ap.prompts) != 0 || len(ap.codePrompts) != 1 || ap.codePrompts[0].RemoteRepoKey != "github.com/org/repo" {
		t.Fatalf("want only the code upload question, got trust %+v code %+v", ap.prompts, ap.codePrompts)
	}
}

type chanWriter chan string

func (c chanWriter) Write(p []byte) (int, error) {
	c <- string(p)
	return len(p), nil
}

func TestAConnectedServerIsShownAndATeamsDecisionsAreKept(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, syncConfig)
	setOrigin(t, instance, "https://example.invalid/demo/mux-memory.git")
	shown := make(chanWriter, 99)
	instance.activity = ui.NewActivity(ui.NewRenderer(shown, ui.NewStyles(true)), false, nil)
	instance.remoteApprover, instance.remoteCtx = &fakeRemoteApprover{}, t.Context()
	instance.RemoteSync = instance.newRemoteSyncLocked(instance.Config.Remote)
	instance.RemoteSync.Start(t.Context())
	instance.rememberDecisions(t.Context(), []string{"the role comes from a header, never from the body", "the role comes from a header, never from the body"})
	facts, err := instance.MemoryGraph.Search(t.Context(), "role header", 5)
	if err != nil || len(facts) != 1 || facts[0].Relation != "decided" || facts[0].Subject != "mux-memory" {
		t.Errorf("kept: %+v, %v", facts, err)
	}
	// It is kept, and whoever pins it hears that the server is away, once that is known.
	if err := instance.shareNote(t.Context(), "never push on Friday"); err != nil && !strings.Contains(err.Error(), "cannot reach 127.0.0.1:1") {
		t.Error(err)
	}
	if facts, err = instance.MemoryGraph.Search(t.Context(), "Friday", 1); err != nil || len(facts) != 1 || facts[0].Subject != "mux-memory" || facts[0].Relation != "has_note" {
		t.Errorf("the note: %+v, %v", facts, err)
	}
	got := ""
	for !strings.Contains(got, "memory: ") {
		select {
		case text := <-shown:
			got += text
		case <-time.After(10 * time.Second):
			t.Fatalf("a server that is away: %q", got)
		}
	}
	if !strings.Contains(got, "memory: facts stay on this machine for now: cannot reach 127.0.0.1:1 (connection refused) · kode tries again by itself") {
		t.Errorf("a server that is away: %q", got)
	}
	for err, want := range map[error]string{
		remotesync.ErrNoRemoteRepoKey:      "facts stay on this machine",
		remotesync.ErrRemoteRepoNotTrusted: "/memory connect",
	} {
		if got := whyNotConnected("zone.example", err); !strings.Contains(got, want) {
			t.Errorf("%v: %q", err, got)
		}
	}
}

// A task that works in a worktree gets the memory tools too, and its context
// ends with it. What is connected afterwards belongs to the session.
func TestMemoryIsConnectedAfterATaskHasEnded(t *testing.T) {
	t.Parallel()
	asked := make(chan string, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case asked <- r.URL.Path:
		default:
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	instance := newMemoryTestApp(t, "")
	setOrigin(t, instance, "https://example.invalid/demo/shop.git")
	attach := func(ctx context.Context) {
		reg, err := tools.NewCoreRegistry(tools.CoreOptions{
			Config: instance.Config, Workspace: instance.Workspace, WorkspaceRoot: instance.WorkspaceRoot, Authorizer: instance.Authorizer,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		if err := instance.attachMemoryTools(ctx, reg, nil); err != nil {
			t.Fatal(err)
		}
	}
	attach(t.Context())
	task, end := context.WithCancel(t.Context())
	attach(task)
	end()

	prev := instance.Config.Remote
	instance.Config.Remote.Mode, instance.Config.Remote.URL = "sync", srv.URL
	instance.reconfigureRemote(prev)
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatalf("the server was never asked; last error: %v", instance.currentRemoteSync().LastError())
	}
}

// personAtTheServer says yes to a server and is asked nothing else.
type personAtTheServer struct {
	tools.Approver
	*fakeRemoteApprover
}

func (personAtTheServer) CanAnswer() bool { return true }

// A checkout that is on the server gets its changes there when a session opens,
// not only when the model searches the code.
func TestASessionSendsTheCodeThatChangedSinceTheLastOne(t *testing.T) {
	t.Parallel()
	synced := make(chan string, 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/code/sync" {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		synced <- string(body)
		_, _ = w.Write([]byte(`{"in_sync":true}`))
	}))
	t.Cleanup(srv.Close)
	first := newMemoryTestApp(t, "remote:\n  mode: sync\n  url: "+srv.URL+"\n")
	setOrigin(t, first, "https://example.invalid/demo/shop.git")
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(first.Workspace.WorktreeRoot, "shop.go"), []byte("package shop\n\nfunc "+name+"() {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open := func(instance *app) {
		if err := instance.attachTools(t.Context(), personAtTheServer{fakeRemoteApprover: &fakeRemoteApprover{trust: true}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(want string) {
		t.Helper()
		for {
			select {
			case body := <-synced:
				if strings.Contains(body, want) {
					return
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s never reached the server", want)
			}
		}
	}

	write("Before")
	open(first)
	if _, err := first.Index.Search(t.Context(), codeindex.SearchRequest{Query: "Before"}); err != nil {
		t.Fatal(err)
	}
	wait("Before")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	write("After")
	next, err := newApp(cliOptions{CWD: first.Workspace.WorktreeRoot, HomeDir: first.Workspace.HomeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Close() })
	open(next)
	wait("After")
}

func TestDisconnectedMemoryProjectShownOnceOnScreenAndLoggedOnce(t *testing.T) {
	t.Parallel()
	instance := newMemoryTestApp(t, syncConfig)
	setOrigin(t, instance, "https://example.invalid/demo/revoked.git")
	const key = "example.invalid/demo/revoked"
	trustPath := filepath.Join(instance.Workspace.ProjectStateDir, "remote.yaml")
	if err := remotesync.SaveRemoteTrust(trustPath, key, remotesync.ProjectIDForKey(key), "http://127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	if err := remotesync.RevokeRemoteTrust(instance.Workspace.ProjectStateDir); err != nil {
		t.Fatal(err)
	}

	var screen lockedTestBuf
	act := ui.NewActivity(ui.NewRenderer(&screen, ui.NewStyles(true)), false, nil)
	ctx := t.Context()
	// Use an approver that declines so Confirm returns ErrRemoteRepoNotTrusted.
	ap := personAtTheServer{fakeRemoteApprover: &fakeRemoteApprover{trust: false}}
	if err := instance.attachTools(ctx, ap, act); err != nil {
		t.Fatal(err)
	}
	rs := instance.currentRemoteSync()
	if !rs.Settle(ctx) {
		t.Fatal("initial sync did not settle")
	}
	for range 4 {
		rs.Kick()
		if !rs.Settle(ctx) {
			t.Fatal("kicked sync did not settle")
		}
	}
	// Calling memory_search must not print a second disconnect line on screen.
	if out, err := instance.Tools.Execute(ctx, "memory_search", []byte(`{"query":"anything"}`)); err != nil || out.IsError {
		t.Fatalf("memory_search = (%+v, %v)", out, err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}

	shown := screen.String()
	if got := strings.Count(shown, "memory:"); got != 1 {
		t.Fatalf("screen showed %d memory lines, want 1:\n%s", got, shown)
	}
	if !strings.Contains(shown, "/memory connect") {
		t.Fatalf("screen line does not tell what to do:\n%s", shown)
	}
	logRaw, err := os.ReadFile(instance.Workspace.LogFilePath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if got := strings.Count(string(logRaw), "memory sync failed"); got != 1 {
		t.Fatalf("log recorded %d sync failures, want 1:\n%s", got, string(logRaw))
	}
}

func newNonGitFolderTestApp(t *testing.T, remoteURL string) *app {
	t.Helper()
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	folder := filepath.Join(base, "notebooks")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "notes.go"), []byte("package notes\n\nfunc GradientDescent() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, "http://127.0.0.1:1")
	f, err := os.OpenFile(filepath.Join(homeDir, "config.yaml"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("remote:\n  mode: sync\n  url: " + remoteURL + "\n")
	_ = f.Close()

	instance, err := newApp(cliOptions{CWD: folder, HomeDir: homeDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	return instance
}

func newFolderZoneTestServer(t *testing.T, codeHits *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/code/") {
			*codeHits++
			http.Error(w, "no code index for non-git folder", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"id":"kode-folder","name":"notebooks","instance":"db-1","features":["facts"]}`))
		case strings.HasSuffix(r.URL.Path, "/facts/snapshot"):
			_, _ = w.Write([]byte(`{"feed_after":0,"next_cursor":null,"facts":[]}`))
		case strings.HasSuffix(r.URL.Path, "/facts/feed"):
			_, _ = w.Write([]byte(`{"instance":"db-1","next_after":0,"has_more":false,"changes":[]}`))
		default:
			_, _ = w.Write([]byte(`{"status":"success"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestNonGitFolderSearchAndDoctorWorkWithoutCodeIndexNoise(t *testing.T) {
	t.Parallel()
	var codeHits int
	srv := newFolderZoneTestServer(t, &codeHits)
	instance := newNonGitFolderTestApp(t, srv.URL)

	var screen lockedTestBuf
	act := ui.NewActivity(ui.NewRenderer(&screen, ui.NewStyles(true)), false, nil)
	ctx := t.Context()
	ap := personAtTheServer{fakeRemoteApprover: &fakeRemoteApprover{trust: true}}
	if err := instance.attachTools(ctx, ap, act); err != nil {
		t.Fatal(err)
	}
	if !instance.currentRemoteSync().Settle(ctx) {
		t.Fatal("initial sync did not settle")
	}

	resp, err := instance.Index.Search(ctx, codeindex.SearchRequest{Query: "GradientDescent"})
	if err != nil || len(resp.Hits) == 0 || resp.Hits[0].Remote || resp.Warning != "" {
		t.Fatalf("Index.Search = (hits=%d, warning=%q, err=%v), want local hit and empty warning", len(resp.Hits), resp.Warning, err)
	}
	if codeHits != 0 || len(ap.codePrompts) != 0 {
		t.Fatalf("code index touched server (%d) or prompted (%d)", codeHits, len(ap.codePrompts))
	}

	if instance.projectWaits(ctx) || instance.syncTrouble(ctx) != nil {
		t.Errorf("synced folder reported waiting=%v trouble=%v", instance.projectWaits(ctx), instance.syncTrouble(ctx))
	}
	if err := instance.shareNote(ctx, "use AdamW for fine-tuning"); err != nil {
		t.Errorf("shareNote = %v, want nil", err)
	}
	facts, err := instance.MemoryGraph.Search(ctx, "AdamW", 5)
	if err != nil || len(facts) != 1 || facts[0].Subject != "notebooks" {
		t.Errorf("kept note fact = (%+v, %v), want subject 'notebooks'", facts, err)
	}
	doc, err := instance.memoryDoctorStatus(ctx)
	if err != nil || strings.Contains(doc, "not on the server") {
		t.Errorf("memoryDoctorStatus = (%q, %v), want connected status without error", doc, err)
	}
	if err := instance.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(screen.String(), "semantic_search:") || strings.Contains(screen.String(), "code index") {
		t.Errorf("screen showed unexpected code index message:\n%s", screen.String())
	}
	if logRaw, err := os.ReadFile(instance.Workspace.LogFilePath); err == nil && strings.Contains(string(logRaw), "code index") {
		t.Errorf("log recorded unexpected code index warning:\n%s", string(logRaw))
	}
}
