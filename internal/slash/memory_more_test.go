package slash_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/slash"
)

// faultyPicker is a scripted terminal whose Confirm, AskLine or AskSecret can
// refuse or fail the way a real one does.
type faultyPicker struct {
	scriptPicker
	confirms     []bool
	confirmErr   error
	askLineErr   error
	askSecretErr error
}

func (p *faultyPicker) Confirm(ctx context.Context, question string) (bool, error) {
	if p.confirmErr != nil {
		return false, p.confirmErr
	}
	if len(p.confirms) > 0 {
		yes := p.confirms[0]
		p.confirms = p.confirms[1:]
		return yes, nil
	}
	return p.scriptPicker.Confirm(ctx, question)
}

func (p *faultyPicker) AskLine(ctx context.Context, label, def string) (string, bool, error) {
	if p.askLineErr != nil {
		return "", false, p.askLineErr
	}
	return p.scriptPicker.AskLine(ctx, label, def)
}

func (p *faultyPicker) AskSecret(ctx context.Context, label string) (config.Secret, bool, error) {
	if p.askSecretErr != nil {
		return config.Secret{}, false, p.askSecretErr
	}
	return p.scriptPicker.AskSecret(ctx, label)
}

// A pinned memory store that is missing or broken fails the command with the
// store's reason, and a full MEMORY.md refuses another note without changing.
func TestMemoryPinnedStoreErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no pinned store", func(t *testing.T) {
		t.Parallel()
		sr := slash.NewRouter(slash.Options{Workspace: config.WorkspacePaths{CWD: "/repo"}})
		if _, err := sr.Dispatch(ctx, "/memory"); err == nil || !strings.Contains(err.Error(), "pinned memory store is not initialized") {
			t.Fatalf("/memory without a pinned store = %v", err)
		}
	})

	t.Run("MEMORY.md is a directory", func(t *testing.T) {
		t.Parallel()
		pinned := memory.NewPinnedStore(t.TempDir())
		if err := os.MkdirAll(filepath.Join(pinned.Path(), "inner"), 0o700); err != nil {
			t.Fatal(err)
		}
		sr := slash.NewRouter(slash.Options{PinnedMemory: pinned, Workspace: config.WorkspacePaths{CWD: "/repo"}})
		if _, err := sr.Dispatch(ctx, "/memory"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("/memory with a directory MEMORY.md = %v, want the read error", err)
		}
		if _, err := sr.Dispatch(ctx, "/memory clear"); err == nil {
			t.Fatal("/memory clear over a non-empty MEMORY.md directory did not fail")
		}
	})

	t.Run("over the line limit", func(t *testing.T) {
		t.Parallel()
		pinned := memory.NewPinnedStore(t.TempDir())
		if err := os.MkdirAll(filepath.Dir(pinned.Path()), 0o700); err != nil {
			t.Fatal(err)
		}
		full := strings.Repeat("- note\n", memory.MaxPinnedLines)
		if err := os.WriteFile(pinned.Path(), []byte(full), 0o600); err != nil {
			t.Fatal(err)
		}
		sr := slash.NewRouter(slash.Options{PinnedMemory: pinned, Workspace: config.WorkspacePaths{CWD: "/repo"}})
		if _, err := sr.Dispatch(ctx, "/memory add one more"); err == nil || !strings.Contains(err.Error(), "150-line limit") {
			t.Fatalf("/memory add over 150 lines = %v", err)
		}
		content, lines, err := pinned.Load()
		if err != nil || lines != memory.MaxPinnedLines || strings.Contains(content, "one more") {
			t.Errorf("MEMORY.md changed after the refused add: %d lines, err %v", lines, err)
		}
	})
}

// A memory graph that cannot be read is reported where the user asked, as
// text when the answer is only printed and as an error when a dialog runs.
func TestMemoryGraphFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("summary line says facts are unavailable", func(t *testing.T) {
		t.Parallel()
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{statsErr: errors.New("stats down")}})
		res, err := sr.Dispatch(ctx, "/memory")
		if err != nil || !strings.Contains(res.Output, "facts: unavailable (stats down)") {
			t.Fatalf("/memory with failing stats = (%+v, %v)", res, err)
		}
	})

	t.Run("hub and sync fail on a stats error", func(t *testing.T) {
		t.Parallel()
		graph := &fakeGraphReader{statsErr: errors.New("stats down")}
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph, Picker: &scriptPicker{}})
		if _, err := sr.Dispatch(ctx, "/memory"); err == nil || !strings.Contains(err.Error(), "stats down") {
			t.Errorf("/memory hub = %v, want the stats error", err)
		}
		plain, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph})
		if _, err := plain.Dispatch(ctx, "/memory sync"); err == nil || !strings.Contains(err.Error(), "stats down") {
			t.Errorf("/memory sync = %v, want the stats error", err)
		}
	})

	t.Run("facts fail on a query error", func(t *testing.T) {
		t.Parallel()
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{err: errors.New("memory db is locked")}})
		if _, err := sr.Dispatch(ctx, "/memory facts kode"); err == nil || !strings.Contains(err.Error(), "memory db is locked") {
			t.Fatalf("/memory facts = %v, want the query error", err)
		}
	})

	t.Run("graph reports the query error with and without a viewer", func(t *testing.T) {
		t.Parallel()
		graph := &fakeGraphReader{err: errors.New("memory db is locked")}
		still, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph})
		if _, err := still.Dispatch(ctx, "/memory graph"); err == nil || !strings.Contains(err.Error(), "memory db is locked") {
			t.Errorf("/memory graph still frame = %v, want the query error", err)
		}
		view := &fakeGraphView{interactive: true}
		shown, _ := newMemoryRouter(t, slash.Options{MemoryGraph: graph, GraphView: view})
		if _, err := shown.Dispatch(ctx, "/memory graph"); err == nil || !strings.Contains(err.Error(), "memory db is locked") {
			t.Errorf("/memory graph in the viewer = %v, want the query error", err)
		}
		if view.calls != 1 {
			t.Errorf("the viewer ran %d times, want 1", view.calls)
		}
	})

	t.Run("facts without the memory graph", func(t *testing.T) {
		t.Parallel()
		sr, _ := newMemoryRouter(t, slash.Options{})
		if _, err := sr.Dispatch(ctx, "/memory facts"); err == nil || !strings.Contains(err.Error(), "the memory graph is not available in this session") {
			t.Fatalf("/memory facts without the graph = %v", err)
		}
	})

	t.Run("unknown entity without a viewer", func(t *testing.T) {
		t.Parallel()
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{err: memory.ErrEntityNotFound}})
		if _, err := sr.Dispatch(ctx, "/memory graph nobody"); err == nil || !strings.Contains(err.Error(), `no memory entity named "nobody"`) {
			t.Fatalf("/memory graph nobody = %v", err)
		}
	})
}

// /memory facts says when nothing matched, counts what the graph left out and
// cuts a long list short.
func TestMemoryFactsListBounds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no facts yet", func(t *testing.T) {
		t.Parallel()
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{}})
		res, err := sr.Dispatch(ctx, "/memory facts")
		if err != nil || !strings.Contains(res.Output, "no facts in memory yet; kode keeps one when the model calls memory_upsert") {
			t.Fatalf("/memory facts on an empty graph = (%+v, %v)", res, err)
		}
	})

	t.Run("no match", func(t *testing.T) {
		t.Parallel()
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{graph: memoryTestGraph()}})
		res, err := sr.Dispatch(ctx, "/memory facts zzz")
		if err != nil || res.Output != `no current facts match "zzz"` {
			t.Fatalf("/memory facts zzz = (%+v, %v)", res, err)
		}
	})

	t.Run("edges left out by the graph", func(t *testing.T) {
		t.Parallel()
		graph := memoryTestGraph()
		graph.Truncated.Edges = 4
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{graph: graph}})
		res, err := sr.Dispatch(ctx, "/memory facts")
		if err != nil || !strings.Contains(res.Output, "· 4 more not listed (/memory facts <query> narrows)") {
			t.Fatalf("/memory facts with truncated edges = (%+v, %v)", res, err)
		}
	})

	t.Run("more than fifty facts", func(t *testing.T) {
		t.Parallel()
		graph := memory.Graph{
			Nodes: []memory.GraphNode{{ID: "1", Name: "s"}, {ID: "2", Name: "t"}},
		}
		for i := range 52 {
			graph.Edges = append(graph.Edges, memory.GraphEdge{
				ID: string(rune('a' + i%26)), From: "1", To: "2", Relation: "rel", Origin: memory.OriginLocal,
			})
		}
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{graph: graph}})
		res, err := sr.Dispatch(ctx, "/memory facts")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"52 current facts", "  unknown  s rel t  [local]", "\n  … 2 more"} {
			if !strings.Contains(res.Output, want) {
				t.Errorf("/memory facts lacks %q:\n%s", want, res.Output)
			}
		}
	})

	t.Run("picker cancelled", func(t *testing.T) {
		t.Parallel()
		picker := &scriptPicker{picks: []int{-1}}
		sr, _ := newMemoryRouter(t, slash.Options{MemoryGraph: &fakeGraphReader{graph: memoryTestGraph()}, Picker: picker})
		res, err := sr.Dispatch(ctx, "/memory facts")
		if err != nil || res.Output != "cancelled" {
			t.Fatalf("/memory facts with a cancelled picker = (%+v, %v)", res, err)
		}
		if len(picker.titles) != 1 || !strings.Contains(picker.titles[0], "Facts · 2 current") {
			t.Errorf("picker title = %v", picker.titles)
		}
	})
}

// The hub's Facts and Graph rows open their flows.
func TestMemoryHubFactsAndGraphRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	picker := &scriptPicker{picks: []int{1}}
	sr, _ := newMemoryRouter(t, slash.Options{Picker: picker, MemoryGraph: &fakeGraphReader{}})
	res, err := sr.Dispatch(ctx, "/memory")
	if err != nil || !strings.Contains(res.Output, "no facts in memory yet") {
		t.Fatalf("hub Facts row = (%+v, %v)", res, err)
	}
	picker.picks = []int{2}
	res, err = sr.Dispatch(ctx, "/memory")
	if err != nil || !strings.Contains(res.Output, "/tui fullscreen") {
		t.Fatalf("hub Graph row = (%+v, %v)", res, err)
	}
}

// The Pinned menu lists MEMORY.md; every dialog closed or failed leaves the
// file as it was.
func TestMemoryPinnedMenuDialogs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	picker := &faultyPicker{scriptPicker: scriptPicker{picks: []int{0, -1}}}
	sr, pinned := newMemoryRouter(t, slash.Options{Picker: picker})
	if _, err := pinned.Append("- keep me"); err != nil {
		t.Fatal(err)
	}
	if res, err := sr.Dispatch(ctx, "/memory"); err != nil || res.Output != "cancelled" {
		t.Fatalf("closed pinned menu = (%+v, %v)", res, err)
	}
	// Add a note with the line dialog cancelled.
	picker.picks = []int{0, 1}
	if res, err := sr.Dispatch(ctx, "/memory"); err != nil || res.Output != "cancelled" {
		t.Fatalf("cancelled note dialog = (%+v, %v)", res, err)
	}
	// The line dialog fails.
	picker.picks = []int{0, 1}
	picker.askLineErr = errors.New("terminal closed")
	if _, err := sr.Dispatch(ctx, "/memory"); err == nil || !strings.Contains(err.Error(), "terminal closed") {
		t.Fatalf("failing note dialog = %v", err)
	}
	picker.askLineErr = nil
	// Clear refused.
	picker.picks = []int{0, 2}
	picker.confirms = []bool{false}
	if res, err := sr.Dispatch(ctx, "/memory"); err != nil || res.Output != "cancelled" {
		t.Fatalf("refused clear = (%+v, %v)", res, err)
	}
	content, lines, err := pinned.Load()
	if err != nil || lines != 1 || !strings.Contains(content, "keep me") {
		t.Errorf("MEMORY.md changed after cancelled dialogs: %q (%v)", content, err)
	}
	// Clear confirmation fails.
	picker.picks = []int{0, 2}
	picker.confirmErr = errors.New("terminal closes")
	if _, err := sr.Dispatch(ctx, "/memory"); err == nil || !strings.Contains(err.Error(), "terminal closes") {
		t.Fatalf("failing clear dialog = %v", err)
	}
}

// The Sync menu of a local-only session offers to connect or show the status,
// and a closed menu changes nothing.
func TestMemorySyncMenuLocalOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	picker := &scriptPicker{picks: []int{3, -1}}
	sr, _ := newMemoryRouter(t, slash.Options{Picker: picker, Config: config.Config{}})
	if res, err := sr.Dispatch(ctx, "/memory"); err != nil || res.Output != "cancelled" {
		t.Fatalf("closed local sync menu = (%+v, %v)", res, err)
	}
	picker.picks = []int{3, 1}
	res, err := sr.Dispatch(ctx, "/memory")
	if err != nil || !strings.Contains(res.Output, "memory sync: local only (remote.mode is local)") {
		t.Fatalf("local sync status = (%+v, %v)", res, err)
	}
}

// The Sync menu of a connected session names its key state per row and shows
// the sync status; a closed menu changes nothing.
func TestMemorySyncMenuConnected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		key      config.Secret
		wantNote string
	}{
		{"no key", config.Secret{}, "no key"},
		{"key without a variable name", config.NewSecret("rk"), "key set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{}
			cfg.Remote = config.RemoteConfig{Mode: "sync", URL: "https://zone.example", APIKey: tc.key}
			picker := &scriptPicker{picks: []int{3, -1}}
			sr, _ := newMemoryRouter(t, slash.Options{Picker: picker, Config: cfg})
			if res, err := sr.Dispatch(ctx, "/memory"); err != nil || res.Output != "cancelled" {
				t.Fatalf("closed connected sync menu = (%+v, %v)", res, err)
			}
			note := ""
			for _, it := range picker.items[len(picker.items)-1] {
				if it.Label == "Replace API key" {
					note = it.Note
				}
			}
			if note != tc.wantNote {
				t.Errorf("key row note = %q, want %q", note, tc.wantNote)
			}
		})
	}

	cfg := config.Config{}
	cfg.Remote = config.RemoteConfig{Mode: "sync", URL: "https://zone.example", APIKeyEnv: "KODE_REMOTE_API_KEY"}
	picker := &scriptPicker{picks: []int{3, 0}}
	sr, _ := newMemoryRouter(t, slash.Options{Picker: picker, Config: cfg})
	res, err := sr.Dispatch(ctx, "/memory")
	if err != nil || !strings.Contains(res.Output, "memory sync: memory-zone at https://zone.example") ||
		!strings.Contains(res.Output, "project: unknown (no git remote)") {
		t.Fatalf("connected sync status = (%+v, %v)", res, err)
	}
}

// lastPullPattern matches the last pull line with its age and local date.
var lastPullPattern = regexp.MustCompile(`last change from the server: .+ \(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\)`)

// The hub's Sync row counts the facts the server failed to take, and /memory
// sync tells when the last pull happened.
func TestMemorySyncStatusShowsLastPullAndFailedOutbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cfg := config.Config{}
	cfg.Remote = config.RemoteConfig{Mode: "sync", URL: "https://zone.example"}
	graph := &fakeGraphReader{stats: memory.GraphStats{
		OutboxPending: 2, OutboxFailed: 3, OutboxError: "quota used up",
		LastPull: time.Now().Add(-10 * time.Minute),
	}}
	picker := &scriptPicker{picks: []int{-1}}
	sr, _ := newMemoryRouter(t, slash.Options{Picker: picker, Config: cfg, MemoryGraph: graph})
	if res, err := sr.Dispatch(ctx, "/memory"); err != nil || res.Output != "cancelled" {
		t.Fatalf("hub = (%+v, %v)", res, err)
	}
	syncNote := ""
	for _, it := range picker.items[0] {
		if it.Label == "Sync" {
			syncNote = it.Note
		}
	}
	if !strings.Contains(syncNote, "3 failed at the server") {
		t.Errorf("Sync row note = %q, want the failed count", syncNote)
	}

	status, _ := newMemoryRouter(t, slash.Options{
		Config: cfg, MemoryGraph: graph,
		MemoryKey: func(context.Context) string { return "github.com/acme/kode" },
	})
	res, err := status.Dispatch(ctx, "/memory sync")
	if err != nil || !lastPullPattern.MatchString(res.Output) ||
		!strings.Contains(res.Output, "3 facts failed at the server: quota used up") {
		t.Fatalf("/memory sync = (%+v, %v)", res, err)
	}
}

// remoteHome is a kode home with a config.yaml and .env that the session
// reloads from after /memory connect, disconnect or replace.
type remoteHome struct {
	home, cfgPath, envPath string
}

const remoteBaseYAML = "providers:\n  default:\n    base_url: http://127.0.0.1:11434/v1\nmodels:\n  main:\n    provider: default\n    model: m\n"

const remoteSyncYAML = remoteBaseYAML + "remote:\n  mode: sync\n  url: https://zone.example\n  api_key_env: KODE_REMOTE_API_KEY\n"

func newRemoteHome(t *testing.T, yamlText, dotEnv string) *remoteHome {
	t.Helper()
	h := &remoteHome{home: t.TempDir()}
	h.cfgPath = filepath.Join(h.home, "config.yaml")
	h.envPath = filepath.Join(h.home, ".env")
	if err := os.WriteFile(h.cfgPath, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.envPath, []byte(dotEnv), 0o600); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *remoteHome) load() (config.Config, error) {
	return config.Load(
		config.WithGlobalConfigPath(h.cfgPath),
		config.WithDotEnvPath(h.envPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
}

func (h *remoteHome) read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// router starts a session in h with picker answering (nil when nobody can
// answer) and tweak applied last.
func (h *remoteHome) router(t *testing.T, picker slash.SessionPicker, tweak func(*slash.Options)) *slash.Router {
	t.Helper()
	cfg, err := h.load()
	if err != nil {
		t.Fatal(err)
	}
	opts := slash.Options{
		PinnedMemory: memory.NewPinnedStore(t.TempDir()),
		Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: h.home, UserHomeDir: h.home},
		Config:       cfg,
		Reload:       h.load,
	}
	if picker != nil {
		opts.Picker = picker
	}
	if tweak != nil {
		tweak(&opts)
	}
	return slash.NewRouter(opts)
}

// /memory connect through the dialogs: the saved URL and key are reused, a
// cancelled dialog changes nothing, and a bad URL is refused.
func TestMemoryConnectDialogs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("edit URL keeps the current URL and key", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteSyncYAML, "KODE_REMOTE_API_KEY=rk-old\n")
		dlg := &scriptDialogs{
			picks:   []pickAnswer{{idx: 3}, {idx: 1}},
			lines:   []string{""},
			secrets: []string{""},
		}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory")
		if err != nil || !strings.Contains(res.Output, "connected to memory-zone at https://zone.example") {
			t.Fatalf("edit URL = (%+v, %v)", res, err)
		}
		if got := h.read(t, h.envPath); !strings.Contains(got, "KODE_REMOTE_API_KEY=rk-old") {
			t.Errorf(".env lost the kept key: %q", got)
		}
		cfg, err := h.load()
		if err != nil || cfg.Remote.Mode != "sync" || cfg.Remote.URL != "https://zone.example" {
			t.Errorf("saved remote = (%+v, %v)", cfg.Remote, err)
		}
	})

	t.Run("cancelled URL prompt", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		dlg := &scriptDialogs{picks: []pickAnswer{{idx: 3}, {idx: 0}}}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory")
		if err != nil || res.Output != "cancelled" {
			t.Fatalf("cancelled URL prompt = (%+v, %v)", res, err)
		}
		if cfg, _ := h.load(); cfg.Remote.Mode == "sync" {
			t.Errorf("remote.mode changed after the cancelled prompt: %q", cfg.Remote.Mode)
		}
	})

	t.Run("cancelled key prompt", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		dlg := &scriptDialogs{picks: []pickAnswer{{idx: 3}, {idx: 0}}, lines: []string{"https://zone.example"}}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory")
		if err != nil || res.Output != "cancelled" {
			t.Fatalf("cancelled key prompt = (%+v, %v)", res, err)
		}
		if cfg, _ := h.load(); cfg.Remote.Mode == "sync" {
			t.Errorf("remote.mode changed after the cancelled key prompt: %q", cfg.Remote.Mode)
		}
	})

	t.Run("bad URL typed interactively", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		if _, err := h.router(t, &scriptDialogs{}, nil).Dispatch(ctx, "/memory connect ftp://zone.example"); err == nil || !strings.Contains(err.Error(), "not an absolute URL") {
			t.Fatalf("interactive bad URL = %v", err)
		}
	})

	t.Run("bad URL without a terminal", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		if _, err := h.router(t, nil, nil).Dispatch(ctx, "/memory connect not-a-url"); err == nil || !strings.Contains(err.Error(), "not an absolute URL") {
			t.Fatalf("non-interactive bad URL = %v", err)
		}
	})
}

// /memory connect reports what the reloaded config says overrides the saved
// settings, and when there is nobody to reload or the reload fails.
func TestMemoryConnectReloadOutcomes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no reload callback", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		sr := h.router(t, nil, func(o *slash.Options) { o.Reload = nil })
		res, err := sr.Dispatch(ctx, "/memory connect https://zone.example")
		if err != nil || !strings.Contains(res.Output, "the change applies from the next start") {
			t.Fatalf("connect without reload = (%+v, %v)", res, err)
		}
	})

	t.Run("reload failure", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		sr := h.router(t, nil, func(o *slash.Options) {
			o.Reload = func() (config.Config, error) { return config.Config{}, errors.New("bad yaml") }
		})
		if _, err := sr.Dispatch(ctx, "/memory connect https://zone.example"); err == nil || !strings.Contains(err.Error(), "saved, but reloading the config failed: bad yaml") {
			t.Fatalf("connect with a failing reload = %v", err)
		}
	})

	t.Run("environment overrides are named", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		sr := h.router(t, &scriptDialogs{secrets: []string{"rk-new"}}, func(o *slash.Options) {
			o.Reload = func() (config.Config, error) {
				cfg, err := h.load()
				if err != nil {
					return config.Config{}, err
				}
				cfg.Remote.Mode = "local"
				cfg.Remote.URL = "https://env-override.example"
				cfg.Remote.APIKey = config.NewSecret("rk-env")
				return cfg, nil
			}
		})
		res, err := sr.Dispatch(ctx, "/memory connect https://zone.example")
		if err != nil {
			t.Fatalf("connect with overrides: %v", err)
		}
		for _, want := range []string{
			"overrides the saved remote.mode; this session uses local",
			"overrides the saved remote.url; this session uses https://env-override.example",
			"KODE_REMOTE_API_KEY is set in the environment and overrides the key saved in",
		} {
			if !strings.Contains(res.Output, want) {
				t.Errorf("connect output lacks %q:\n%s", want, res.Output)
			}
		}
	})
}

// /memory connect fails cleanly when there is no kode home or no config.yaml to
// save into.
func TestMemoryConnectNeedsAConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no kode home", func(t *testing.T) {
		t.Parallel()
		sr := slash.NewRouter(slash.Options{
			PinnedMemory: memory.NewPinnedStore(t.TempDir()),
			Workspace:    config.WorkspacePaths{CWD: "/repo"},
			Config:       config.DefaultConfig(),
		})
		if _, err := sr.Dispatch(ctx, "/memory connect https://zone.example"); err == nil || !strings.Contains(err.Error(), "no kode home directory") {
			t.Fatalf("connect without a kode home = %v", err)
		}
	})

	t.Run("no config.yaml", func(t *testing.T) {
		t.Parallel()
		sr := slash.NewRouter(slash.Options{
			PinnedMemory: memory.NewPinnedStore(t.TempDir()),
			Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: t.TempDir()},
			Config:       config.DefaultConfig(),
		})
		if _, err := sr.Dispatch(ctx, "/memory connect https://zone.example"); err == nil || !strings.Contains(err.Error(), "does not exist; /setup creates it") {
			t.Fatalf("connect without config.yaml = %v", err)
		}
	})
}

// A connected session about to change remote settings with no config.yaml to
// save into fails with the message /setup is the way out.
func TestMemoryRemoteActionsNeedAConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("replace key", func(t *testing.T) {
		t.Parallel()
		cfg := config.DefaultConfig()
		cfg.Remote = config.RemoteConfig{Mode: "sync", URL: "https://zone.example"}
		sr := slash.NewRouter(slash.Options{
			PinnedMemory: memory.NewPinnedStore(t.TempDir()),
			Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: t.TempDir()},
			Config:       cfg,
			Picker:       &scriptPicker{picks: []int{3, 2}},
		})
		if _, err := sr.Dispatch(ctx, "/memory"); err == nil || !strings.Contains(err.Error(), "does not exist; /setup creates it") {
			t.Fatalf("replace key without config.yaml = %v", err)
		}
	})

	t.Run("disconnect", func(t *testing.T) {
		t.Parallel()
		cfg := config.DefaultConfig()
		cfg.Remote = config.RemoteConfig{Mode: "sync", URL: "https://zone.example"}
		sr := slash.NewRouter(slash.Options{
			PinnedMemory: memory.NewPinnedStore(t.TempDir()),
			Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: t.TempDir()},
			Config:       cfg,
		})
		if _, err := sr.Dispatch(ctx, "/memory disconnect"); err == nil || !strings.Contains(err.Error(), "does not exist; /setup creates it") {
			t.Fatalf("disconnect without config.yaml = %v", err)
		}
	})
}

// syncOnly makes the session believe it is connected to memory-zone.
func syncOnly(o *slash.Options) {
	o.Config.Remote = config.RemoteConfig{Mode: "sync", URL: "https://zone.example"}
}

// A config.yaml that is not a readable file fails the save of connect, replace
// key and disconnect with the config error, after nothing was changed.
func TestMemoryRemoteSaveFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		line   string
		picker slash.SessionPicker
		tweak  func(*slash.Options)
	}{
		{
			name:   "connect",
			line:   "/memory connect https://zone.example",
			picker: nil,
		},
		{
			name:   "replace key",
			line:   "/memory",
			picker: &scriptDialogs{picks: []pickAnswer{{idx: 3}, {idx: 2}}, secrets: []string{"rk"}},
			tweak:  syncOnly,
		},
		{
			name:   "disconnect",
			line:   "/memory disconnect",
			picker: &scriptDialogs{confirms: []bool{true}},
			tweak:  syncOnly,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			if err := os.MkdirAll(filepath.Join(home, "config.yaml"), 0o700); err != nil {
				t.Fatal(err)
			}
			opts := slash.Options{
				PinnedMemory: memory.NewPinnedStore(t.TempDir()),
				Workspace:    config.WorkspacePaths{CWD: "/repo", HomeDir: home},
				Config:       config.DefaultConfig(),
			}
			if tc.picker != nil {
				opts.Picker = tc.picker
			}
			if tc.tweak != nil {
				tc.tweak(&opts)
			}
			_, err := slash.NewRouter(opts).Dispatch(ctx, tc.line)
			if err == nil || !strings.Contains(err.Error(), "config.yaml") {
				t.Fatalf("%s into a broken config = %v, want the save error", tc.name, err)
			}
		})
	}
}

// /memory replace key: only when connected, cancelled leaves the key alone,
// and Enter on a local server removes it.
func TestMemoryReplaceRemoteKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("only when connected", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteBaseYAML, "")
		picker := &scriptPicker{picks: []int{3, 2}}
		sr := h.router(t, picker, func(o *slash.Options) {
			o.Config.Remote = config.RemoteConfig{Mode: "sync"}
		})
		res, err := sr.Dispatch(ctx, "/memory")
		if err != nil || res.Output != "memory sync is local only; run /memory connect first" {
			t.Fatalf("replace without a URL = (%+v, %v)", res, err)
		}
	})

	t.Run("cancelled dialog", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteSyncYAML, "KODE_REMOTE_API_KEY=rk-old\n")
		dlg := &scriptDialogs{picks: []pickAnswer{{idx: 3}, {idx: 2}}}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory")
		if err != nil || res.Output != "cancelled" {
			t.Fatalf("cancelled key dialog = (%+v, %v)", res, err)
		}
		if got := h.read(t, h.envPath); !strings.Contains(got, "KODE_REMOTE_API_KEY=rk-old") {
			t.Errorf(".env changed: %q", got)
		}
	})

	t.Run("Enter on a local server removes the key", func(t *testing.T) {
		t.Parallel()
		localYAML := remoteBaseYAML + "remote:\n  mode: sync\n  url: http://127.0.0.1:11434/v1\n  api_key_env: KODE_REMOTE_API_KEY\n"
		h := newRemoteHome(t, localYAML, "KODE_REMOTE_API_KEY=rk-old\n")
		dlg := &scriptDialogs{picks: []pickAnswer{{idx: 3}, {idx: 2}}, secrets: []string{""}}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory")
		if err != nil || !strings.HasPrefix(res.Output, "removed memory-zone API key") {
			t.Fatalf("removing the key = (%+v, %v)", res, err)
		}
		if got := h.read(t, h.envPath); strings.Contains(got, "KODE_REMOTE_API_KEY") {
			t.Errorf(".env still holds the key: %q", got)
		}
		if cfg, err := h.load(); err != nil || !cfg.Remote.APIKey.IsEmpty() || cfg.Remote.Mode != "sync" {
			t.Errorf("remote after removing the key = (%+v, %v)", cfg.Remote, err)
		}
	})

	t.Run("dialog error", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteSyncYAML, "KODE_REMOTE_API_KEY=rk-old\n")
		picker := &faultyPicker{scriptPicker: scriptPicker{picks: []int{3, 2}}, askSecretErr: errors.New("terminal gone")}
		if _, err := h.router(t, picker, nil).Dispatch(ctx, "/memory"); err == nil || !strings.Contains(err.Error(), "terminal gone") {
			t.Fatalf("replace key with a failing dialog = %v", err)
		}
	})
}

// /memory disconnect: a refused or cancelled dialog changes nothing, and a key
// another provider reads from .env is kept.
func TestMemoryDisconnectMemoryZone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("confirm cancelled", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteSyncYAML, "KODE_REMOTE_API_KEY=rk-old\n")
		dlg := &scriptDialogs{confirms: []bool{false}}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory disconnect")
		if err != nil || res.Output != "cancelled" {
			t.Fatalf("refused disconnect = (%+v, %v)", res, err)
		}
		if cfg, _ := h.load(); cfg.Remote.Mode != "sync" {
			t.Errorf("remote.mode after the refused disconnect = %q", cfg.Remote.Mode)
		}
		if got := h.read(t, h.envPath); !strings.Contains(got, "KODE_REMOTE_API_KEY=rk-old") {
			t.Errorf(".env changed: %q", got)
		}
	})

	t.Run("key pick cancelled", func(t *testing.T) {
		t.Parallel()
		h := newRemoteHome(t, remoteSyncYAML, "KODE_REMOTE_API_KEY=rk-old\n")
		dlg := &scriptDialogs{picks: []pickAnswer{{idx: -1}}, confirms: []bool{true}}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory disconnect")
		if err != nil || res.Output != "cancelled" {
			t.Fatalf("cancelled key pick = (%+v, %v)", res, err)
		}
		if cfg, _ := h.load(); cfg.Remote.Mode != "sync" {
			t.Errorf("remote.mode after the cancelled key pick = %q", cfg.Remote.Mode)
		}
		if got := h.read(t, h.envPath); !strings.Contains(got, "KODE_REMOTE_API_KEY=rk-old") {
			t.Errorf(".env changed: %q", got)
		}
	})

	t.Run("shared key kept", func(t *testing.T) {
		t.Parallel()
		sharedYAML := `providers:
  default:
    base_url: http://127.0.0.1:11434/v1
    api_key_env: KODE_REMOTE_API_KEY
models:
  main:
    provider: default
    model: m
remote:
  mode: sync
  url: https://zone.example
  api_key_env: KODE_REMOTE_API_KEY
`
		h := newRemoteHome(t, sharedYAML, "KODE_REMOTE_API_KEY=rk-shared\n")
		dlg := &scriptDialogs{confirms: []bool{true}}
		res, err := h.router(t, dlg, nil).Dispatch(ctx, "/memory disconnect")
		if err != nil || !strings.Contains(res.Output, "disconnected from memory-zone (local only)") ||
			!strings.Contains(res.Output, "kept KODE_REMOTE_API_KEY: provider default reads it too") {
			t.Fatalf("disconnect with a shared key = (%+v, %v)", res, err)
		}
		if got := h.read(t, h.envPath); !strings.Contains(got, "KODE_REMOTE_API_KEY=rk-shared") {
			t.Errorf("shared key was removed from .env: %q", got)
		}
		if cfg, err := h.load(); err != nil || cfg.Remote.Mode != "local" {
			t.Errorf("remote after disconnect = (%+v, %v)", cfg.Remote, err)
		}
	})
}
