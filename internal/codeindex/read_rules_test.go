package codeindex_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// deniedTree is a repository with one file under secrets/ that no rule-bound
// reader may see, neither by its text nor by its declarations.
var deniedTree = map[string]string{
	"main.go":         "package main\n\nfunc main() {}\n",
	"secrets/keys.go": "package secrets\n\nfunc ZebraVault() string { return \"zebra-material\" }\n",
}

func denyAuthorizer(t *testing.T, work string, denyPaths ...string) *agent.Authorizer {
	t.Helper()
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:           config.PermissionsConfig{DefaultMode: "auto", DenyPaths: denyPaths},
		WorktreeRoot:     work,
		HomeKodeDir:      work + "-home",
		SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

// indexTools registers read_outline and semantic_search over a fresh index of
// tree and returns a runner for them.
func indexTools(t *testing.T, tree map[string]string, sessionDeny ...string) (*agent.Authorizer, func(context.Context, string, map[string]any) tools.CallOutput) {
	t.Helper()
	work := filepath.Join(t.TempDir(), "repo")
	writeTree(t, work, tree)
	auth := denyAuthorizer(t, work, sessionDeny...)
	idx, ws := newTestIndexer(t, newTestStore(t), work, codeindex.IndexerOptions{Authorizer: auth})
	root, err := os.OpenRoot(ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: config.DefaultConfig(), Workspace: ws, WorkspaceRoot: root, Authorizer: auth,
		SandboxStatus: sandbox.Status{Available: true, Backend: "seatbelt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	if err := reg.RegisterProvider(context.Background(), codeindex.NewProvider(idx, nil)); err != nil {
		t.Fatal(err)
	}
	return auth, func(ctx context.Context, name string, args map[string]any) tools.CallOutput {
		t.Helper()
		out, err := reg.Execute(ctx, name, mustRawJSON(t, args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
}

var indexReads = []struct {
	tool string
	args map[string]any
}{
	{"semantic_search", map[string]any{"query": "ZebraVault"}},
	{"read_outline", map[string]any{"path": "secrets/keys.go"}},
	{"read_outline", map[string]any{"path": "secrets"}},
	{"read_outline", map[string]any{"path": "."}},
}

func TestIndexToolsHonorDenyPaths(t *testing.T) {
	t.Parallel()
	_, run := indexTools(t, deniedTree, "secrets/**")
	for _, tc := range indexReads {
		out := run(context.Background(), tc.tool, tc.args)
		if strings.Contains(out.Content, "zebra-material") || strings.Contains(out.Content, "func ZebraVault") ||
			strings.Contains(out.Content, "keys.go (") {
			t.Errorf("%s %v returned denied content:\n%s", tc.tool, tc.args, out.Content)
		}
	}
}

// A rule typed with composed letters covers a directory the disk holds
// decomposed, as one from an older Mac or a zip is.
func TestIndexToolsHonorDenyPathsForDecomposedNames(t *testing.T) {
	t.Parallel()
	const composed, decomposed = "b\u00ed-m\u1eadt", "bi\u0301-ma\u0323\u0302t"
	_, run := indexTools(t, map[string]string{
		"main.go":               deniedTree["main.go"],
		decomposed + "/keys.go": deniedTree["secrets/keys.go"],
	}, composed+"/")
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"semantic_search", map[string]any{"query": "ZebraVault"}},
		{"read_outline", map[string]any{"path": "."}},
		{"read_outline", map[string]any{"path": decomposed + "/keys.go"}},
	} {
		out := run(context.Background(), tc.tool, tc.args)
		if strings.Contains(out.Content, "zebra-material") || strings.Contains(out.Content, "func ZebraVault") ||
			strings.Contains(out.Content, "keys.go (") {
			t.Errorf("%s %v returned denied content:\n%s", tc.tool, tc.args, out.Content)
		}
	}
}

// A sub-agent's narrower rules apply to what the shared index returns to it.
func TestIndexToolsHonorTheCallingAgentsRules(t *testing.T) {
	t.Parallel()
	auth, run := indexTools(t, deniedTree)
	child := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "task-1",
		Authorizer: auth.NarrowChild(true, []string{"Read(secrets/**)"}),
	})
	if out := run(context.Background(), "semantic_search", map[string]any{"query": "ZebraVault"}); !strings.Contains(out.Content, "zebra-material") {
		t.Fatalf("control: the session may search the file:\n%s", out.Content)
	}
	for _, tc := range indexReads {
		out := run(child, tc.tool, tc.args)
		if strings.Contains(out.Content, "zebra-material") || strings.Contains(out.Content, "func ZebraVault") ||
			strings.Contains(out.Content, "keys.go (") {
			t.Errorf("%s %v returned content the sub-agent may not read:\n%s", tc.tool, tc.args, out.Content)
		}
	}
}

func TestReadOutlineChecksWhereALinkLeads(t *testing.T) {
	t.Parallel()
	work := filepath.Join(t.TempDir(), "repo")
	writeTree(t, work, deniedTree)
	if err := os.Symlink(filepath.Join("secrets", "keys.go"), filepath.Join(work, "linked.go")); err != nil {
		t.Fatal(err)
	}
	idx, _ := newTestIndexer(t, newTestStore(t), work, codeindex.IndexerOptions{Authorizer: denyAuthorizer(t, work, "secrets/")})
	outline, err := codeindex.NewProvider(idx, nil).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, err := outline[0].Execute(context.Background(), mustRawJSON(t, map[string]any{"path": "linked.go"}))
	if err != nil {
		t.Fatal(err)
	}
	if !out.IsError || strings.Contains(out.Content, "func ZebraVault") {
		t.Errorf("read_outline of a link to a denied file:\n%s", out.Content)
	}
}

// treePaths lists every file the fake server holds.
func (f *strictCodeServer) treePaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, tree := range f.trees {
		for rel := range tree {
			out = append(out, rel)
		}
	}
	slices.Sort(out)
	return out
}

// A rule added after a file was indexed and uploaded removes it from both at
// the next search, also when kode no longer knows what it uploaded.
func TestDeniedFileLeavesTheIndexAndTheServer(t *testing.T) {
	t.Parallel()
	for _, forgetUploads := range []bool{false, true} {
		t.Run(map[bool]string{false: "delta upload", true: "manifest diff"}[forgetUploads], func(t *testing.T) {
			t.Parallel()
			fake, srv := newStrictCodeServer(t)
			repo := filepath.Join(t.TempDir(), "repo")
			writeTree(t, repo, deniedTree)
			before := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
			before.settle(t)
			if got := fake.treePaths(); !slices.Equal(got, []string{"main.go", "secrets/keys.go"}) {
				t.Fatalf("control: server holds %q", got)
			}
			if forgetUploads {
				db, err := before.db.DB(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(context.Background(), "DELETE FROM codeindex_remote_files;"); err != nil {
					t.Fatal(err)
				}
			}
			if err := before.idx.Close(); err != nil {
				t.Fatal(err)
			}

			after := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{authorizer: denyAuthorizer(t, repo, "secrets/")})
			after.settle(t)
			if got := indexedPaths(t, codeindex.NewStore(after.db), after.ws.WorktreeRoot); !slices.Equal(got, []string{"main.go"}) {
				t.Errorf("indexed %q, want only main.go", got)
			}
			if got := fake.treePaths(); !slices.Equal(got, []string{"main.go"}) {
				t.Errorf("server holds %q, want only main.go", got)
			}
		})
	}
}

// Server hits are filtered like local ones, whatever the server still holds.
func TestDeniedServerHitsAreDropped(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{"main.go": "package main\n\nfunc main() {}\n"})
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{authorizer: denyAuthorizer(t, repo, "secrets/")})
	fx.settle(t)
	fake.set(func(f *strictCodeServer) {
		f.evilHits = []map[string]any{{
			"rel_path": "secrets/old.go", "start_line": 1, "end_line": 1,
			"content": "zebra-material", "score": 1, "channels": []string{"bm25"},
		}}
	})
	for _, h := range fx.search(t, "zebra").Hits {
		if h.RelPath == "secrets/old.go" {
			t.Errorf("denied server hit returned: %q", h.Content)
		}
	}
}

// Who started kode in their home before it knew of the secrets there has them in the index and on
// the server. Neither gives them to the model any more, nor does the server keep them.
func TestSecretsOfTheHomeLeaveTheIndexAndTheServer(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	home := filepath.Join(t.TempDir(), "home")
	writeTree(t, home, map[string]string{
		"main.go": "package main\n\nfunc main() {}\n", ".docker/config.json": "{\"zebra\": 1}\n", ".config/gh/hosts.yml": "zebra: 1\n",
	})
	before := newRemoteFixture(t, home, srv.URL, remoteFixtureOptions{})
	before.settle(t)
	if got := fake.treePaths(); !slices.Equal(got, []string{".config/gh/hosts.yml", ".docker/config.json", "main.go"}) {
		t.Fatalf("control: server holds %q", got)
	}
	if err := before.idx.Close(); err != nil {
		t.Fatal(err)
	}

	after := newRemoteFixture(t, home, srv.URL, remoteFixtureOptions{isHome: true})
	var hits []map[string]any
	for _, rel := range []string{".docker/config.json", ".Docker/Config.json", ".config/gh/hosts.yml"} {
		hits = append(hits, map[string]any{"rel_path": rel, "start_line": 1, "end_line": 1, "content": "zebra", "score": 1, "channels": []string{"bm25"}})
	}
	fake.set(func(f *strictCodeServer) { f.evilHits = hits })
	for _, h := range after.search(t, "zebra").Hits {
		t.Errorf("a secret of the home is found: %s", h.RelPath)
	}
	after.waitIdle(t)
	if got := fake.treePaths(); !slices.Equal(got, []string{"main.go"}) {
		t.Errorf("server holds %q, want only main.go", got)
	}
}

// ruleAddingEmbedder adds a deny rule when the index first asks for the model,
// which is after that sync has listed the files.
type ruleAddingEmbedder struct {
	recordingEmbedder
	add func()
	one sync.Once
}

func (e *ruleAddingEmbedder) Embed(ctx context.Context, inputs []string) (string, [][]float32, bool, error) {
	e.one.Do(e.add)
	return e.recordingEmbedder.Embed(ctx, inputs)
}

func TestRuleAddedDuringASessionStopsEmbedding(t *testing.T) {
	t.Parallel()
	work := filepath.Join(t.TempDir(), "repo")
	writeTree(t, work, deniedTree)
	auth := denyAuthorizer(t, work)
	emb := &ruleAddingEmbedder{add: func() {
		if err := auth.EditRule(config.SourceSession, "", config.RuleDeny, "Read(secrets/keys.go)"); err != nil {
			t.Error(err)
		}
	}}
	idx, _ := newTestIndexer(t, newTestStore(t), work, codeindex.IndexerOptions{Authorizer: auth, Embedder: emb})
	if _, err := idx.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !codeindex.EmbeddingIdle(idx) {
		if time.Now().After(deadline) {
			t.Fatal("embedding still running")
		}
		time.Sleep(5 * time.Millisecond)
	}
	emb.mu.Lock()
	defer emb.mu.Unlock()
	for _, in := range emb.inputs {
		if strings.Contains(in, "zebra-material") {
			t.Errorf("sent to the embeddings endpoint: %q", in)
		}
	}
}

// Files the calling agent may not read must not use up its result limit, or a
// search finds nothing although files it may read match.
func TestSearchRanksOnlyWhatTheCallingAgentMayRead(t *testing.T) {
	t.Parallel()
	tree := map[string]string{"main.go": "package main\n\n// zebra\nfunc main() {}\n"}
	for i := range 40 {
		tree[fmt.Sprintf("secrets/s%02d.go", i)] = "package secrets\n\n// zebra zebra zebra\nfunc Zebra() {}\n"
	}
	auth, run := indexTools(t, tree)
	child := tools.WithAgentContext(context.Background(), tools.AgentContext{
		Name:       "task-1",
		Authorizer: auth.NarrowChild(true, []string{"Read(secrets/**)"}),
	})
	out := run(child, "semantic_search", map[string]any{"query": "zebra"})
	if !strings.Contains(out.Content, "main.go") || strings.Contains(out.Content, "secrets/") {
		t.Errorf("sub-agent search = %q, want main.go only", out.Content)
	}
	if !strings.Contains(out.Content, "40 indexed files are left out by deny rules") {
		t.Errorf("sub-agent search does not say what was left out: %q", out.Content)
	}
	if out := run(context.Background(), "semantic_search", map[string]any{"query": "zebra"}); strings.Contains(out.Content, "left out") {
		t.Errorf("main agent search reports left-out files: %q", out.Content)
	}
}

// Server hits the calling agent may not read are not replaced by the server, so
// the local index answers.
func TestSearchFallsBackWhenServerHitsAreRefusedToTheCaller(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{
		"main.go":         "package main\n\n// zebra\nfunc main() {}\n",
		"secrets/keys.go": "package secrets\n\n// zebra\nfunc Zebra() {}\n",
	})
	auth := denyAuthorizer(t, repo)
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{authorizer: auth})
	fx.settle(t)
	fake.set(func(f *strictCodeServer) {
		f.evilHits = []map[string]any{{
			"rel_path": "secrets/keys.go", "start_line": 1, "end_line": 1,
			"content": "zebra-material", "score": 1, "channels": []string{"bm25"},
		}}
	})
	resp, err := fx.idx.Search(context.Background(), codeindex.SearchRequest{
		Query:   "zebra",
		Exclude: func(rel string) bool { return strings.HasPrefix(rel, "secrets/") },
	})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, h := range resp.Hits {
		paths = append(paths, h.RelPath)
	}
	if !slices.Equal(paths, []string{"main.go"}) {
		t.Errorf("hits = %q, want only main.go", paths)
	}
}

// A hit the caller may not read sends the search to the local index. A notice
// about rejected paths that is still pending is then the whole warning.
func TestRefusedServerHitsStillReportRejectedPaths(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	fake.set(func(f *strictCodeServer) { f.rejectExtra = "extra/blob.go" })
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{
		"main.go":         "package main\n\n// zebra\nfunc main() {}\n",
		"extra/blob.go":   "package extra\n\nfunc Blob() {}\n",
		"secrets/keys.go": "package secrets\n\n// zebra\nfunc Zebra() {}\n",
	})
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{authorizer: denyAuthorizer(t, repo)})
	fx.settle(t)
	fake.set(func(f *strictCodeServer) {
		f.evilHits = []map[string]any{{
			"rel_path": "secrets/keys.go", "start_line": 1, "end_line": 1,
			"content": "zebra-material", "score": 1, "channels": []string{"bm25"},
		}}
	})
	resp, err := fx.idx.Search(context.Background(), codeindex.SearchRequest{
		Query:   "zebra",
		Exclude: func(rel string) bool { return strings.HasPrefix(rel, "secrets/") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.Warning, "kode server rejected some paths") {
		t.Errorf("warning = %q, want only the notice about rejected paths", resp.Warning)
	}
}
