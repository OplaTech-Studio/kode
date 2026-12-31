package codeindex_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func newTestStore(t *testing.T) *codeindex.Store {
	t.Helper()
	lazyDB := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), codeindex.Migrations())
	t.Cleanup(func() { _ = lazyDB.Close() })
	return codeindex.NewStore(lazyDB)
}

// newTestIndexer indexes workDir into store. opts.Workspace, WorkspaceRoot and
// Store are filled in; the Indexer is closed when the test ends.
func newTestIndexer(t *testing.T, store *codeindex.Store, workDir string, opts codeindex.IndexerOptions) (*codeindex.Indexer, config.WorkspacePaths) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	homeKode := filepath.Join(home, ".kode")
	for _, d := range []string{workDir, homeKode} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := config.ResolveWorkspace(workDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = home
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	opts.Workspace = ws
	opts.WorkspaceRoot = root
	opts.Store = store
	idx := codeindex.NewIndexer(opts)
	t.Cleanup(func() { _ = idx.Close() })
	return idx, ws
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func indexedPaths(t *testing.T, store *codeindex.Store, worktree string) []string {
	t.Helper()
	hashes, err := store.FileHashes(context.Background(), worktree)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(hashes))
}

// waitForEmbeddings waits until background embedding has no pending chunk.
func waitForEmbeddings(t *testing.T, idx *codeindex.Indexer) codeindex.IndexStatus {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		st, err := idx.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if st.Chunks > 0 && st.PendingEmbeddings == 0 {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("embeddings still pending: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func unitVector(string) []float32 { return []float32{1, 0, 0} }

func TestSyncSkipsSecretsGitExcludesAndUnprintableNames(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	idx, ws := newTestIndexer(t, store, work, codeindex.IndexerOptions{})
	writeTree(t, work, map[string]string{
		"main.go":                 "package main\n",
		"id_utils.go":             "package main\n",
		".env":                    "API_TOKEN=s3cr3t\n",
		".env.local":              "API_TOKEN=s3cr3t\n",
		"config/.npmrc":           "//registry/:_authToken=s3cr3t\n",
		"certs/server.pem":        "-----BEGIN PRIVATE KEY-----\n",
		"certs/tls.KEY":           "key\n",
		"keys/id_ed25519":         "-----BEGIN OPENSSH PRIVATE KEY-----\n",
		"keys/id_ed25519.pub":     "ssh-ed25519 AAAA\n",
		"aws_credentials.json":    "{}\n",
		".aws/credentials":        "[default]\n",
		"auth/aws_credentials.go": "package auth\n",
		"auth/credentials.go":     "package auth\n",
		"local-only.txt":          "excluded by info/exclude\n",
		"global-secret.txt":       "excluded by core.excludesFile\n",
		"evil\x1b[2Jname.go":      "package main\n",
		"bidi\u202egod.go":        "package main\n",
		".git/info/exclude":       "local-only.txt\n",
		"nested/.netrc":           "machine x password s3cr3t\n",
		"nested/.git-credentials": "https://u:s3cr3t@host\n",
	})
	writeTree(t, ws.UserHomeDir, map[string]string{
		".gitconfig":    "[core]\n\texcludesFile = ~/global-ignore\n",
		"global-ignore": "global-secret.txt\n",
	})

	if _, err := idx.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	want := []string{"auth/aws_credentials.go", "id_utils.go", "main.go"}
	if got := indexedPaths(t, store, ws.WorktreeRoot); !slices.Equal(got, want) {
		t.Fatalf("indexed = %q, want %q", got, want)
	}
	resp, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: "s3cr3t API_TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range resp.Hits {
		if strings.Contains(h.Content, "s3cr3t") {
			t.Errorf("search returned secret content from %s", h.RelPath)
		}
	}
}

func TestSyncSkipsFilesWhoseStatIsUnchanged(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	var parsed atomic.Int32
	idx, ws := newTestIndexer(t, store, work, codeindex.IndexerOptions{
		OnFileParsed: func(string) { parsed.Add(1) },
	})
	writeTree(t, work, map[string]string{
		"a.go": "package a\n\nfunc A() {}\n",
		"b.go": "package a\n\nfunc B() {}\n",
	})
	old := time.Now().Add(-time.Hour)
	for _, f := range []string{"a.go", "b.go"} {
		if err := os.Chtimes(filepath.Join(work, f), old, old); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := idx.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	// An unreadable file with an unchanged stat is not read again, so it stays.
	locked := filepath.Join(work, "a.go")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	parsed.Store(0)
	st, err := idx.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.ParsedFiles != 0 || st.DeletedFiles != 0 || parsed.Load() != 0 {
		t.Fatalf("stats = %+v, want nothing re-read for unchanged stat", st)
	}
	if got := indexedPaths(t, store, ws.WorktreeRoot); !slices.Equal(got, []string{"a.go", "b.go"}) {
		t.Fatalf("indexed = %v, want both files kept", got)
	}

	writeTree(t, work, map[string]string{"b.go": "package a\n\nfunc B() {}\nfunc C() {}\n"})
	if st, err = idx.Sync(ctx); err != nil || st.ParsedFiles != 1 {
		t.Fatalf("after edit: stats = %+v, err = %v, want 1 parsed", st, err)
	}
}

func TestSyncKeepsCommittedBatchesWhenCancelled(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	files := make(map[string]string, 450)
	for i := range 450 {
		files[fmt.Sprintf("f%03d.go", i)] = fmt.Sprintf("package p\n\nfunc F%d() {}\n", i)
	}
	writeTree(t, work, files)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idx, ws := newTestIndexer(t, store, work, codeindex.IndexerOptions{
		OnProgress: func(done, _ int) {
			if done >= 300 {
				cancel()
			}
		},
	})
	if _, err := idx.Sync(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync error = %v, want context.Canceled", err)
	}
	n := len(indexedPaths(t, store, ws.WorktreeRoot))
	if n < 200 || n >= 450 {
		t.Fatalf("%d files kept after cancel, want the committed batches (200..449)", n)
	}
}

func TestSyncStopsAtFileCap(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	writeTree(t, work, map[string]string{"a.go": "package a\n", "b.go": "package a\n", "c.go": "package a\n", "d.go": "package a\n"})
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{})
	codeindex.SetMaxFiles(idx, 3)
	st, err := idx.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.TruncatedAt != 3 || st.TotalFiles != 3 {
		t.Fatalf("stats = %+v, want TruncatedAt=3 and 3 files", st)
	}
	resp, err := idx.Search(context.Background(), codeindex.SearchRequest{Query: "package"})
	if err != nil || resp.TruncatedAt != 3 {
		t.Fatalf("Search TruncatedAt = %d (err %v), want 3", resp.TruncatedAt, err)
	}
}

func TestStatusReportsIndexAndBackgroundEmbeddings(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	writeTree(t, work, map[string]string{
		"a.go": "package a\n\nfunc A() {}\n",
		"b.go": "package a\n\nfunc B() {}\n",
	})
	emb := &fakeEmbedder{configured: true, model: "emb-1", fn: unitVector}
	var started []string
	var mu sync.Mutex
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{
		Embedder: emb,
		OnEmbeddingStart: func(model string) {
			mu.Lock()
			started = append(started, model)
			mu.Unlock()
		},
	})
	before := time.Now().Add(-time.Second)
	ctx := context.Background()
	if _, err := idx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	st := waitForEmbeddings(t, idx)
	if st.Files != 2 || st.Chunks == 0 || st.EmbeddedChunks != st.Chunks || st.EmbeddingModel != "emb-1" {
		t.Fatalf("status = %+v, want 2 files with every chunk embedded by emb-1", st)
	}
	if st.LastSync.Before(before) {
		t.Errorf("LastSync = %v, want the sync just run", st.LastSync)
	}

	writeTree(t, work, map[string]string{"c.go": "package a\n\nfunc C() {}\n"})
	if _, err := idx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitForEmbeddings(t, idx)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(started, []string{"emb-1"}) {
		t.Errorf("OnEmbeddingStart calls = %v, want one for emb-1", started)
	}
}

// rejectingEmbedder fails a whole request when any input holds "POISON" or is
// longer than the provider limit, like a provider rejecting one bad input.
type rejectingEmbedder struct {
	mu          sync.Mutex
	poisonSends int
	maxInput    int
	refusal     error // nil is one without a status
}

func (r *rejectingEmbedder) Embed(_ context.Context, inputs []string) (string, [][]float32, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]float32, len(inputs))
	for i, in := range inputs {
		r.maxInput = max(r.maxInput, len(in))
		if strings.Contains(in, "POISON") {
			r.poisonSends++
			if r.refusal != nil {
				return "emb", nil, true, r.refusal
			}
			return "emb", nil, true, errors.New("400 invalid input")
		}
		if len(in) > 9000 {
			return "emb", nil, true, errors.New("400 input too long")
		}
		out[i] = []float32{1, 0}
	}
	return "emb", out, true, nil
}

func TestBackgroundEmbeddingSkipsRejectedChunksAndCapsInput(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	files := map[string]string{
		"a_poison.go":   "package p\n\nfunc Poison() string { return \"POISON\" }\n",
		"b_minified.js": "function m(){return '" + strings.Repeat("x", 40_000) + "'}\n",
	}
	for i := range 40 {
		files[fmt.Sprintf("c%02d.go", i)] = fmt.Sprintf("package p\n\nfunc G%d() {}\n", i)
	}
	writeTree(t, work, files)
	emb := &rejectingEmbedder{}
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{Embedder: emb})
	ctx := context.Background()
	if _, err := idx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	st := waitForEmbeddings(t, idx)
	if st.EmbeddedChunks < st.Chunks-1 || st.EmbeddedChunks == 0 {
		t.Fatalf("status = %+v, want every chunk but the rejected one embedded", st)
	}

	emb.mu.Lock()
	sends, longest := emb.poisonSends, emb.maxInput
	emb.mu.Unlock()
	if longest > 8<<10 {
		t.Errorf("longest embedding input = %d bytes, want at most 8 KiB", longest)
	}
	if _, err := idx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitForEmbeddings(t, idx)
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	emb.mu.Lock()
	defer emb.mu.Unlock()
	if emb.poisonSends != sends {
		t.Errorf("rejected chunk sent again (%d -> %d), want it marked failed", sends, emb.poisonSends)
	}
}

// A chunk that failed because the endpoint was busy, or its answer was cut off, is tried again
// at the next sync, and one that it will not take is not.
func TestOnlyARefusedChunkIsGivenUp(t *testing.T) {
	t.Parallel()
	status := func(code int) error { return &httpclient.StatusError{StatusCode: code} }
	for name, tc := range map[string]struct {
		refusal error
		again   bool
	}{
		"busy": {status(http.StatusServiceUnavailable), true}, "too often": {status(http.StatusTooManyRequests), true}, "too large": {status(http.StatusRequestEntityTooLarge), false},
		"a body that was cut":     {fmt.Errorf("read embeddings response: %w", io.ErrUnexpectedEOF), true},
		"JSON that ends too soon": {fmt.Errorf("decode embeddings response: %w", json.Unmarshal([]byte(`{"data":[`), &struct{}{})), true},
		"a vector too few":        {errors.New("embeddings count mismatch: got 0, want 1"), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			work := filepath.Join(t.TempDir(), "repo")
			writeTree(t, work, map[string]string{
				"a.go": "package p\n\nfunc A() {}\n", "b.go": "package p\n\nfunc Poison() string { return \"POISON\" }\n", "c.go": "package p\n\nfunc C() {}\n",
			})
			emb := &rejectingEmbedder{refusal: tc.refusal}
			idx, _ := newTestIndexer(t, newTestStore(t), work, codeindex.IndexerOptions{Embedder: emb})
			sent := func() int {
				emb.mu.Lock()
				defer emb.mu.Unlock()
				return emb.poisonSends
			}
			moreThan := func(n int) bool { // within the time that a pass needs
				for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && sent() <= n; time.Sleep(5 * time.Millisecond) {
				}
				return sent() > n
			}
			if _, err := idx.Sync(t.Context()); err != nil || !moreThan(1) { // with the others, then alone
				t.Fatalf("sent %d times, %v", sent(), err)
			}
			first := sent()
			if _, err := idx.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			if moreThan(first) != tc.again {
				t.Errorf("sent %d times, then %d", first, sent())
			}
		})
	}
}

func TestRenamedAndCopiedChunksReuseVectors(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	body := map[string]string{"pkg/a.go": "package pkg\n\nfunc Alpha() int { return 1 }\n"}
	writeTree(t, mainDir, body)
	emb := &fakeEmbedder{configured: true, model: "emb", fn: unitVector}
	ctx := context.Background()

	mainIdx, _ := newTestIndexer(t, store, mainDir, codeindex.IndexerOptions{Embedder: emb})
	if _, err := mainIdx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitForEmbeddings(t, mainIdx)
	seen := func() int {
		emb.mu.Lock()
		defer emb.mu.Unlock()
		return emb.inputsSeen
	}
	afterFirst := seen()

	if err := os.Rename(filepath.Join(mainDir, "pkg", "a.go"), filepath.Join(mainDir, "pkg", "renamed.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := mainIdx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitForEmbeddings(t, mainIdx)

	otherDir := filepath.Join(base, "worktree")
	writeTree(t, otherDir, body)
	otherIdx, _ := newTestIndexer(t, store, otherDir, codeindex.IndexerOptions{Embedder: emb})
	if _, err := otherIdx.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	waitForEmbeddings(t, otherIdx)

	if got := seen(); got != afterFirst {
		t.Fatalf("embedded %d more inputs after a rename and an identical worktree, want 0", got-afterFirst)
	}
}

func TestSyncPurgesRowsOfMissingWorktrees(t *testing.T) {
	t.Parallel()

	lazyDB := sqlite.NewLazy(filepath.Join(t.TempDir(), "state.db"), codeindex.Migrations())
	t.Cleanup(func() { _ = lazyDB.Close() })
	base := t.TempDir()
	goneDir := filepath.Join(base, "gone")
	writeTree(t, goneDir, map[string]string{"a.go": "package a\n"})
	ctx := context.Background()

	firstStore := codeindex.NewStore(lazyDB)
	gone, goneWS := newTestIndexer(t, firstStore, goneDir, codeindex.IndexerOptions{})
	if _, err := gone.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	goneRoot := goneWS.WorktreeRoot
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}

	// A later process (a new Store) purges it on its first sync.
	nextStore := codeindex.NewStore(lazyDB)
	liveDir := filepath.Join(base, "live")
	writeTree(t, liveDir, map[string]string{"b.go": "package b\n"})
	live, liveWS := newTestIndexer(t, nextStore, liveDir, codeindex.IndexerOptions{})
	if _, err := live.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := indexedPaths(t, nextStore, goneRoot); len(got) != 0 {
		t.Fatalf("rows of the removed worktree remain: %v", got)
	}
	if got := indexedPaths(t, nextStore, liveWS.WorktreeRoot); !slices.Equal(got, []string{"b.go"}) {
		t.Fatalf("live worktree rows = %v, want [b.go]", got)
	}
}

// blockingEmbedder answers the configuration probe but blocks every request
// until its context ends.
type blockingEmbedder struct {
	entered chan struct{}
	exited  chan struct{}
	once    sync.Once
}

func (b *blockingEmbedder) Embed(ctx context.Context, inputs []string) (string, [][]float32, bool, error) {
	if len(inputs) == 0 {
		return "emb", nil, true, nil
	}
	if len(inputs) == 1 && !strings.Contains(inputs[0], "\n") {
		return "emb", nil, true, errors.New("query embedding unavailable")
	}
	b.once.Do(func() { close(b.entered) })
	<-ctx.Done()
	defer func() { b.exited <- struct{}{} }()
	return "emb", nil, true, ctx.Err()
}

func TestBackgroundEmbeddingDoesNotBlockSearchAndStopsOnClose(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	writeTree(t, work, map[string]string{"a.go": "package a\n\nfunc Alpha() {}\n"})
	emb := &blockingEmbedder{entered: make(chan struct{}), exited: make(chan struct{}, 4)}
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{Embedder: emb})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := idx.Search(ctx, codeindex.SearchRequest{Query: "Alpha"})
	if err != nil || len(resp.Hits) == 0 {
		t.Fatalf("Search = (%d hits, %v), want results while embedding runs", len(resp.Hits), err)
	}
	select {
	case <-emb.entered:
	case <-ctx.Done():
		t.Fatal("background embedding never started")
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-emb.exited:
	default:
		t.Fatal("Close returned while the embedding request was still running")
	}
}

func TestSymbolChannelRanksNaturalLanguageQuery(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	work := filepath.Join(t.TempDir(), "repo")
	writeTree(t, work, map[string]string{
		"internal/agent/authorizer.go": "package agent\n\n" +
			"type Decision uint8\n\n" +
			"type ShellPlan struct{ Argv []string }\n\n" +
			"type Authorizer struct{ mode string }\n\n" +
			"func (a *Authorizer) CheckShellCommand(plan ShellPlan) Decision { return a.askPermission(plan) }\n\n" +
			"func (a *Authorizer) askPermission(plan ShellPlan) Decision { return 0 }\n",
		"internal/tools/tool.go": "package tools\n\ntype Tool interface{ Name() string }\n\nfunc touch(path string) error { return nil }\n",
		"internal/ui/tone.go":    "package ui\n\nfunc Tone() string { return \"to the top\" }\n",
		"internal/ui/total.go":   "package ui\n\nfunc Total(n int) int { return n }\n",
		"internal/agent/loop.go": "package agent\n\nfunc RunLoop() {}\n",
		"internal/shell/exec.go": "package shell\n\nfunc Exec(cmd string) error { return nil }\n",
		"internal/doc/howto.go":  "package doc\n\nfunc HowTo() string { return \"how does the thing work\" }\n",
		"internal/doc/thedoc.go": "package doc\n\nfunc TheDocs() string { return \"the docs\" }\n",
		"internal/run/before.go": "package run\n\nfunc Before() {}\n",
		"internal/words/does.go": "package words\n\n// Does reports whether the shell is done before the next command.\nfunc Does() bool { return true }\n",
		"internal/words/how.go":  "package words\n\n// How explains how to ask the agent to decide.\nfunc How() string { return \"how\" }\n",
		"internal/words/the.go":  "package words\n\ntype The struct{}\n",
		"internal/words/to.go":   "package words\n\nfunc To() {}\n",
	})
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{})
	resp, err := idx.Search(context.Background(), codeindex.SearchRequest{
		Query: "how does the agent decide whether to ask permission before running a shell command",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Hits) == 0 || resp.Hits[0].RelPath != "internal/agent/authorizer.go" {
		var got []string
		for _, h := range resp.Hits {
			got = append(got, h.RelPath+" "+h.SymbolName)
		}
		t.Fatalf("top hits = %v, want internal/agent/authorizer.go first", got)
	}
}
