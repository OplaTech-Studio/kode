package codeindex_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

type fakeEmbedder struct {
	configured bool
	model      string
	err        error
	fn         func(text string) []float32
	mu         sync.Mutex
	calls      int
	inputsSeen int
}

func (f *fakeEmbedder) Embed(_ context.Context, inputs []string) (string, [][]float32, bool, error) {
	if !f.configured {
		return "", nil, false, nil
	}
	f.mu.Lock()
	f.calls++
	f.inputsSeen += len(inputs)
	err := f.err
	f.mu.Unlock()
	if err != nil {
		return f.model, nil, true, err
	}
	out := make([][]float32, len(inputs))
	for i, s := range inputs {
		out[i] = f.fn(s)
	}
	return f.model, out, true, nil
}

func setupTestIndexer(
	t *testing.T,
	embedder codeindex.Embedder,
	onParse func(relPath string),
	subdirRules func(ctx context.Context, relDir string) string,
) (config.WorkspacePaths, *codeindex.Indexer) {
	t.Helper()
	base := t.TempDir()
	workDir := filepath.Join(base, "repo")
	homeKode := filepath.Join(base, "home", ".kode")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeKode, 0o700); err != nil {
		t.Fatal(err)
	}

	ws, err := config.ResolveWorkspace(workDir, homeKode)
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = filepath.Join(base, "home")

	wsRoot, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wsRoot.Close() })

	lazyDB := sqlite.NewLazy(ws.StateDBPath, codeindex.Migrations())
	t.Cleanup(func() { _ = lazyDB.Close() })

	idx := codeindex.NewIndexer(codeindex.IndexerOptions{
		Workspace:     ws,
		WorkspaceRoot: wsRoot,
		Store:         codeindex.NewStore(lazyDB),
		Embedder:      embedder,
		OnFileParsed:  onParse,
		SubdirRules:   subdirRules,
	})
	return ws, idx
}

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIncrementalMerkleSyncReparsesOnlySingleModifiedFile(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var parsedFiles []string
	recordParse := func(rel string) {
		mu.Lock()
		parsedFiles = append(parsedFiles, rel)
		mu.Unlock()
	}
	takeParsed := func() []string {
		mu.Lock()
		defer mu.Unlock()
		cp := slices.Clone(parsedFiles)
		parsedFiles = nil
		slices.Sort(cp)
		return cp
	}

	ws, idx := setupTestIndexer(t, nil, recordParse, nil)

	seedFiles := map[string]string{
		"internal/auth/token.go":   "package auth\n\nfunc VerifyJWT(tok string) bool { return tok != \"\" }\n",
		"internal/auth/session.go": "package auth\n\nfunc OpenSession(uid string) string { return uid }\n",
		"internal/http/retry.go":   "package http\n\nfunc ExponentialBackoff(n int) int { return n * 2 }\n",
		"internal/http/sse.go":     "package http\n\ntype SSEScanner struct { max int }\n",
		"internal/db/store.go":     "package db\n\nfunc MigrateSchema() error { return nil }\n",
		"web/client.ts":            "export function connectStream(url: string): void {}\n",
		"web/view.tsx":             "export function AppBanner() { return null; }\n",
		"scripts/worker.py":        "def summarize_metrics(rows: list) -> dict:\n    return {}\n",
		"engine/lib.rs":            "pub fn fuse_rrf(rank: usize) -> f64 { 1.0 / (60.0 + rank as f64) }\n",
		"migrations/001_init.sql":  "CREATE TABLE accounts (id TEXT PRIMARY KEY);\n",
	}
	for rel, content := range seedFiles {
		full := filepath.Join(ws.WorktreeRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()

	// 1. Initial sync parses all 10 files.
	st1, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	firstBatch := takeParsed()
	if st1.ParsedFiles != 10 || len(firstBatch) != 10 {
		t.Fatalf("initial sync parsed %d (%v), want 10", st1.ParsedFiles, firstBatch)
	}

	// 2. Second sync with zero edits parses 0 files.
	st2, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 2: %v", err)
	}
	if st2.ParsedFiles != 0 || len(takeParsed()) != 0 {
		t.Fatalf("expected 0 files reparsed on clean worktree, got %d", st2.ParsedFiles)
	}

	// 3. Edit ONLY internal/auth/token.go -> Merkle sync MUST re-parse ONLY that 1 file!
	updatedToken := "package auth\n\nfunc VerifyJWT(tok string) bool { return len(tok) > 16 }\nfunc RefreshJWT(tok string) string { return tok }\n"
	if err := os.WriteFile(filepath.Join(ws.WorktreeRoot, "internal", "auth", "token.go"), []byte(updatedToken), 0o644); err != nil {
		t.Fatal(err)
	}

	st3, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 3: %v", err)
	}
	thirdBatch := takeParsed()
	if st3.ParsedFiles != 1 || !slices.Equal(thirdBatch, []string{"internal/auth/token.go"}) {
		t.Fatalf("expected ONLY [internal/auth/token.go] reparsed, got count=%d files=%v", st3.ParsedFiles, thirdBatch)
	}

	// Verify newly added RefreshJWT symbol in the modified file is immediately searchable!
	res, err := idx.Search(ctx, codeindex.SearchRequest{Query: "RefreshJWT", Limit: 5})
	if err != nil || len(res.Hits) == 0 || res.Hits[0].RelPath != "internal/auth/token.go" {
		t.Fatalf("Search RefreshJWT after incremental sync failed: hits=%+v err=%v", res.Hits, err)
	}

	// 4. Delete scripts/worker.py -> Sync parses 0 files and removes deleted chunks from FTS5!
	if err := os.Remove(filepath.Join(ws.WorktreeRoot, "scripts", "worker.py")); err != nil {
		t.Fatal(err)
	}
	st4, err := idx.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync 4: %v", err)
	}
	if st4.ParsedFiles != 0 || st4.DeletedFiles != 1 {
		t.Fatalf("Sync 4 stats = %+v, want ParsedFiles=0 DeletedFiles=1", st4)
	}
	delSearch, err := idx.Search(ctx, codeindex.SearchRequest{Query: "summarize_metrics", Limit: 5})
	if err != nil || len(delSearch.Hits) != 0 {
		t.Fatalf("deleted file remained in FTS5 index: hits=%+v err=%v", delSearch.Hits, err)
	}
}

func TestHybridRRFSearchWorksWithAndWithoutEmbeddingsAndSanitizesFTS5(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("disabled embedding_model uses Symbol + FTS5 BM25 RRF and survives adversarial punctuation", func(t *testing.T) {
		t.Parallel()
		ws, idx := setupTestIndexer(t, &fakeEmbedder{configured: false}, nil, nil)

		files := map[string]string{
			"pkg/retry/backoff.go": "package retry\n\nfunc ComputeJitterBackoff(attempt int) int {\n\t// exponential retry delay calculation\n\treturn attempt * 100\n}\n",
			"pkg/other/noise.go":   "package other\n\nfunc Helper() string {\n\treturn \"unrelated helper\"\n}\n",
		}
		for rel, body := range files {
			full := filepath.Join(ws.WorktreeRoot, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Adversarial query containing raw FTS5 operators and unbalanced quotes must NOT fail SQLite MATCH!
		advQuery := `func (c *Client) "ComputeJitterBackoff: AND OR NOT NEAR/3 * ^ - ()`
		resp, err := idx.Search(ctx, codeindex.SearchRequest{Query: advQuery, Limit: 5})
		if err != nil {
			t.Fatalf("Search with adversarial FTS5 punctuation failed: %v", err)
		}
		if len(resp.Hits) == 0 || resp.Hits[0].RelPath != "pkg/retry/backoff.go" {
			t.Fatalf("expected pkg/retry/backoff.go ranked #1, got %+v", resp.Hits)
		}
		if !slices.Contains(resp.Hits[0].Channels, "symbol") || !slices.Contains(resp.Hits[0].Channels, "bm25") {
			t.Errorf("expected both symbol and bm25 channels on top hit, got %v", resp.Hits[0].Channels)
		}
	})

	t.Run("enabled embedding_model fuses Vector semantic similarity via RRF and degrades gracefully on error", func(t *testing.T) {
		t.Parallel()

		// Deterministic semantic axes:
		// Axis 0: rate-limiting / quota concept
		// Axis 1: database transaction concept
		// Axis 2: UI rendering concept
		emb := &fakeEmbedder{
			configured: true,
			model:      "fake-embed-3",
			fn: func(text string) []float32 {
				lower := strings.ToLower(text)
				switch {
				case strings.Contains(lower, "throttling") || strings.Contains(lower, "quota") || strings.Contains(lower, "bucket"):
					return []float32{0.98, 0.05, 0.02}
				case strings.Contains(lower, "sqlite") || strings.Contains(lower, "commit"):
					return []float32{0.04, 0.97, 0.03}
				default:
					return []float32{0.02, 0.03, 0.99}
				}
			},
		}

		ws, idx := setupTestIndexer(t, emb, nil, nil)
		files := map[string]string{
			"internal/limiter/quota.go": "package limiter\n\nfunc EnforceTokenBucket(clientID string) bool {\n\t// checks leaky quota window\n\treturn true\n}\n",
			"internal/storage/tx.go":    "package storage\n\nfunc CommitSQLiteBatch() error {\n\treturn nil\n}\n",
			"internal/ui/draw.go":       "package ui\n\nfunc RenderFooter() string {\n\treturn \"ok\"\n}\n",
		}
		for rel, body := range files {
			full := filepath.Join(ws.WorktreeRoot, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Query shares ZERO lexical tokens with quota.go ("distributed ingress throttling policy"),
		// so only the Vector channel can surface internal/limiter/quota.go at #1!
		// Embedding runs in the background; wait until every chunk has a vector.
		if _, err := idx.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		waitForEmbeddings(t, idx)
		resp, err := idx.Search(ctx, codeindex.SearchRequest{
			Query: "distributed ingress throttling policy",
			Limit: 3,
		})
		if err != nil {
			t.Fatalf("Vector RRF Search failed: %v", err)
		}
		if len(resp.Hits) == 0 || resp.Hits[0].RelPath != "internal/limiter/quota.go" {
			t.Fatalf("expected semantic vector hit internal/limiter/quota.go at #1, got %+v", resp.Hits)
		}
		if !slices.Contains(resp.Hits[0].Channels, "vector") {
			t.Errorf("expected vector channel recorded on #1 hit, got %v", resp.Hits[0].Channels)
		}

		// Simulate embedding endpoint outage -> Search degrades gracefully to Symbol + BM25 without failing!
		emb.mu.Lock()
		emb.err = errors.New("503 embedding gateway unavailable")
		emb.mu.Unlock()
		fallbackResp, err := idx.Search(ctx, codeindex.SearchRequest{
			Query: "EnforceTokenBucket",
			Limit: 3,
		})
		if err != nil {
			t.Fatalf("expected graceful fallback when embedding endpoint fails, got error: %v", err)
		}
		if len(fallbackResp.Hits) == 0 || fallbackResp.Hits[0].RelPath != "internal/limiter/quota.go" {
			t.Fatalf("expected fallback symbol/BM25 hit on EnforceTokenBucket, got %+v", fallbackResp.Hits)
		}
		if fallbackResp.Warning == "" {
			t.Errorf("expected warning note when embedding endpoint fails")
		}
	})
}

func TestCodeIndexToolsReadOutlineAndSemanticSearchConfinement(t *testing.T) {
	t.Parallel()

	ws, idx := setupTestIndexer(t, nil, nil, func(_ context.Context, relDir string) string {
		if relDir == "internal/svc" {
			return "svc rule: keep handlers stateless"
		}
		return ""
	})

	svcFile := filepath.Join(ws.WorktreeRoot, "internal", "svc", "handler.go")
	if err := os.MkdirAll(filepath.Dir(svcFile), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "package svc\n\ntype Handler struct{}\n\nfunc (h *Handler) Serve(req string) (string, error) {\n\treturn req, nil\n}\n"
	if err := os.WriteFile(svcFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws.HomeDir, ".env"), []byte("KODE_API_KEY=sk-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.go")
	_ = os.WriteFile(outside, []byte("package out\nfunc Secret() {}\n"), 0o600)
	_ = os.Symlink(outside, filepath.Join(ws.WorktreeRoot, "escaped.go"))

	prov := codeindex.NewProvider(idx, nil)
	toolList, err := prov.Tools(context.Background())
	if err != nil || len(toolList) != 2 {
		t.Fatalf("Provider.Tools = (%d, %v), want 2 tools", len(toolList), err)
	}

	toolMap := make(map[string]int)
	for i, tl := range toolList {
		toolMap[tl.Spec().Name] = i
	}
	readOutline := toolList[toolMap["read_outline"]]
	semSearch := toolList[toolMap["semantic_search"]]

	ctx := context.Background()

	// 1. Valid file outline includes symbols and attaches SubdirRules.
	out, err := readOutline.Execute(ctx, mustRawJSON(t, map[string]any{"path": "internal/svc/handler.go"}))
	if err != nil || out.IsError {
		t.Fatalf("read_outline valid file: %+v %v", out, err)
	}
	for _, want := range []string{"type Handler struct", "Serve(req string)", "svc rule: keep handlers stateless"} {
		if !strings.Contains(out.Content, want) {
			t.Errorf("read_outline missing %q:\n%s", want, out.Content)
		}
	}

	// 2. Directory outline summarizes files in internal/svc.
	dirOut, err := readOutline.Execute(ctx, mustRawJSON(t, map[string]any{"path": "internal/svc"}))
	if err != nil || dirOut.IsError || !strings.Contains(dirOut.Content, "internal/svc/handler.go") {
		t.Fatalf("read_outline directory failed: %+v %v", dirOut, err)
	}

	// 3. Security confinement: ~/.kode/.env, ../ traversal, escaping symlinks, nested .GIT, and subagent worktrees MUST be rejected!
	for _, bad := range []string{
		filepath.Join(ws.HomeDir, ".env"),
		"../outside.go",
		"escaped.go",
		"sub/.GIT/config",
		".kode/worktrees/task-1/handler.go",
	} {
		blocked, bErr := readOutline.Execute(ctx, mustRawJSON(t, map[string]any{"path": bad}))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if !blocked.IsError || strings.Contains(blocked.Content, "sk-secret") || strings.Contains(blocked.Content, "Secret") {
			t.Fatalf("read_outline failed to block %s: %+v", bad, blocked)
		}
	}

	// 4. semantic_search tool returns formatted ranked chunk with file:start-end and snippet.
	sOut, err := semSearch.Execute(ctx, mustRawJSON(t, map[string]any{
		"query": "Handler Serve",
		"limit": 3,
	}))
	if err != nil || sOut.IsError {
		t.Fatalf("semantic_search tool failed: %+v %v", sOut, err)
	}
	if !strings.Contains(sOut.Content, "internal/svc/handler.go:") || !strings.Contains(sOut.Content, "Serve") {
		t.Errorf("unexpected semantic_search tool output:\n%s", sOut.Content)
	}
}

// Of a home that is the workspace, the index keeps and sends no credentials.
func TestTheIndexOfAHomeHoldsNoSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{".ssh/config", ".zsh_history", ".config/gh/hosts.yml", "notes/wifi.md"} {
		writeRepoFile(t, home, name, "zebra\n")
	}
	ws, err := config.ResolveWorkspace(home, filepath.Join(home, ".kode"))
	if err != nil {
		t.Fatal(err)
	}
	ws.UserHomeDir = ws.WorktreeRoot
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	db := sqlite.NewLazy(ws.StateDBPath, codeindex.Migrations())
	t.Cleanup(func() { _ = db.Close() })
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{WorktreeRoot: ws.WorktreeRoot, HomeKodeDir: ws.HomeDir, SandboxAvailable: true})
	if err != nil {
		t.Fatal(err)
	}
	idx := codeindex.NewIndexer(codeindex.IndexerOptions{Workspace: ws, WorkspaceRoot: root, Store: codeindex.NewStore(db), Authorizer: auth})
	resp, err := idx.Search(t.Context(), codeindex.SearchRequest{Query: "zebra"})
	if err != nil || len(resp.Hits) != 1 || resp.Hits[0].RelPath != "notes/wifi.md" || resp.IndexedFiles != 1 {
		t.Errorf("%+v, %v", resp, err)
	}
	for _, path := range []string{".ssh/config", ".ssh", filepath.Join(ws.WorktreeRoot, ".zsh_history")} {
		if out := runOutline(t, readOutlineTool(t, idx), path); !out.IsError || !strings.Contains(out.Content, "read_file asks") {
			t.Errorf("read_outline %s: %+v", path, out)
		}
	}
}

// A text copied out of a PDF on macOS has each accent as a letter of its own.
func TestSearchFindsAccentsHoweverTheyAreWritten(t *testing.T) {
	t.Parallel()
	ws, idx := setupTestIndexer(t, nil, nil, nil)
	const apart = "đa\u0323o ha\u0300m"
	writeRepoFile(t, ws.WorktreeRoot, "apart.md", "# Ghi chép\n\n"+apart+" riêng\n")
	for _, query := range []string{"đạo hàm", apart} {
		resp, err := idx.Search(t.Context(), codeindex.SearchRequest{Query: query})
		if err != nil || len(resp.Hits) != 1 {
			t.Errorf("%q: %+v, %v", query, resp, err)
		}
	}
}
