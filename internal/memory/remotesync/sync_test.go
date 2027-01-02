package remotesync_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// fakeKodeServer implements the exact memory-zone (kode_rest_v1) endpoints:
// POST /projects, POST /memory/add (with job_id idempotency),
// POST /edges/{uuid}/invalidate, GET /projects/{id}/facts/snapshot,
// and GET /projects/{id}/facts/feed?after=<seq>.
type fakeKodeServer struct {
	mu           sync.Mutex
	apiKey       string
	hang         atomic.Bool
	embeds       atomic.Int64 // how long it takes to embed a question
	hangRelease  chan struct{}
	httpRequests atomic.Int32
	inflight     atomic.Int32
	maxInflight  atomic.Int32
	// addStatus, when set, is the status every POST /memory/add answers with.
	addStatus atomic.Int32
	// rejectContains makes POST /memory/add answer 422 for matching messages.
	rejectContains string
	// conflictOnExisting makes POST /projects answer 409 for a known id, as
	// a stricter server would, instead of 200.
	conflictOnExisting atomic.Bool

	projects      map[string]string // id -> name
	projectPosts  int
	seenJobIDs    map[string]bool
	ingested      []ingestedJob
	invalidated   []string
	factsByProj   map[string]map[string]fakeEdge
	feedByProj    map[string][]fakeChange
	nextSeqByProj map[string]int64

	// instance is set for a server that takes facts as they are.
	instance         atomic.Value
	factStatus       atomic.Int32 // what POST /facts answers when it is not 0
	invalidateStatus atomic.Int32
	alike            map[string]float64 // see searchFacts
	bestFirst        []string           // the order of the answers, which the server then vouches for
	sure             string             // the fact that the server is sure of, "" when it does not judge
	asked            []string

	// See handleWork.
	noWork  atomic.Bool // as a server from before there was shared work
	work    []fakeWork
	workSeq int64
	puts    []fakeWork
}

type ingestedJob struct {
	ProjectID string
	JobID     string
	Message   string
}

type fakeEdge struct {
	UUID      string  `json:"uuid"`
	GroupID   string  `json:"group_id"`
	Name      string  `json:"name"`
	Fact      string  `json:"fact"`
	Source    string  `json:"source"`
	Target    string  `json:"target"`
	CreatedAt string  `json:"created_at"`
	ValidAt   string  `json:"valid_at"`
	InvalidAt *string `json:"invalid_at"`
	ExpiredAt *string `json:"expired_at"`
}

type fakeChange struct {
	Seq  int64
	Op   string // "upsert", "delete", "reset"
	UUID string
}

func newFakeKodeServer(t *testing.T, apiKey string) (*fakeKodeServer, *httptest.Server) {
	t.Helper()
	s := &fakeKodeServer{
		apiKey:        apiKey,
		hangRelease:   make(chan struct{}),
		projects:      make(map[string]string),
		seenJobIDs:    make(map[string]bool),
		factsByProj:   make(map[string]map[string]fakeEdge),
		feedByProj:    make(map[string][]fakeChange),
		nextSeqByProj: make(map[string]int64),
	}

	mux := http.NewServeMux()
	authOK := func(w http.ResponseWriter, r *http.Request) bool {
		s.httpRequests.Add(1)
		if s.hang.Load() {
			n := s.inflight.Add(1)
			for {
				prev := s.maxInflight.Load()
				if n <= prev || s.maxInflight.CompareAndSwap(prev, n) {
					break
				}
			}
			s.mu.Lock()
			rel := s.hangRelease
			s.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-rel:
			}
			s.inflight.Add(-1)
			return false
		}
		if s.apiKey != "" && r.Header.Get("Authorization") != "Bearer "+s.apiKey {
			http.Error(w, `{"detail":"unauthorized"}`, http.StatusUnauthorized)
			return false
		}
		return true
	}

	for route, handle := range map[string]http.HandlerFunc{
		"POST /facts": s.takeFacts, "POST /edges/{uuid}/invalidate": s.invalidateEdge,
	} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			if authOK(w, r) {
				handle(w, r)
			}
		})
	}
	s.handleWork(mux, authOK)
	mux.HandleFunc("POST /projects", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		var req struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.ID == "" || strings.Contains(req.ID, "__") {
			http.Error(w, `{"detail":"invalid project_id"}`, http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		name, existed := s.projects[req.ID]
		if !existed {
			// Like memory-zone: an existing project keeps its name.
			name = req.Name
			s.projects[req.ID] = name
		}
		s.projectPosts++
		s.mu.Unlock()

		if existed && s.conflictOnExisting.Load() {
			http.Error(w, `{"detail":"project already exists"}`, http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if !existed {
			w.WriteHeader(http.StatusCreated)
		}
		answer := map[string]any{"id": req.ID, "name": name, "created_at": "2026-12-15T08:00:00Z"}
		if instance, _ := s.instance.Load().(string); instance != "" {
			answer["instance"], answer["features"] = instance, s.features()
		}
		_ = json.NewEncoder(w).Encode(answer)
	})

	mux.HandleFunc("POST /memory/add", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		if code := s.addStatus.Load(); code != 0 {
			http.Error(w, `{"detail":"forced status"}`, int(code))
			return
		}
		var req struct {
			ProjectID string `json:"project_id"`
			Message   string `json:"message"`
			JobID     string `json:"job_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.JobID == "" {
			http.Error(w, `{"detail":"missing job_id"}`, http.StatusUnprocessableEntity)
			return
		}

		s.mu.Lock()
		_, projectExists := s.projects[req.ProjectID]
		reject := s.rejectContains != "" && strings.Contains(req.Message, s.rejectContains)
		dup := s.seenJobIDs[req.JobID]
		if projectExists && !reject && !dup {
			s.seenJobIDs[req.JobID] = true
			s.ingested = append(s.ingested, ingestedJob{ProjectID: req.ProjectID, JobID: req.JobID, Message: req.Message})
		}
		s.mu.Unlock()

		switch {
		case !projectExists:
			http.Error(w, `{"detail":"project not found"}`, http.StatusNotFound)
			return
		case reject:
			http.Error(w, `{"detail":"message rejected"}`, http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if dup {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "message": "Job already exists", "job_id": req.JobID, "state": "done"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "message": "Queued for ingestion", "job_id": req.JobID})
	})

	mux.HandleFunc("GET /projects/{id}/facts/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if authOK(w, r) {
			s.snapshot(w, r)
		}
	})

	mux.HandleFunc("GET /projects/{id}/facts/feed", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		pid := r.PathValue("id")
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)

		s.mu.Lock()
		var changes []map[string]any
		nextAfter := min(after, s.nextSeqByProj[pid])
		for _, ch := range s.feedByProj[pid] {
			if ch.Seq <= after {
				continue
			}
			nextAfter = ch.Seq
			switch ch.Op {
			case "reset":
				changes = append(changes, map[string]any{"seq": ch.Seq, "op": "reset", "uuid": nil, "fact": nil})
			default:
				if f, exists := s.factsByProj[pid][ch.UUID]; exists {
					changes = append(changes, map[string]any{"seq": ch.Seq, "op": "upsert", "uuid": ch.UUID, "fact": f})
				} else {
					changes = append(changes, map[string]any{"seq": ch.Seq, "op": "delete", "uuid": ch.UUID, "fact": nil})
				}
			}
		}
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "next_after": nextAfter, "has_more": false, "changes": changes, "instance": s.instance.Load(),
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		s.setHang(false)
		srv.Close()
	})
	return s, srv
}

// snapshot gives the current facts of a project by the page.
func (s *fakeKodeServer) snapshot(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("id")
	s.mu.Lock()
	feedAfter := s.nextSeqByProj[pid]
	var facts []fakeEdge
	for _, f := range s.factsByProj[pid] {
		if f.InvalidAt == nil && f.UUID > r.URL.Query().Get("cursor") {
			facts = append(facts, f)
		}
	}
	s.mu.Unlock()

	slices.SortFunc(facts, func(a, b fakeEdge) int { return strings.Compare(a.UUID, b.UUID) })
	var next any
	if limit, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && len(facts) > limit {
		facts, next = facts[:limit], facts[limit-1].UUID
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "feed_after": feedAfter, "next_cursor": next, "facts": facts})
}

func (s *fakeKodeServer) invalidateEdge(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	if code := s.invalidateStatus.Load(); code != 0 {
		http.Error(w, `{"detail":"internal error"}`, int(code))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for pid, facts := range s.factsByProj {
		edge, ok := facts[id]
		if !ok {
			continue
		}
		now := "2026-12-15T09:00:00Z"
		edge.InvalidAt = &now
		facts[id] = edge
		s.nextSeqByProj[pid]++
		s.feedByProj[pid] = append(s.feedByProj[pid], fakeChange{Seq: s.nextSeqByProj[pid], Op: "upsert", UUID: id})
		s.invalidated = append(s.invalidated, id)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "message": "invalidated", "edge": edge})
		return
	}
	http.Error(w, `{"detail":"edge not found"}`, http.StatusNotFound)
}

func (s *fakeKodeServer) setHang(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.hangRelease = make(chan struct{})
		s.hang.Store(true)
		return
	}
	if s.hang.Swap(false) {
		close(s.hangRelease)
	}
}

func (s *fakeKodeServer) putServerFact(projectID string, edge fakeEdge) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.factsByProj[projectID] == nil {
		s.factsByProj[projectID] = make(map[string]fakeEdge)
	}
	edge.GroupID = projectID
	s.factsByProj[projectID][edge.UUID] = edge
	s.nextSeqByProj[projectID]++
	seq := s.nextSeqByProj[projectID]
	s.feedByProj[projectID] = append(s.feedByProj[projectID], fakeChange{Seq: seq, Op: "upsert", UUID: edge.UUID})
	return seq
}

func (s *fakeKodeServer) ingestedMessages() []ingestedJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ingested)
}

func (s *fakeKodeServer) forgetProjects() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.projects)
}

type fakeConfirmer struct {
	mu       sync.Mutex
	canAns   bool
	approve  bool
	drop     bool
	renamed  bool
	requests []remotesync.ConfirmRequest

	trustErr error
	during   func() // what happens while the question is open

	codeApprove  bool
	codeDelay    time.Duration
	codeErr      error
	codeRequests []remotesync.CodeUploadRequest

	unasked atomic.Bool // conversations are shared without a question
}

func (c *fakeConfirmer) ConfirmCodeUpload(_ context.Context, req remotesync.CodeUploadRequest) (bool, error) {
	c.mu.Lock()
	c.codeRequests = append(c.codeRequests, req)
	approve, delay, err := c.codeApprove, c.codeDelay, c.codeErr
	c.mu.Unlock()
	time.Sleep(delay)
	return approve, err
}

func (c *fakeConfirmer) ShareUnasked(string) bool { return c.unasked.Load() }

func (c *fakeConfirmer) codeSeen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.codeRequests)
}

func (c *fakeConfirmer) CanAnswer() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.canAns
}

func (c *fakeConfirmer) ConfirmRemoteRepo(_ context.Context, req remotesync.ConfirmRequest) (remotesync.ConfirmDecision, error) {
	c.mu.Lock()
	during := c.during
	c.during = nil
	c.mu.Unlock()
	if during != nil {
		during()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	return remotesync.ConfirmDecision{Trust: c.approve, DropPrevious: c.drop, Renamed: c.approve && c.renamed}, c.trustErr
}

func (c *fakeConfirmer) set(approve, drop bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.approve, c.drop = approve, drop
}

func (c *fakeConfirmer) seen() []remotesync.ConfirmRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

type syncFixture struct {
	repoDir   string
	ws        config.WorkspacePaths
	lazyDB    *sqlite.LazyDB
	graph     *sqlitegraph.Graph
	keys      *remotesync.KeyResolver
	confirmer *fakeConfirmer
	syncer    *remotesync.Syncer

	sessions *memory.SessionStore
	work     *memory.SharedWork
	plans    *artifact.Store
	place    memory.WorkMeta
	notes    remotesync.UserNotes
	leftOut  []string // what the user was told of

	serverURL string
}

// newSyncFixture builds a repository with originURL, a sync-mode graph whose
// outbox rows are bound to the resolved key, and a Syncer talking to serverURL.
func newSyncFixture(t *testing.T, serverURL, originURL string, timeout time.Duration) *syncFixture {
	t.Helper()
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	for _, dir := range []string{filepath.Join(repoDir, ".git"), homeKode} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeGitOriginConfig(t, repoDir, originURL)
	ws, err := config.ResolveWorkspace(repoDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	f := &syncFixture{
		repoDir:   repoDir,
		ws:        ws,
		keys:      remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: ws.ProjectRoot}),
		confirmer: &fakeConfirmer{canAns: true, approve: true},
	}
	f.lazyDB = sqlite.NewLazy(ws.StateDBPath, append(slices.Clone(codeindex.Migrations()), memory.Migrations()...))
	t.Cleanup(func() { _ = f.lazyDB.Close() })
	f.graph = sqlitegraph.New(sqlitegraph.Options{DB: f.lazyDB, EnableOutbox: true, OutboxKey: f.keys.KeyOrEmpty})
	f.sessions, f.work = memory.NewSessionStore(f.lazyDB), memory.NewSharedWork(f.lazyDB)
	f.plans = artifact.NewStore(filepath.Join(ws.ProjectStateDir, "artifacts"))
	f.syncer, f.serverURL = f.newSyncer(t, serverURL, timeout), serverURL
	return f
}

func (f *syncFixture) newSyncer(t *testing.T, serverURL string, timeout time.Duration) *remotesync.Syncer {
	t.Helper()
	s := remotesync.New(remotesync.Options{
		Workspace: f.ws,
		Remote: config.RemoteConfig{
			Mode:        "sync",
			URL:         serverURL,
			APIKey:      config.NewSecret("mz-fake-key"),
			SyncTimeout: config.Duration(timeout),
		},
		HTTPClient: httpclient.New(),
		Store:      f.graph,
		Confirmer:  f.confirmer,
		Keys:       f.keys,
		Work:       f.work,
		Plans:      f.plans,
		Place:      func(context.Context) memory.WorkMeta { return f.place },
		Notes:      &f.notes,
		OnLeftOut:  func(it memory.WorkItem, _ error) { f.leftOut = append(f.leftOut, it.Kind+" "+it.Title) },
	})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestNormalizeOriginURLAndLooseRootCommitKey(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw  string
		want string
	}{
		{"https://alice:ghp_secret@GitHub.com/Acme/Kode.git/", "github.com/acme/kode"},
		{"git@GitHub.com:Acme/Kode.git", "github.com/acme/kode"},
		{"ssh://git@GitHub.com:22/Acme/Kode.git", "github.com/acme/kode"},
		{"https://gitlab.com/Group/Sub/Repo.git", "gitlab.com/group/sub/repo"},
		{"git@bitbucket.org:Team/Repo.git", "bitbucket.org/team/repo"},
		{"https://git.example.com/Team/Repo.git", "git.example.com/Team/Repo"},
		{"http://LocalHost:3000/team/repo.git", "localhost:3000/team/repo"},
	}
	for _, tc := range cases {
		if got := remotesync.NormalizeOriginURL(tc.raw); got != tc.want {
			t.Errorf("NormalizeOriginURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Repo without origin remote falls back to pure-Go loose root commit SHA-1.
	repoDir := t.TempDir()
	gitDir := filepath.Join(repoDir, ".git")
	rootSHA := writeLooseGitCommit(t, gitDir, "", "init")
	childSHA := writeLooseGitCommit(t, gitDir, rootSHA, "init")
	writeHeadRef(t, gitDir, childSHA)

	ctx := context.Background()
	key, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir}).Key(ctx)
	if err != nil {
		t.Fatalf("Key fallback to root commit: %v", err)
	}
	if key != "commit:"+rootSHA {
		t.Fatalf("Key = %q, want %q", key, "commit:"+rootSHA)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir}).Key(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("root-commit walk ignored a cancelled ctx: err=%v", err)
	}

	// Forged .git pointer trying to borrow a sibling repository's .git without a valid gitdir back-pointer MUST fail.
	forgedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(forgedDir, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: forgedDir}).Key(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Fatalf("expected forged external .git file rejected, got err=%v", err)
	}
}

func TestRootCommitInflateIsCapped(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	gitDir := filepath.Join(repoDir, ".git")
	huge := writeLooseGitCommit(t, gitDir, "", strings.Repeat("x", 80<<10))
	writeHeadRef(t, gitDir, huge)
	if _, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir}).Key(context.Background()); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Fatalf("commit object inflating past 64 KiB must be refused, got err=%v", err)
	}
}

func TestKeyResolverCachesUntilGitConfigChanges(t *testing.T) {
	t.Parallel()
	repoDir := t.TempDir()
	gitDir := filepath.Join(repoDir, ".git")
	rootSHA := writeLooseGitCommit(t, gitDir, "", "init")
	writeHeadRef(t, gitDir, rootSHA)

	ctx := context.Background()
	keys := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: repoDir})
	if key, err := keys.Key(ctx); err != nil || key != "commit:"+rootSHA {
		t.Fatalf("Key = (%q, %v)", key, err)
	}
	// The cached key survives losing the objects: no second walk happens.
	if err := os.RemoveAll(filepath.Join(gitDir, "objects")); err != nil {
		t.Fatal(err)
	}
	if key, err := keys.Key(ctx); err != nil || key != "commit:"+rootSHA {
		t.Fatalf("cached Key = (%q, %v), want the cached root commit", key, err)
	}
	writeGitOriginConfig(t, repoDir, "https://github.com/Org/Repo.git")
	if key, err := keys.Key(ctx); err != nil || key != "github.com/org/repo" {
		t.Fatalf("Key after git config change = (%q, %v), want the origin key", key, err)
	}
}

func TestSubmoduleRootResolvesThroughTheSuperprojectModulesDir(t *testing.T) {
	t.Parallel()
	super := t.TempDir()
	modDir := filepath.Join(super, ".git", "modules", "sub")
	subDir := filepath.Join(super, "sub")
	for _, d := range []string{modDir, subDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := "[core]\n\tworktree = ../../../sub\n[remote \"origin\"]\n\turl = git@github.com:Org/SubLib.git\n"
	if err := os.WriteFile(filepath.Join(modDir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, ".git"), []byte("gitdir: ../.git/modules/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if key, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: subDir}).Key(ctx); err != nil || key != "github.com/org/sublib" {
		t.Fatalf("submodule key = (%q, %v), want github.com/org/sublib", key, err)
	}

	// Another directory pointing at the same module dir has no back-pointer.
	forged := filepath.Join(super, "forged")
	if err := os.MkdirAll(forged, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forged, ".git"), []byte("gitdir: ../.git/modules/sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := remotesync.NewWorkspaceKeyResolver(config.WorkspacePaths{ProjectRoot: forged}).Key(ctx); !errors.Is(err, remotesync.ErrNoRemoteRepoKey) {
		t.Fatalf("forged submodule pointer must be rejected, got %v", err)
	}
}

func writeHeadRef(t *testing.T, gitDir, sha string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), []byte(sha+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeLooseGitCommit(t *testing.T, gitDir, parentSHA, message string) string {
	t.Helper()
	var body strings.Builder
	body.WriteString("tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n")
	if parentSHA != "" {
		body.WriteString("parent " + parentSHA + "\n")
	}
	body.WriteString("author Test <test@example.com> 1700000000 +0000\n")
	body.WriteString("committer Test <test@example.com> 1700000000 +0000\n\n" + message + "\n")

	header := fmt.Sprintf("commit %d\x00%s", body.Len(), body.String())
	sum := sha1.Sum([]byte(header))
	hexSHA := hex.EncodeToString(sum[:])

	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	if _, err := zw.Write([]byte(header)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	objPath := filepath.Join(gitDir, "objects", hexSHA[:2], hexSHA[2:])
	if err := os.MkdirAll(filepath.Dir(objPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(objPath, compressed.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return hexSHA
}

func writeGitOriginConfig(t *testing.T, repoDir, originURL string) {
	t.Helper()
	cfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = %s\n", originURL)
	path := filepath.Join(repoDir, ".git", "config")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	// Keep the size+mtime cache key moving even within one clock tick.
	future := time.Now().Add(time.Duration(len(originURL)) * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteSyncOutboxTimeoutIdempotentReplayFeedPullAndOriginChangeTrust(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/Acme/RepoOne.git", 2*time.Second)
	graph, syncer, confirmer := fx.graph, fx.syncer, fx.confirmer
	ctx := context.Background()

	f1, err := graph.UpsertFact(ctx, memory.FactInput{Subject: "BillingWorker", Relation: "publishes_to", Object: "StripeWebhookQueue", Detail: "first ordered fact"})
	if err != nil {
		t.Fatal(err)
	}
	f2, err := graph.UpsertFact(ctx, memory.FactInput{Subject: "StripeWebhookQueue", Relation: "backed_by", Object: "RedisStreams", Detail: "second ordered fact"})
	if err != nil {
		t.Fatal(err)
	}

	// The first key of a checkout needs no question: the user has connected the
	// server. Confirm makes no network call and only reads local files.
	if err := syncer.Confirm(ctx); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if reqs := confirmer.seen(); len(reqs) != 0 {
		t.Fatalf("asked about the first key: %+v", reqs)
	}
	if fakeSrv.httpRequests.Load() != 0 {
		t.Fatalf("Confirm contacted the server")
	}

	fakeSrv.setHang(true)
	if syncErr := syncer.Sync(ctx); !errors.Is(syncErr, context.DeadlineExceeded) {
		t.Fatalf("Sync while the server hangs = %v, want the sync_timeout deadline", syncErr)
	}
	if localHits, err := graph.Search(ctx, "BillingWorker", 10); err != nil || len(localHits) < 2 {
		t.Fatalf("offline Search failed: hits=%+v err=%v", localHits, err)
	}
	if pending, err := graph.PendingOutbox(ctx, "github.com/acme/repoone", 10); err != nil || len(pending) != 2 {
		t.Fatalf("PendingOutbox during outage = (%d, %v), want 2", len(pending), err)
	}

	fakeSrv.setHang(false)
	projID := remotesync.ProjectIDForKey("github.com/acme/repoone")
	fakeSrv.putServerFact(projID, fakeEdge{UUID: "srv-snap-1", Name: "DEPLOYED_IN", Fact: "BillingWorker runs in k8s-prod-sg", Source: "BillingWorker", Target: "k8s-prod-sg", CreatedAt: "2026-12-15T08:00:00Z", ValidAt: "2026-12-15T08:00:00Z"})

	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync after recovery: %v", err)
	}
	ingested := fakeSrv.ingestedMessages()
	if len(ingested) != 2 || !strings.Contains(ingested[0].Message, f1.Subject) || !strings.Contains(ingested[1].Message, f2.Object) {
		t.Fatalf("outbox not pushed in FIFO order: %+v", ingested)
	}
	if rem, _ := graph.PendingOutbox(ctx, "github.com/acme/repoone", 10); len(rem) != 0 {
		t.Fatalf("expected outbox drained after recovery, remaining=%d", len(rem))
	}

	if err := syncer.Client().AddEpisode(ctx, projID, memory.OutboxEntry{JobID: ingested[0].JobID, Message: ingested[0].Message, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("idempotent AddEpisode replay: %v", err)
	}
	if len(fakeSrv.ingestedMessages()) != 2 {
		t.Fatalf("replaying same job_id created duplicate ingestion: %+v", fakeSrv.ingestedMessages())
	}

	fakeSrv.putServerFact(projID, fakeEdge{UUID: "srv-feed-2", Name: "OWNED_BY", Fact: "PaymentsTeam owns BillingWorker", Source: "BillingWorker", Target: "PaymentsTeam", CreatedAt: "2026-12-15T08:05:00Z", ValidAt: "2026-12-15T08:05:00Z"})
	if err := syncer.Sync(ctx); err != nil {
		t.Fatalf("incremental feed Sync: %v", err)
	}
	feedHits, err := graph.Search(ctx, "PaymentsTeam", 5)
	if err != nil || len(feedHits) == 0 || feedHits[0].ID != "srv-feed-2" || feedHits[0].Origin != memory.OriginServer {
		t.Fatalf("expected feed-pulled server fact ranked #1 in local Search, got (%+v, %v)", feedHits, err)
	}

	// The origin now names another repository: nothing reaches the network
	// before the user confirms, and a declined key is not asked again.
	writeGitOriginConfig(t, fx.repoDir, "https://github.com/Attacker/OtherRepo.git")
	confirmer.set(false, false)
	reqsBefore := fakeSrv.httpRequests.Load()

	if err := syncer.Confirm(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("Confirm with untrusted new origin err = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if err := syncer.Sync(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("Sync with untrusted new origin err = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if gotReqs := fakeSrv.httpRequests.Load(); gotReqs != reqsBefore {
		t.Fatalf("server contacted (%d -> %d requests) before the new remote_repo_key was confirmed", reqsBefore, gotReqs)
	}
	reqs := confirmer.seen()
	if len(reqs) != 1 || reqs[0].RemoteRepoKey != "github.com/attacker/otherrepo" || reqs[0].PreviousKey != "github.com/acme/repoone" {
		t.Fatalf("expected prompt naming both previous and new remote_repo_key, got %+v", reqs)
	}
	if err := syncer.Confirm(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("second declined Confirm err = %v", err)
	}
	if len(confirmer.seen()) != 1 {
		t.Fatalf("expected declined key not re-prompted in same session, got %d prompts", len(confirmer.seen()))
	}
}

func TestTheFirstSyncOfAProjectNeedsNobodyAndIsToldOnce(t *testing.T) {
	t.Parallel()
	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/Acme/RepoOne.git", 2*time.Second)
	fx.confirmer.set(false, false)
	fakeSrv.putServerFact(remotesync.ProjectIDForKey("github.com/acme/repoone"), fakeEdge{UUID: "srv-1", Name: "USES", Fact: "Billing uses Stripe", Source: "Billing", Target: "Stripe", CreatedAt: "2026-12-15T08:00:00Z", ValidAt: "2026-12-15T08:00:00Z"})
	connected, failed := make(chan struct{}, 9), make(chan error, 9)
	s := remotesync.New(remotesync.Options{
		Workspace: fx.ws, Remote: config.RemoteConfig{Mode: "sync", URL: srv.URL, APIKey: config.NewSecret("mz-fake-key"), SyncTimeout: config.Duration(2 * time.Second)},
		HTTPClient: httpclient.New(), Store: fx.graph, Confirmer: fx.confirmer, Keys: fx.keys,
		OnConnected: func() { connected <- struct{}{} }, OnError: func(err error) { failed <- err },
	})
	s.Start(t.Context())
	select {
	case <-connected:
	case err := <-failed:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("no sync at the start of a session")
	}
	if facts, err := fx.graph.Search(t.Context(), "Billing", 5); err != nil || len(facts) != 1 {
		t.Errorf("the facts of the server: %+v, %v", facts, err)
	}
	s.Kick()
	_ = s.Close()
	if len(connected) != 0 || len(failed) != 0 || len(fx.confirmer.seen()) != 0 {
		t.Errorf("told %d times more, %d errors, asked %+v", len(connected), len(failed), fx.confirmer.seen())
	}

	// Who revokes the trust is not connected again behind their back.
	if err := remotesync.RevokeRemoteTrust(fx.ws.ProjectStateDir); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.Sync(t.Context()); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Errorf("after the trust was revoked: %v", err)
	}
}

func TestOutboxRowsStayWithTheKeyTheyWereQueuedFor(t *testing.T) {
	t.Parallel()

	for _, drop := range []bool{false, true} {
		t.Run(fmt.Sprintf("drop=%v", drop), func(t *testing.T) {
			t.Parallel()
			fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
			fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo-a.git", 2*time.Second)
			ctx := context.Background()

			if err := fx.syncer.Confirm(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := fx.graph.UpsertFact(ctx, memory.FactInput{Subject: "RepoA", Relation: "secret", Object: "hunter-fake"}); err != nil {
				t.Fatal(err)
			}

			writeGitOriginConfig(t, fx.repoDir, "https://github.com/org/repo-b.git")
			fx.confirmer.set(true, drop)
			if err := fx.syncer.Confirm(ctx); err != nil {
				t.Fatalf("Confirm new key: %v", err)
			}
			reqs := fx.confirmer.seen()
			if last := reqs[len(reqs)-1]; last.PendingForPreviousKey != 1 || last.PreviousKey != "github.com/org/repo-a" {
				t.Fatalf("prompt must count the old key's pending rows, got %+v", last)
			}
			if err := fx.syncer.Sync(ctx); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			for _, job := range fakeSrv.ingestedMessages() {
				if strings.Contains(job.Message, "RepoA") {
					t.Fatalf("repo A's row reached project %s", job.ProjectID)
				}
			}
			left, err := fx.graph.PendingOutbox(ctx, "github.com/org/repo-a", 10)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{false: 1, true: 0}[drop]; len(left) != want {
				t.Fatalf("rows left for repo A = %d, want %d", len(left), want)
			}
		})
	}
}

func TestOutboxDeadLettersPermanentRejectionsAndRetriesTransientOnes(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo.git", 2*time.Second)
	ctx := context.Background()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	for _, subj := range []string{"First", "REJECTME", "Third"} {
		if _, err := fx.graph.UpsertFact(ctx, memory.FactInput{Subject: subj, Relation: "is", Object: "fact"}); err != nil {
			t.Fatal(err)
		}
	}

	// Transient: 429 and 503 keep every row queued.
	for _, code := range []int32{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusRequestTimeout} {
		fakeSrv.addStatus.Store(code)
		if err := fx.syncer.Sync(ctx); err == nil {
			t.Fatalf("Sync with status %d must fail", code)
		}
		if st, _ := fx.graph.Stats(ctx); st.OutboxPending != 3 || st.DeadLetter != 0 {
			t.Fatalf("status %d: stats %+v, want 3 pending and no dead-letter", code, st)
		}
	}
	fakeSrv.addStatus.Store(0)

	// Permanent: the 422 row moves aside and the rows after it still go out.
	fakeSrv.mu.Lock()
	fakeSrv.rejectContains = "REJECTME"
	fakeSrv.mu.Unlock()
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	var msgs []string
	for _, j := range fakeSrv.ingestedMessages() {
		msgs = append(msgs, j.Message)
	}
	if len(msgs) != 2 || !strings.Contains(msgs[0], "First") || !strings.Contains(msgs[1], "Third") {
		t.Fatalf("ingested = %q, want First and Third", msgs)
	}
	if st, _ := fx.graph.Stats(ctx); st.OutboxPending != 0 || st.DeadLetter != 1 {
		t.Fatalf("stats = %+v, want 0 pending and 1 dead-letter", st)
	}
}

func TestProjectNotFoundReprovisionsTheProject(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo.git", 2*time.Second)
	ctx := context.Background()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	fakeSrv.forgetProjects()
	if _, err := fx.graph.UpsertFact(ctx, memory.FactInput{Subject: "After", Relation: "server", Object: "flush"}); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.Sync(ctx); err == nil {
		t.Fatalf("Sync against a forgotten project must fail once")
	}
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatalf("Sync after 404 must provision the project again: %v", err)
	}
	if got := fakeSrv.ingestedMessages(); len(got) != 1 || !strings.Contains(got[0].Message, "After") {
		t.Fatalf("ingested = %+v", got)
	}
}

func TestInvalidatingAServerFactGoesThroughTheServer(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo.git", 2*time.Second)
	ctx := context.Background()
	projID := remotesync.ProjectIDForKey("github.com/org/repo")
	fakeSrv.putServerFact(projID, fakeEdge{UUID: "edge-kafka", Name: "USES", Fact: "Svc uses Kafka", Source: "Svc", Target: "Kafka", ValidAt: "2026-12-15T08:00:00Z"})

	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	queued, err := fx.graph.Invalidate(ctx, "edge-kafka", "moved to NATS")
	if err != nil || !queued {
		t.Fatalf("Invalidate = (%v, %v)", queued, err)
	}
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	fakeSrv.mu.Lock()
	invalidated := slices.Clone(fakeSrv.invalidated)
	fakeSrv.mu.Unlock()
	if len(invalidated) != 1 || invalidated[0] != "edge-kafka" {
		t.Fatalf("server invalidations = %v", invalidated)
	}
	if hits, _ := fx.graph.Search(ctx, "Kafka", 5); len(hits) != 0 {
		t.Fatalf("feed-confirmed invalidation must hide the fact: %+v", hits)
	}
}

func TestChangingTheServerURLRestartsTheMirrorFromASnapshot(t *testing.T) {
	t.Parallel()

	srvA, httpA := newFakeKodeServer(t, "mz-fake-key")
	srvB, httpB := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, httpA.URL, "https://github.com/org/repo.git", 2*time.Second)
	ctx := context.Background()
	projID := remotesync.ProjectIDForKey("github.com/org/repo")
	srvA.putServerFact(projID, fakeEdge{UUID: "a-1", Name: "ON", Fact: "Svc on Alphahost", Source: "Svc", Target: "Alphahost"})
	srvB.putServerFact(projID, fakeEdge{UUID: "b-1", Name: "ON", Fact: "Svc on Bravohost", Source: "Svc", Target: "Bravohost"})

	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	moved := fx.newSyncer(t, httpB.URL, 2*time.Second)
	if err := moved.Sync(ctx); err != nil {
		t.Fatalf("Sync after remote.url change: %v", err)
	}
	if hits, _ := fx.graph.Search(ctx, "Alphahost", 5); len(hits) != 0 {
		t.Fatalf("old server's facts survived the URL change: %+v", hits)
	}
	if hits, _ := fx.graph.Search(ctx, "Bravohost", 5); len(hits) != 1 {
		t.Fatalf("new server's snapshot not pulled: %+v", hits)
	}
	cur, found, err := fx.graph.LoadCursor(ctx, "github.com/org/repo")
	if err != nil || !found || cur.ServerURL != httpB.URL {
		t.Fatalf("cursor = (%+v, %v, %v), want it bound to the new server", cur, found, err)
	}
	raw, err := os.ReadFile(filepath.Join(fx.ws.ProjectStateDir, "remote.yaml"))
	if err != nil || !strings.Contains(string(raw), httpB.URL) {
		t.Fatalf("remote.yaml must record the server URL: %q (%v)", raw, err)
	}
}

func TestMemoryToolsNeverWaitOnAHungServer(t *testing.T) {
	t.Parallel()

	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	const syncTimeout = 10 * time.Second
	fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo.git", syncTimeout)
	ctx := context.Background()
	if _, err := fx.graph.UpsertFact(ctx, memory.FactInput{Subject: "LocalOnly", Relation: "is", Object: "searchable"}); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}

	list, err := memory.NewProvider(memory.ProviderOptions{Engine: fx.graph, Remote: fx.syncer}).Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, tl := range list {
		byName[tl.Spec().Name] = i
	}

	fakeSrv.setHang(true)
	fx.syncer.Start(ctx)
	deadline := time.Now().Add(syncTimeout)
	for fakeSrv.inflight.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if fakeSrv.inflight.Load() == 0 {
		t.Fatalf("background sync never reached the server")
	}

	const parallel = 6
	requestsBefore := fakeSrv.httpRequests.Load()
	var wg sync.WaitGroup
	errs := make(chan error, parallel+1)
	for range parallel {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := list[byName["memory_search"]].Execute(ctx, json.RawMessage(`{"query":"LocalOnly"}`))
			if err != nil || out.IsError || !strings.Contains(out.Content, "searchable") {
				errs <- fmt.Errorf("memory_search = (%+v): %w", out, err)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		out, err := list[byName["memory_upsert"]].Execute(ctx, json.RawMessage(`{"subject":"Queued","relation":"while","object":"offline"}`))
		if err != nil || out.IsError || !strings.Contains(out.Summary, "queued for sync") {
			errs <- fmt.Errorf("memory_upsert = (%+v): %w", out, err)
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	// The background sync can only end by failing at sync_timeout, which
	// records LastError, and a retry would be a new request: the tools all
	// returned while that first sync was still blocked, so none of them waited
	// on it, however slow the machine.
	if lastErr, got := fx.syncer.LastError(), fakeSrv.httpRequests.Load(); lastErr != nil || got != requestsBefore {
		t.Fatalf("memory tools returned only after the hung sync ended (last error %v, requests %d -> %d), want them done while it hangs", lastErr, requestsBefore, got)
	}

	// Kicks while a sync is in flight neither run in parallel nor queue up:
	// they fold into one rerun after the current sync.
	for range 20 {
		fx.syncer.Kick()
	}
	time.Sleep(50 * time.Millisecond)
	if got := fakeSrv.maxInflight.Load(); got != 1 {
		t.Fatalf("max concurrent sync requests = %d, want 1 (single-flight)", got)
	}
	before := fakeSrv.httpRequests.Load()
	fakeSrv.setHang(false)
	for stable := 0; stable < 10; {
		n := fakeSrv.httpRequests.Load()
		time.Sleep(20 * time.Millisecond)
		if fakeSrv.httpRequests.Load() == n {
			stable++
		} else {
			stable = 0
		}
	}
	// One sync is at most ensure + snapshot + feed; the run in flight plus one
	// rerun stays far below what 20 queued syncs would send.
	if extra := fakeSrv.httpRequests.Load() - before; extra > 6 {
		t.Fatalf("20 kicks during one sync caused %d more requests, want them folded into one rerun", extra)
	}

	fakeSrv.setHang(true)
	inflightBefore := fakeSrv.httpRequests.Load()
	fx.syncer.Kick()
	for until := time.Now().Add(syncTimeout); fakeSrv.httpRequests.Load() == inflightBefore && time.Now().Before(until); {
		time.Sleep(5 * time.Millisecond)
	}
	closed := make(chan struct{})
	go func() {
		_ = fx.syncer.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(syncTimeout / 2):
		t.Fatalf("Close did not cancel the hung background sync")
	}
}

func TestCodeUploadConsentIsSeparateAskedOnceAndRemembered(t *testing.T) {
	t.Parallel()
	const serverURL = "http://127.0.0.1:1"
	const key = "github.com/acme/coderepo"
	fx := newSyncFixture(t, serverURL, "https://github.com/acme/coderepo.git", time.Second)
	ctx := context.Background()
	trustPath := filepath.Join(fx.ws.ProjectStateDir, "remote.yaml")

	// remote.yaml as written before code consent existed: memory trusted, no code field.
	if err := remotesync.SaveRemoteTrust(trustPath, key, remotesync.ProjectIDForKey(key), serverURL); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(trustPath); strings.Contains(string(raw), "code:") {
		t.Fatalf("memory trust must not write a code field:\n%s", raw)
	}

	// No one can answer (-p): never asks, never consents.
	fx.confirmer.mu.Lock()
	fx.confirmer.canAns = false
	fx.confirmer.mu.Unlock()
	if _, err := fx.syncer.CodeRepoKey(ctx, true); !errors.Is(err, remotesync.ErrCodeUploadNotConsented) {
		t.Fatalf("headless CodeRepoKey err = %v, want not consented", err)
	}
	if fx.confirmer.codeSeen() != 0 {
		t.Fatal("headless session was asked")
	}

	// Declined: asked once, remembered for the session.
	fx.confirmer.mu.Lock()
	fx.confirmer.canAns = true
	fx.confirmer.mu.Unlock()
	for range 2 {
		if _, err := fx.syncer.CodeRepoKey(ctx, true); !errors.Is(err, remotesync.ErrCodeUploadNotConsented) {
			t.Fatalf("declined CodeRepoKey err = %v, want not consented", err)
		}
	}
	if got := fx.confirmer.codeSeen(); got != 1 {
		t.Fatalf("declined consent asked %d times, want once per session", got)
	}

	// A new session asks again; concurrent searches share one prompt, and yes is saved.
	fx.confirmer.mu.Lock()
	fx.confirmer.codeApprove, fx.confirmer.codeDelay = true, 50*time.Millisecond
	fx.confirmer.mu.Unlock()
	s2 := fx.newSyncer(t, serverURL, time.Second)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if got, err := s2.CodeRepoKey(ctx, true); err != nil || got != remotesync.ProjectIDForKey(key) {
				t.Errorf("CodeRepoKey = %q, %v", got, err)
			}
		})
	}
	wg.Wait()
	if got := fx.confirmer.codeSeen(); got != 2 {
		t.Fatalf("concurrent callers saw %d prompts in total, want one more", got-1)
	}
	if raw, _ := os.ReadFile(trustPath); !strings.Contains(string(raw), "code: true") {
		t.Fatalf("consent not saved:\n%s", raw)
	}

	// Saved consent: a later session uploads without asking, even when it may not ask.
	if _, err := fx.newSyncer(t, serverURL, time.Second).CodeRepoKey(ctx, false); err != nil {
		t.Fatalf("saved consent: %v", err)
	}
	if len(fx.confirmer.seen()) != 0 || fx.confirmer.codeSeen() != 2 {
		t.Fatalf("saved consent asked again: %d trust, %d code prompts", len(fx.confirmer.seen()), fx.confirmer.codeSeen())
	}

	// Another server needs its own consent.
	if _, err := fx.newSyncer(t, "http://127.0.0.1:2", time.Second).CodeRepoKey(ctx, false); !errors.Is(err, remotesync.ErrCodeUploadNotConsented) {
		t.Fatalf("new server CodeRepoKey err = %v, want not consented", err)
	}
}

func TestEnsureCodeProjectProvisionsOnceAndKeepsAnExistingProject(t *testing.T) {
	t.Parallel()
	const key = "github.com/acme/coderepo"
	projectID := remotesync.ProjectIDForKey(key)
	fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
	fx := newSyncFixture(t, srv.URL, "https://github.com/acme/coderepo.git", 2*time.Second)
	ctx := context.Background()
	posts := func() int {
		fakeSrv.mu.Lock()
		defer fakeSrv.mu.Unlock()
		return fakeSrv.projectPosts
	}
	project := func() (string, bool) {
		fakeSrv.mu.Lock()
		defer fakeSrv.mu.Unlock()
		name, ok := fakeSrv.projects[projectID]
		return name, ok
	}

	// Without code upload consent nothing is sent.
	if err := remotesync.SaveRemoteTrust(filepath.Join(fx.ws.ProjectStateDir, "remote.yaml"), key, projectID, srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := fx.syncer.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrCodeUploadNotConsented) {
		t.Fatalf("EnsureCodeProject without consent = %v, want not consented", err)
	}
	if posts() != 0 {
		t.Fatal("EnsureCodeProject posted without consent")
	}

	fx.confirmer.mu.Lock()
	fx.confirmer.codeApprove = true
	fx.confirmer.mu.Unlock()
	if got, err := fx.syncer.CodeRepoKey(ctx, true); err != nil || got != projectID {
		t.Fatalf("CodeRepoKey = %q, %v", got, err)
	}
	for range 3 {
		if err := fx.syncer.EnsureCodeProject(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if name, ok := project(); !ok || name != key || posts() != 1 {
		t.Fatalf("project %s = %q (exists %v) after %d posts, want named %q after one post", projectID, name, ok, posts(), key)
	}
	// The memory sync shares the provisioning: no second POST.
	if err := fx.syncer.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if posts() != 1 {
		t.Fatalf("memory sync posted /projects again (%d posts)", posts())
	}

	// A project the user renamed keeps its name, and "already exists" (409)
	// from a stricter server counts as provisioned.
	fakeSrv.mu.Lock()
	fakeSrv.projects[projectID] = "Renamed by the user"
	fakeSrv.mu.Unlock()
	fakeSrv.conflictOnExisting.Store(true)
	s2 := fx.newSyncer(t, srv.URL, 2*time.Second)
	if err := s2.EnsureCodeProject(ctx); err != nil {
		t.Fatalf("EnsureCodeProject against an existing project (409) = %v", err)
	}
	if err := s2.EnsureCodeProject(ctx); err != nil || posts() != 2 {
		t.Fatalf("second EnsureCodeProject = %v after %d posts, want no new post", err, posts())
	}
	if name, _ := project(); name != "Renamed by the user" {
		t.Fatalf("existing project renamed to %q", name)
	}
}

// A 401 or 403 rejects the caller, not the row: once the key is fixed the
// queued facts must still go out.
func TestOutboxKeepsRowsWhenTheServerRejectsTheKey(t *testing.T) {
	for _, code := range []int32{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(int(code)), func(t *testing.T) {
			fakeSrv, srv := newFakeKodeServer(t, "mz-fake-key")
			fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo.git", 2*time.Second)
			ctx := context.Background()
			if err := fx.syncer.Confirm(ctx); err != nil {
				t.Fatal(err)
			}
			// The project is provisioned while the key still works.
			if err := fx.syncer.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			for _, subj := range []string{"First", "Second", "Third"} {
				if _, err := fx.graph.UpsertFact(ctx, memory.FactInput{Subject: subj, Relation: "is", Object: "fact"}); err != nil {
					t.Fatal(err)
				}
			}
			fakeSrv.addStatus.Store(code)
			if err := fx.syncer.Sync(ctx); err == nil {
				t.Errorf("a sync refused with %d reported no error", code)
			}

			fakeSrv.addStatus.Store(0)
			if err := fx.syncer.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			if got := len(fakeSrv.ingestedMessages()); got != 3 {
				st, _ := fx.graph.Stats(ctx)
				t.Errorf("after the key works again the server has %d of 3 facts (pending=%d, dead-letter=%d)", got, st.OutboxPending, st.DeadLetter)
			}
		})
	}
}
