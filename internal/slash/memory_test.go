package slash_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// fakeGraphReader answers Stats and Snapshot from fixed values and records
// the snapshot queries.
type fakeGraphReader struct {
	mu       sync.Mutex
	stats    memory.GraphStats
	statsErr error
	graph    memory.Graph
	err      error
	queries  []memory.GraphQuery
}

func (f *fakeGraphReader) Snapshot(_ context.Context, q memory.GraphQuery) (memory.Graph, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, q)
	return f.graph, f.err
}

func (f *fakeGraphReader) Stats(context.Context) (memory.GraphStats, error) {
	return f.stats, f.statsErr
}

func memoryTestGraph() memory.Graph {
	ended := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	return memory.Graph{
		Nodes: []memory.GraphNode{
			{ID: "1", Name: "kode", Degree: 3, Origins: []memory.FactOrigin{memory.OriginLocal, memory.OriginServer}},
			{ID: "2", Name: "alice", Degree: 2, Origins: []memory.FactOrigin{memory.OriginLocal}},
			{ID: "3", Name: "Go", Degree: 1, Origins: []memory.FactOrigin{memory.OriginServer}},
		},
		Edges: []memory.GraphEdge{
			{ID: "10", From: "2", To: "1", Relation: "works_on", Fact: "alice works_on kode", Origin: memory.OriginLocal, ValidFrom: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)},
			{ID: "11", From: "1", To: "3", Relation: "written_in", Fact: "kode written_in Go", Origin: memory.OriginServer, ValidFrom: time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC), InvalidatedAt: &ended},
		},
		TimeRange: memory.TimeRange{From: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), To: ended},
	}
}

// scriptPicker answers picks in order and records what each one showed.
type scriptPicker struct {
	picks   []int // -1 cancels
	titles  []string
	items   [][]ui.PickItem
	line    string
	lines   []string
	secrets []string
}

func (s *scriptPicker) CanAnswer() bool { return true }

func (s *scriptPicker) Pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error) {
	idx, _, ok, err := s.PickKey(ctx, title, items)
	return idx, ok, err
}

func (s *scriptPicker) PickKey(_ context.Context, title string, items []ui.PickItem) (int, rune, bool, error) {
	s.titles, s.items = append(s.titles, title), append(s.items, items)
	if len(s.picks) == 0 {
		return 0, 0, false, nil
	}
	idx := s.picks[0]
	s.picks = s.picks[1:]
	return idx, 0, idx >= 0, nil
}

func (s *scriptPicker) Confirm(context.Context, string) (bool, error) { return true, nil }

func (s *scriptPicker) AskLine(context.Context, string, string) (string, bool, error) {
	if len(s.lines) > 0 {
		v := s.lines[0]
		s.lines = s.lines[1:]
		return v, true, nil
	}
	return s.line, s.line != "", nil
}

func (s *scriptPicker) AskSecret(context.Context, string) (config.Secret, bool, error) {
	if len(s.secrets) > 0 {
		v := s.secrets[0]
		s.secrets = s.secrets[1:]
		return config.NewSecret(v), true, nil
	}
	return config.Secret{}, false, nil
}

// fakeGraphView records the query it was asked to show and runs it through
// the source, as the real view does.
type fakeGraphView struct {
	interactive bool
	q           ui.MemoryGraphQuery
	got         ui.MemoryGraph
	calls       int
}

func (f *fakeGraphView) ShowMemoryGraph(ctx context.Context, src ui.MemoryGraphSource, q ui.MemoryGraphQuery) (bool, error) {
	f.calls++
	f.q = q
	g, err := src(ctx, q)
	f.got = g
	return f.interactive, err
}

func newMemoryRouter(t *testing.T, opts slash.Options) (*slash.Router, *memory.PinnedStore) {
	t.Helper()
	pinned := memory.NewPinnedStore(t.TempDir())
	opts.PinnedMemory = pinned
	opts.Workspace = config.WorkspacePaths{CWD: "/repo"}
	return slash.NewRouter(opts), pinned
}

func TestMemoryHubRows(t *testing.T) {
	t.Parallel()

	stats := memory.GraphStats{ActiveFacts: 12, ServerFacts: 4, InvalidatedFacts: 3, OutboxPending: 2, LastPull: time.Now().Add(-5 * time.Minute)}
	for _, tc := range []struct {
		name, mode, sync string
	}{
		{"local only", "local", "local only"},
		{"sync", "sync", "Memory Zone · last change 5m ago · 2 pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			picker := &scriptPicker{picks: []int{-1}}
			cfg := config.Config{}
			cfg.Remote.Mode = tc.mode
			user := memory.NewPinnedStore(t.TempDir())
			sr, pinned := newMemoryRouter(t, slash.Options{Picker: picker, Config: cfg, MemoryGraph: &fakeGraphReader{stats: stats}, UserMemory: user})
			for _, note := range []string{"- one", "- two"} {
				if _, err := pinned.Append(note); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := user.Append("- short answers"); err != nil {
				t.Fatal(err)
			}
			res, err := sr.Dispatch(context.Background(), "/memory")
			if err != nil || res.Output != "cancelled" {
				t.Fatalf("/memory = (%+v, %v)", res, err)
			}
			var got []string
			for _, it := range picker.items[0] {
				got = append(got, it.Label+" | "+it.Note)
			}
			want := []string{
				"Pinned (MEMORY.md) | 2/150 lines",
				"Facts | 12 current · 4 from server · 3 superseded",
				"Graph | 3D overview · node explorer · timeline",
				"Sync | " + tc.sync,
				"In every project | 1 line about how you like it",
			}
			if !slices.Equal(got, want) {
				t.Errorf("rows =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func TestMemoryWithoutPickerKeepsTheTextAndAddsASummary(t *testing.T) {
	t.Parallel()

	sr, pinned := newMemoryRouter(t, slash.Options{})
	if _, err := pinned.Append("- use PostgreSQL 17"); err != nil {
		t.Fatal(err)
	}
	plain, err := sr.Dispatch(context.Background(), "/memory")
	if err != nil {
		t.Fatal(err)
	}
	want := "pinned memory: " + pinned.Path() + " (1/150 lines)\n  - use PostgreSQL 17\n" + memory.PinnedCacheNote
	if plain.Output != want {
		t.Fatalf("/memory without the graph =\n%q\nwant\n%q", plain.Output, want)
	}

	graph := &fakeGraphReader{stats: memory.GraphStats{ActiveFacts: 3, ServerFacts: 1, InvalidatedFacts: 2}}
	sr2 := slash.NewRouter(slash.Options{PinnedMemory: pinned, Workspace: config.WorkspacePaths{CWD: "/repo"}, MemoryGraph: graph, Picker: &fakePicker{}})
	res, err := sr2.Dispatch(context.Background(), "/memory")
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != want+"\nfacts: 3 current · 1 from server · 2 superseded · sync: local only" {
		t.Errorf("/memory without a terminal = %q", res.Output)
	}
	if len(graph.queries) != 0 {
		t.Errorf("the summary queried the graph: %+v", graph.queries)
	}
}

func TestMemoryHubPinnedActionsUseTheExistingFlows(t *testing.T) {
	t.Parallel()

	picker := &scriptPicker{picks: []int{0, 1}, line: "prefer table tests"}
	sr, pinned := newMemoryRouter(t, slash.Options{Picker: picker})
	res, err := sr.Dispatch(context.Background(), "/memory")
	if err != nil || !strings.HasPrefix(res.Output, "added to MEMORY.md (1/150 lines)") {
		t.Fatalf("hub add = (%+v, %v)", res, err)
	}
	if content, _, _ := pinned.Load(); content != "- prefer table tests\n" && content != "- prefer table tests" {
		t.Errorf("MEMORY.md = %q", content)
	}
	picker.picks = []int{0, 2}
	if res, err := sr.Dispatch(context.Background(), "/memory"); err != nil || !strings.HasPrefix(res.Output, "MEMORY.md cleared") {
		t.Fatalf("hub clear = (%+v, %v)", res, err)
	}
	picker.picks = []int{0, 0}
	if res, _ := sr.Dispatch(context.Background(), "/memory"); !strings.Contains(res.Output, "(empty)") {
		t.Errorf("hub show = %q", res.Output)
	}
}

func TestMemoryGraphShortcutFocusesByName(t *testing.T) {
	t.Parallel()

	graph := &fakeGraphReader{graph: memoryTestGraph()}
	view := &fakeGraphView{interactive: true}
	sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph, GraphView: view})
	res, err := sr.Dispatch(context.Background(), "/memory graph alice")
	if err != nil || res.Output != "" {
		t.Fatalf("/memory graph alice = (%+v, %v)", res, err)
	}
	if view.q.FocusName != "alice" || graph.queries[0].FocusName != "alice" {
		t.Fatalf("view query %+v, graph query %+v", view.q, graph.queries[0])
	}
	g := view.got
	if len(g.Nodes) != 3 || !g.Nodes[0].Local || !g.Nodes[0].Server || g.Nodes[2].Local ||
		len(g.Facts) != 2 || !g.Facts[1].Server || g.Facts[1].InvalidatedAt == nil || g.Facts[0].Text != "alice works_on kode" {
		t.Errorf("adapted graph = %+v", g)
	}

	view.interactive = false
	if res, _ := sr.Dispatch(context.Background(), "/memory graph"); !strings.Contains(res.Output, "/tui fullscreen") || view.q.FocusName != "" {
		t.Errorf("classic /memory graph = %q (query %+v)", res.Output, view.q)
	}

	graph.err = memory.ErrEntityNotFound
	if _, err := sr.Dispatch(context.Background(), "/memory graph nobody"); err == nil || !strings.Contains(err.Error(), `no memory entity named "nobody"`) {
		t.Errorf("unknown entity err = %v", err)
	}
}

func TestMemoryGraphWithoutAViewerPrintsAPlainStillFrame(t *testing.T) {
	t.Parallel()

	sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{graph: memoryTestGraph()}})
	res, err := sr.Dispatch(context.Background(), "/memory graph")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"kode", "● local  ◆ server  ■ both", "/tui fullscreen"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("still frame lacks %q:\n%s", want, res.Output)
		}
	}
	if strings.ContainsRune(res.Output, 0x1b) {
		t.Error("plain still frame has escapes")
	}
	sr2, _ := newMemoryRouter(t, slash.Options{})
	if _, err := sr2.Dispatch(context.Background(), "/memory graph"); err == nil {
		t.Error("/memory graph without the memory graph did not fail")
	}
}

func TestMemoryFactsPickerOpensTheExplorerOnTheSubject(t *testing.T) {
	t.Parallel()

	graph := &fakeGraphReader{graph: memoryTestGraph()}
	view := &fakeGraphView{interactive: true}
	picker := &scriptPicker{picks: []int{1}}
	sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph, GraphView: view, Picker: picker})
	if _, err := sr.Dispatch(context.Background(), "/memory facts kode"); err != nil {
		t.Fatal(err)
	}
	if q := graph.queries[0]; q.Search != "kode" || q.MaxNodes != memory.MaxGraphNodes {
		t.Errorf("facts query = %+v", q)
	}
	items := picker.items[0]
	if len(items) != 2 || items[0].Label != "kode written_in Go" || items[0].Note != "server" || items[0].Detail != "2026-04-02" ||
		items[1].Label != "alice works_on kode" {
		t.Fatalf("fact rows = %+v", items)
	}
	if view.q.FocusID != "2" {
		t.Errorf("enter on alice works_on kode opened %+v, want the explorer on alice", view.q)
	}

	sr2, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph})
	res, _ := sr2.Dispatch(context.Background(), "/memory facts alice")
	if !strings.Contains(res.Output, "1 current fact") || !strings.Contains(res.Output, "alice works_on kode  [local]") || strings.Contains(res.Output, "written_in") {
		t.Errorf("/memory facts alice without a picker = %q", res.Output)
	}
}

func TestANoteReachesTheOtherMachines(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mode, line, shared, says string
		fails                    error
	}{
		"connected":     {"sync", "/memory add never push on Friday", "never push on Friday", "your other machines get it", nil},
		"not connected": {"local", "/memory add never push on Friday", "", "added to MEMORY.md", nil},
		"a heading":     {"sync", "/memory add # Rules", "", "added to MEMORY.md", nil},
		"not saved":     {"sync", "/memory add - tabs, not spaces", "tabs, not spaces", "Memory Zone does not have it yet: disk full", errors.New("disk full")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{}
			cfg.Remote.Mode = tc.mode
			shared := ""
			sr, _ := newMemoryRouter(t, slash.Options{Config: cfg, ShareNote: func(_ context.Context, note string) error {
				shared = note
				return tc.fails
			}})
			res, err := sr.Dispatch(t.Context(), tc.line)
			if err != nil || shared != tc.shared || !strings.Contains(res.Output, tc.says) || !strings.Contains(res.Output, "added to MEMORY.md") {
				t.Errorf("shared %q, says %q, %v", shared, res.Output, err)
			}
		})
	}
}

func TestTheUserTakesAFactBack(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		act       int
		forgotten string
		shown     bool
	}{
		"show it":        {act: 0, shown: true},
		"it is not true": {act: 1, forgotten: "alice works_on kode"},
		"leave":          {act: -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			graph := &fakeGraphReader{graph: memoryTestGraph()}
			view := &fakeGraphView{interactive: true}
			var forgotten string
			sr, _ := newMemoryRouter(t, slash.Options{
				MemoryGraph: graph, GraphView: view, Picker: &scriptPicker{picks: []int{1, tc.act}},
				ForgetFact: func(_ context.Context, id string) error { forgotten = id; return nil },
			})
			res, err := sr.Dispatch(t.Context(), "/memory facts kode")
			if err != nil {
				t.Fatal(err)
			}
			if (forgotten != "") != (tc.forgotten != "") || tc.forgotten != "" && res.Output != "forgotten: "+tc.forgotten {
				t.Errorf("forgot %q, says %q", forgotten, res.Output)
			}
			if (view.q.FocusID != "") != tc.shown {
				t.Errorf("the graph is opened on %q", view.q.FocusID)
			}
		})
	}
}

func TestMemorySyncStatus(t *testing.T) {
	t.Parallel()

	cfg := config.Config{}
	cfg.Remote.Mode = "sync"
	cfg.Remote.URL = "https://user:secret@zone.example/api"
	graph := &fakeGraphReader{stats: memory.GraphStats{OutboxPending: 3, DeadLetter: 1, OutboxTaken: 4, OutboxFailed: 2, OutboxError: "quota used up"}}
	upload := "remote code index upload failed 3 times in a row: timed out waiting for kode server"
	sr, _ := newMemoryRouter(t, slash.Options{
		Config: cfg, MemoryGraph: graph, MemoryKey: func(context.Context) string { return "github.com/acme/kode" },
		MemoryProject: func(context.Context) string { return "kode-1234" },
		SyncMemory:    func(context.Context) error { return errors.New("the server is on holiday") },
		IndexStatus: func(context.Context) (codeindex.IndexStatus, error) {
			return codeindex.IndexStatus{RemoteUpload: upload}, nil
		},
	})
	res, err := sr.Dispatch(context.Background(), "/memory sync")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"not in sync: the server is on holiday", "last change from the server: never", "waiting to be sent: 3", "refused by the server for good: 1",
		"not in its memory yet: 4", "2 facts failed at the server: quota used up", "project: github.com/acme/kode",
		"its id for other clients of the server: kode-1234", "code index: " + upload,
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/memory sync lacks %q:\n%s", want, res.Output)
		}
	}
	if strings.Contains(res.Output, "secret") {
		t.Errorf("/memory sync shows the URL password:\n%s", res.Output)
	}
	local, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph})
	if res, _ := local.Dispatch(context.Background(), "/memory sync"); !strings.Contains(res.Output, "facts stay on this machine") {
		t.Errorf("local /memory sync = %q", res.Output)
	}
	if _, err := local.Dispatch(context.Background(), "/memory bogus"); err == nil || !strings.Contains(err.Error(), "graph [entity]") {
		t.Errorf("unknown subcommand err = %v", err)
	}
}

func TestHelpListsTheMemoryGraphKeys(t *testing.T) {
	t.Parallel()

	sr, _ := newMemoryRouter(t, slash.Options{})
	res, err := sr.Dispatch(context.Background(), "/help graph")
	if err != nil || !strings.Contains(res.Output, "memory graph keys (/memory graph):") || !strings.Contains(res.Output, "timeline: every fact") {
		t.Errorf("/help graph = (%q, %v)", res.Output, err)
	}
	if res, err := sr.Dispatch(context.Background(), "/help artifacts"); err != nil || !strings.Contains(res.Output, "comment on the line") {
		t.Errorf("/help artifacts = (%q, %v)", res.Output, err)
	}
	if res, err := sr.Dispatch(context.Background(), "/help guide"); err != nil || !strings.Contains(res.Output, "/memory connect <url> connects it") {
		t.Errorf("/help guide = (%q, %v)", res.Output, err)
	}
	if res, err := sr.Dispatch(context.Background(), "/help"); err != nil || strings.Contains(res.Output, "timeline: every fact") || !strings.HasSuffix(res.Output, "/help artifacts · /help graph") {
		t.Errorf("/help = (%q, %v)", res.Output, err)
	}
}

func TestMemoryStatusForNonGitFolderSaysCodeIndexNeedsGit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	cfg := config.Config{}
	cfg.Remote = config.RemoteConfig{Mode: "sync", URL: "https://zone.example"}
	graph := &fakeGraphReader{stats: memory.GraphStats{ActiveFacts: 2, LocalFacts: 2}}
	pinned := memory.NewPinnedStore(t.TempDir())
	sr := slash.NewRouter(slash.Options{
		PinnedMemory:  pinned,
		Workspace:     config.WorkspacePaths{CWD: "/Users/alice/notebooks", WorktreeRoot: "/Users/alice/notebooks", ProjectRoot: "/Users/alice/notebooks"},
		Config:        cfg,
		MemoryGraph:   graph,
		MemoryKey:     func(context.Context) string { return "folder:0123456789abcdef0123456789abcdef" },
		MemoryProject: func(context.Context) string { return "kode-folder1234" },
	})

	res, err := sr.Dispatch(ctx, "/memory sync")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"project: notebooks (folder:0123456789abcdef0123456789abcdef)",
		"its id for other clients of the server: kode-folder1234",
		"code index: the remote code index needs git; facts, conversations and plans sync as usual",
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/memory sync lacks %q:\n%s", want, res.Output)
		}
	}

	plain, err := sr.Dispatch(ctx, "/memory")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plain.Output, "code index: the remote code index needs git; facts, conversations and plans sync as usual") {
		t.Errorf("/memory lacks code index note:\n%s", plain.Output)
	}

	guideRes, err := sr.Dispatch(ctx, "/help guide")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(guideRes.Output, "only when its folder is a git repository") {
		t.Errorf("/help guide still has outdated git-only rule:\n%s", guideRes.Output)
	}
	for _, want := range []string{"Every folder reaches the server", "remote code index needs a git repository"} {
		if !strings.Contains(guideRes.Output, want) {
			t.Errorf("/help guide lacks %q:\n%s", want, guideRes.Output)
		}
	}
}

func TestMemorySyncMenuConnectReplaceAndDisconnect(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	cfgPath := filepath.Join(homeDir, "config.yaml")
	envPath := filepath.Join(homeDir, ".env")
	baseYAML := "providers:\n  default:\n    base_url: http://127.0.0.1:11434/v1\nmodels:\n  main:\n    provider: default\n    model: m\n"
	if err := os.WriteFile(cfgPath, []byte(baseYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	loadCfg := func() (config.Config, error) {
		return config.Load(
			config.WithGlobalConfigPath(cfgPath),
			config.WithDotEnvPath(envPath),
			config.WithEnvLookup(func(string) (string, bool) { return "", false }),
		)
	}
	cfg, err := loadCfg()
	if err != nil {
		t.Fatal(err)
	}

	picker := &scriptPicker{
		// Hub: 3 (Sync) -> Sync menu (local): 0 (Connect to memory-zone)
		picks:   []int{3, 0},
		lines:   []string{"https://zone.example"},
		secrets: []string{"rk-bad", "rk-good"},
	}
	sr := slash.NewRouter(slash.Options{
		PinnedMemory: memory.NewPinnedStore(t.TempDir()),
		Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: homeDir},
		Config:       cfg,
		Picker:       picker,
		MemoryGraph:  &fakeGraphReader{},
		Reload:       loadCfg,
		CheckRemote: func(_ context.Context, _ string, key config.Secret) ui.KeyCheck {
			if key.Value() == "rk-good" {
				return ui.KeyCheck{}
			}
			return ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}
		},
	})

	res, err := sr.Dispatch(context.Background(), "/memory")
	if err != nil {
		t.Fatalf("/memory sync connect: %v", err)
	}
	if !strings.Contains(res.Output, "connected to Memory Zone at https://zone.example") ||
		!strings.Contains(res.Output, "memory graph sync is now active") {
		t.Fatalf("connect output = %q", res.Output)
	}
	if strings.Contains(res.Output, "rk-good") || strings.Contains(res.Output, "rk-bad") {
		t.Fatalf("connect output leaked secret: %q", res.Output)
	}

	// Connected Sync menu -> Replace API key (2).
	picker.picks = []int{3, 2}
	picker.secrets = []string{"rk-good"}
	res, err = sr.Dispatch(context.Background(), "/memory")
	if err != nil || !strings.Contains(res.Output, "replaced Memory Zone API key") {
		t.Fatalf("replace key = (%+v, %v)", res, err)
	}

	// Connected Sync menu -> Disconnect (3) -> Remove the key too (0).
	picker.picks = []int{3, 3, 0}
	res, err = sr.Dispatch(context.Background(), "/memory")
	if err != nil || !strings.Contains(res.Output, "disconnected from Memory Zone (local only)") ||
		!strings.Contains(res.Output, "removed KODE_REMOTE_API_KEY") {
		t.Fatalf("disconnect = (%+v, %v)", res, err)
	}
	if res, err := sr.Dispatch(context.Background(), "/memory disconnect"); err != nil || !strings.Contains(res.Output, "already local only") {
		t.Fatalf("second disconnect = (%+v, %v)", res, err)
	}
}

func TestMemoryConnectShortcutsAndNonInteractive(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	cfgPath := filepath.Join(homeDir, "config.yaml")
	envPath := filepath.Join(homeDir, ".env")
	baseYAML := "providers:\n  default:\n    base_url: http://127.0.0.1:11434/v1\nmodels:\n  main:\n    provider: default\n    model: m\n"
	if err := os.WriteFile(cfgPath, []byte(baseYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	loadCfg := func() (config.Config, error) {
		return config.Load(
			config.WithGlobalConfigPath(cfgPath),
			config.WithDotEnvPath(envPath),
			config.WithEnvLookup(func(string) (string, bool) { return "", false }),
		)
	}
	cfg, _ := loadCfg()

	plain := slash.NewRouter(slash.Options{
		PinnedMemory: memory.NewPinnedStore(t.TempDir()),
		Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: homeDir},
		Config:       cfg,
		Reload:       loadCfg,
	})
	if _, err := plain.Dispatch(context.Background(), "/memory connect"); err == nil {
		t.Fatal("expected error for non-interactive /memory connect without URL")
	}
	res, err := plain.Dispatch(context.Background(), "/memory connect https://zone.example")
	if err != nil || !strings.Contains(res.Output, "connected to Memory Zone at https://zone.example") ||
		!strings.Contains(res.Output, "KODE_REMOTE_API_KEY") {
		t.Fatalf("non-interactive connect = (%+v, %v)", res, err)
	}

	// Nobody can type the key of another server here, and the saved one is not
	// for it.
	withKey := cfg
	withKey.Remote = config.RemoteConfig{Mode: "sync", URL: "https://old.example", APIKey: config.NewSecret("rk-old")}
	moved := slash.NewRouter(slash.Options{
		PinnedMemory: memory.NewPinnedStore(t.TempDir()),
		Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: homeDir},
		Config:       withKey,
		Reload:       loadCfg,
	})
	if res, err := moved.Dispatch(context.Background(), "/memory connect https://new.example"); err == nil || !strings.Contains(err.Error(), "key of another server") {
		t.Fatalf("connect to another server with the saved key = (%+v, %v), want a refusal", res, err)
	}

	// Connected is only said when the project of this folder is.
	for why, want := range map[string]string{"": "connected to Memory Zone at https://zone.example", "you said no": "saved, but not connected to Memory Zone at https://zone.example"} {
		asked := slash.NewRouter(slash.Options{
			PinnedMemory: memory.NewPinnedStore(t.TempDir()), Workspace: config.WorkspacePaths{CWD: "/repo", HomeDir: homeDir}, Config: cfg,
			Picker: &scriptPicker{secrets: []string{"rk-1"}}, Reload: loadCfg, ConnectProject: func(context.Context) string { return why },
		})
		if res, err := asked.Dispatch(t.Context(), "/memory connect https://zone.example"); err != nil || !strings.HasPrefix(res.Output, want) || !strings.Contains(res.Output, why) {
			t.Errorf("connect with %q = (%+v, %v)", why, res, err)
		}
	}

	// A folder whose address has changed only has to be asked about: the server and
	// its key are known.
	for why, want := range map[string]string{"": "connected to Memory Zone at https://old.example", "you said no": "you said no"} {
		renamed := slash.NewRouter(slash.Options{
			PinnedMemory: memory.NewPinnedStore(t.TempDir()), Workspace: config.WorkspacePaths{CWD: "/repo", HomeDir: homeDir}, Config: withKey,
			Picker: &scriptPicker{}, ConnectProject: func(context.Context) string { return why }, ProjectWaits: func(context.Context) bool { return true },
		})
		if res, err := renamed.Dispatch(t.Context(), "/memory connect"); err != nil || res.Output != want {
			t.Errorf("connect of a renamed folder = (%+v, %v), want %q", res, err, want)
		}
	}

	picker := &scriptPicker{secrets: []string{"rk-1"}}
	shadowed := slash.NewRouter(slash.Options{
		PinnedMemory: memory.NewPinnedStore(t.TempDir()),
		Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: homeDir},
		Config:       cfg,
		Picker:       picker,
		Reload: func() (config.Config, error) {
			c, err := loadCfg()
			c.Remote.URL = "https://env-override.example"
			return c, err
		},
	})
	res, err = shadowed.Dispatch(context.Background(), "/memory connect https://zone.example")
	if err != nil || !strings.Contains(res.Output, "KODE_REMOTE_URL") {
		t.Fatalf("shadowed connect = (%+v, %v)", res, err)
	}
}

// The names of facts come from a model or from a server.
func TestMemoryFactsShowsControlCharactersAsEscapes(t *testing.T) {
	t.Parallel()
	sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{graph: memory.Graph{
		Nodes: []memory.GraphNode{{ID: "1", Name: "kode\x1b[2J"}, {ID: "2", Name: "alice\u202egnp.exe"}},
		Edges: []memory.GraphEdge{{ID: "10", From: "2", To: "1", Relation: "works\x07on", Origin: memory.OriginServer}},
	}}})
	res, err := sr.Dispatch(t.Context(), "/memory facts")
	if err != nil || strings.ContainsAny(res.Output, "\x1b\u202e\x07") || !strings.Contains(res.Output, "kode") {
		t.Errorf("%q, %v", res.Output, err)
	}
}

// What the user wants in every project has its own row, and is no fact of this one.
func TestMemoryOfEveryProjectIsShownAndCleared(t *testing.T) {
	t.Parallel()
	user := memory.NewPinnedStore(t.TempDir())
	changed, shared := 0, 0
	picker := &scriptPicker{picks: []int{4, 1, 4, 0, 4, 2}, lines: []string{"commit in English"}}
	cfg := config.Config{}
	cfg.Remote.Mode = "sync"
	sr, pinned := newMemoryRouter(t, slash.Options{
		Picker: picker, Config: cfg, MemoryGraph: &fakeGraphReader{}, UserMemory: user, OnUserMemory: func() { changed++ },
		ShareNote: func(context.Context, string) error { shared++; return nil },
	})
	for i, want := range []string{"/MEMORY.md (1/150 lines)", "  - commit in English", "/MEMORY.md cleared"} {
		res, err := sr.Dispatch(t.Context(), "/memory")
		if err != nil || !strings.Contains(res.Output, want) {
			t.Fatalf("step %d: %q, %v, want %q", i, res.Output, err, want)
		}
	}
	_, here, _ := pinned.Load()
	_, left, _ := user.Load()
	if here != 0 || left != 0 || changed != 2 || shared != 0 {
		t.Errorf("project %d lines, user %d, told %d times, shared %d", here, left, changed, shared)
	}
}
