package slash_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type fakeSession struct {
	cleared int
}

func (f *fakeSession) ClearHistory(context.Context) string { f.cleared++; return "" }

func newTestLLMRouter(t *testing.T, withPricing bool) *llm.Router {
	t.Helper()
	var pricing config.ModelPricing
	if withPricing {
		pricing = config.ModelPricing{
			InputPer1M:  2.0,
			CachedPer1M: 0.5,
			OutputPer1M: 8.0,
		}
	}
	r, err := llm.NewRouter(
		map[string]llm.Client{"default": &nopClient{}},
		config.ModelsConfig{
			Main: config.ModelSpec{
				Provider:      "default",
				Model:         "gpt-4.1",
				ContextWindow: 128000,
				Pricing:       pricing,
			},
			Fast: config.ModelSpec{
				Provider:      "default",
				Model:         "gpt-4.1-mini",
				ContextWindow: 128000,
			},
		},
	)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return r
}

type nopClient struct{}

func (*nopClient) StreamChat(_ context.Context, _ llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, nil
}

func (*nopClient) Embed(_ context.Context, _ string, _ []string) ([][]float32, error) {
	return nil, nil
}

func TestSlashRouterBuiltinCommands(t *testing.T) {
	t.Parallel()

	t.Run("ignores non-slash normal user messages", func(t *testing.T) {
		t.Parallel()
		sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, true), Session: &fakeSession{}})
		res, err := sr.Dispatch(context.Background(), "explain main.go")
		if err != nil || res.Handled {
			t.Fatalf("expected non-slash message not handled, got handled=%v err=%v", res.Handled, err)
		}
	})

	t.Run("a message that starts with a path is chat, not an unknown command", func(t *testing.T) {
		t.Parallel()
		sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, true), Session: &fakeSession{}})
		res, err := sr.Dispatch(context.Background(), "/usr/local/bin/kode crashes on start, why?")
		if err != nil || res.Handled {
			t.Fatalf("expected path-like message to go to the model, got handled=%v output=%q err=%v", res.Handled, res.Output, err)
		}
	})

	t.Run("/help lists all built-in Phase 2 commands in sorted order", func(t *testing.T) {
		t.Parallel()
		sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, true), Session: &fakeSession{}})
		res, err := sr.Dispatch(context.Background(), "/help")
		if err != nil || !res.Handled {
			t.Fatalf("/help failed: handled=%v err=%v", res.Handled, err)
		}
		for _, cmd := range []string{"/clear", "/cost", "/doctor", "/help", "/model", "/quit"} {
			if !strings.Contains(res.Output, cmd) {
				t.Errorf("/help output missing %q:\n%s", cmd, res.Output)
			}
		}
	})

	t.Run("/quit and /exit signal clean session termination", func(t *testing.T) {
		t.Parallel()
		sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, true), Session: &fakeSession{}})
		for _, cmd := range []string{"/quit", "/exit"} {
			res, err := sr.Dispatch(context.Background(), cmd)
			if err != nil || !res.Handled || !res.Quit {
				t.Fatalf("%s: got handled=%v quit=%v err=%v, want handled=true quit=true", cmd, res.Handled, res.Quit, err)
			}
		}
	})

	t.Run("/clear resets conversation history", func(t *testing.T) {
		t.Parallel()
		sess := &fakeSession{}
		sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, true), Session: sess})
		res, err := sr.Dispatch(context.Background(), "/clear")
		if err != nil || !res.Handled {
			t.Fatalf("/clear failed: %v", err)
		}
		if sess.cleared != 1 {
			t.Errorf("cleared = %d, want 1", sess.cleared)
		}
	})

	t.Run("/model shows active bindings and switches main model", func(t *testing.T) {
		t.Parallel()
		mr := newTestLLMRouter(t, true)
		sr := slash.NewRouter(slash.Options{Models: mr, Session: &fakeSession{}})

		showRes, err := sr.Dispatch(context.Background(), "/model")
		if err != nil || !strings.Contains(showRes.Output, "gpt-4.1") || !strings.Contains(showRes.Output, "gpt-4.1-mini") {
			t.Fatalf("/model status output unexpected: %q (err=%v)", showRes.Output, err)
		}

		setRes, err := sr.Dispatch(context.Background(), "/model qwen3-coder-plus")
		if err != nil || !setRes.Handled {
			t.Fatalf("/model switch failed: %v", err)
		}
		_, mainSpec, _ := mr.Main()
		if mainSpec.Model != "qwen3-coder-plus" {
			t.Errorf("Main model = %q, want qwen3-coder-plus", mainSpec.Model)
		}
	})

	t.Run("/cost shows USD when priced and omits USD when pricing is unconfigured", func(t *testing.T) {
		t.Parallel()

		pricedRouter := newTestLLMRouter(t, true)
		_, spec, _ := pricedRouter.Main()
		pricedRouter.RecordUsage(spec, llm.TokenUsage{
			InputTokens:       10_000,
			CachedInputTokens: 8_000,
			OutputTokens:      500,
		})
		srPriced := slash.NewRouter(slash.Options{Models: pricedRouter, Session: &fakeSession{}})
		resPriced, err := srPriced.Dispatch(context.Background(), "/cost")
		if err != nil {
			t.Fatalf("/cost priced: %v", err)
		}
		if !strings.Contains(resPriced.Output, "80%") || !strings.Contains(resPriced.Output, "$") {
			t.Errorf("expected cache %% and $ cost in priced output:\n%s", resPriced.Output)
		}

		unpricedRouter := newTestLLMRouter(t, false)
		_, unpricedSpec, _ := unpricedRouter.Main()
		unpricedRouter.RecordUsage(unpricedSpec, llm.TokenUsage{
			InputTokens:       4_000,
			CachedInputTokens: 1_000,
			OutputTokens:      200,
		})
		srUnpriced := slash.NewRouter(slash.Options{Models: unpricedRouter, Session: &fakeSession{}})
		resUnpriced, err := srUnpriced.Dispatch(context.Background(), "/cost")
		if err != nil {
			t.Fatalf("/cost unpriced: %v", err)
		}
		if strings.Contains(resUnpriced.Output, "$") {
			t.Errorf("expected no $ amount when pricing is unconfigured, got:\n%s", resUnpriced.Output)
		}
		if !strings.Contains(resUnpriced.Output, "4,000") || !strings.Contains(resUnpriced.Output, "25%") {
			t.Errorf("expected token count and 25%% cache hit in:\n%s", resUnpriced.Output)
		}
	})
}

type balanceClient struct {
	nopClient
	left string
	err  error
}

func (c *balanceClient) Balance(context.Context) (string, error) { return c.left, c.err }

func TestCostShowsWhatIsLeftWithTheProvider(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		client llm.Client
		want   string
	}{
		"told":                {&balanceClient{left: "$1.20"}, "balance          $1.20"},
		"refused":             {&balanceClient{err: errors.New("GET /user/balance answered HTTP 401\x1b[2J")}, `balance          not known: GET /user/balance answered HTTP 401\x1b[2J`},
		"not told":            {&balanceClient{}, ""},
		"a client without it": {&nopClient{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			models, err := llm.NewRouter(map[string]llm.Client{"default": tc.client}, config.ModelsConfig{Main: config.ModelSpec{Provider: "default", Model: "m"}})
			if err != nil {
				t.Fatal(err)
			}
			res, err := slash.NewRouter(slash.Options{Models: models, Session: &fakeSession{}}).Dispatch(t.Context(), "/cost")
			if err != nil || !strings.Contains(res.Output, tc.want) || strings.Contains(res.Output, "balance") != (tc.want != "") {
				t.Errorf("%v\n%q", err, res.Output)
			}
		})
	}
}

func TestDoctorDiagnosticsWithoutExternalBinaries(t *testing.T) {
	t.Parallel()

	homeDir := filepath.Join(t.TempDir(), "kode-home")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatalf("mkdir homeDir: %v", err)
	}

	cfg := config.DefaultConfig()
	def := cfg.Providers["default"]
	def.APIKey = config.NewSecret("sk-should-never-appear-in-doctor")
	def.BaseURL = "https://kode:proxy-password@proxy.example/v1"
	def.Timeout = config.Duration(120 * time.Second)
	def.IdleTimeout = config.Duration(300 * time.Second)
	cfg.Providers["default"] = def

	sr := slash.NewRouter(slash.Options{
		Models:  newTestLLMRouter(t, true),
		Session: &fakeSession{},
		Config:  cfg,
		Workspace: config.WorkspacePaths{
			HomeDir:      homeDir,
			ProjectRoot:  "/repo",
			WorktreeRoot: "/repo",
			RepoID:       "-repo",
			StateDBPath:  filepath.Join(homeDir, "state.db"),
		},
		CheckSQLite: func(context.Context) error { return nil },
		LookPath: func(bin string) (string, error) {
			if bin == "zsh" {
				return "/usr/bin/" + bin, nil
			}
			return "", errors.New("not found")
		},
		// Language server lines come from the LSP manager, not a separate binary list.
		LSP: &fakeLSPController{statuses: []lsp.ServerStatus{
			{Language: "go", Binary: "gopls", BinaryPath: "/usr/bin/gopls", Installed: true},
			{Language: "rust", Binary: "rust-analyzer"},
		}},
	})

	res, err := sr.Dispatch(context.Background(), "/doctor")
	if err != nil || !res.Handled {
		t.Fatalf("/doctor failed: %v", err)
	}
	if strings.Contains(res.Output, "sk-should-never-appear-in-doctor") {
		t.Fatalf("/doctor leaked API key secret:\n%s", res.Output)
	}
	if strings.Contains(res.Output, "proxy-password") || !strings.Contains(res.Output, "proxy.example") {
		t.Fatalf("/doctor must show the provider host without the URL password:\n%s", res.Output)
	}
	for _, want := range []string{
		"[warn] home permissions", // 0755 on kode-home should warn to tighten to 0700
		"[ok] provider default",
		"[ok] sqlite",
		"[ok] shell zsh: /usr/bin/zsh",
		"[ok] language server gopls: /usr/bin/gopls",
		"[info] language server rust-analyzer: not installed",
		"rg",
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("/doctor output missing %q:\n%s", want, res.Output)
		}
	}
}

// scriptedClient answers each StreamChat call with the next reply.
type scriptedClient struct {
	replies []string
	finish  string
	reqs    []llm.ChatRequest
}

func (c *scriptedClient) StreamChat(_ context.Context, req llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.reqs = append(c.reqs, req)
	reply := c.replies[0]
	c.replies = c.replies[1:]
	return llm.ChatResponse{
		Message:      llm.Message{Role: llm.RoleAssistant, Content: reply},
		Usage:        llm.TokenUsage{InputTokens: 100, OutputTokens: 40},
		HasUsage:     true,
		FinishReason: c.finish,
	}, nil
}

func (*scriptedClient) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

type fakeMascotStore struct {
	art   string
	saves int
	reset bool
}

func (f *fakeMascotStore) Load() string { return f.art }
func (f *fakeMascotStore) Save(art string) error {
	f.art = art
	f.saves++
	return nil
}
func (f *fakeMascotStore) Reset() error {
	f.art = "default"
	f.reset = true
	return nil
}

func newMascotRouter(t *testing.T, client llm.Client, store slash.MascotStore) (*slash.Router, *llm.Router) {
	t.Helper()
	models, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main: config.ModelSpec{Provider: "default", Model: "big", ContextWindow: 128000},
		Fast: config.ModelSpec{Provider: "default", Model: "small", ContextWindow: 128000},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return slash.NewRouter(slash.Options{Models: models, Session: &fakeSession{}, Mascot: store}), models
}

func TestMascotCommand(t *testing.T) {
	t.Parallel()

	t.Run("draws a mascot from a prompt with the fast model and saves it", func(t *testing.T) {
		t.Parallel()
		cat := " /\\_/\\\n( o.o )\n > ^ <"
		client := &scriptedClient{replies: []string{"```\n" + cat + "\n```"}}
		store := &fakeMascotStore{art: "default"}
		sr, models := newMascotRouter(t, client, store)

		res, err := sr.Dispatch(context.Background(), "/mascot một con mèo")
		if err != nil {
			t.Fatalf("/mascot: %v", err)
		}
		if store.art != cat || store.saves != 1 || !strings.Contains(res.Output, cat) {
			t.Errorf("saved %q (%d saves), output %q; want the cat saved once and shown", store.art, store.saves, res.Output)
		}
		if req := client.reqs[0]; req.Model != "small" || req.MaxTokens <= 0 || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "một con mèo") {
			t.Errorf("request = %+v, want the fast model, a token cap and the prompt", req)
		}
		if models.Summary().OutputTokens != 40 {
			t.Errorf("usage not recorded for /cost: %+v", models.Summary())
		}
	})

	t.Run("asks again once when the art breaks the limits, then gives up without saving", func(t *testing.T) {
		t.Parallel()
		client := &scriptedClient{replies: []string{strings.Repeat("x", 40), "evil\x1b]52;c;ZXZpbA==\x07"}}
		store := &fakeMascotStore{art: "default"}
		sr, _ := newMascotRouter(t, client, store)

		if _, err := sr.Dispatch(context.Background(), "/mascot dragon"); err == nil {
			t.Fatal("/mascot accepted invalid art")
		}
		if store.saves != 0 || len(client.reqs) != 2 {
			t.Errorf("saves = %d, requests = %d; want nothing saved after two attempts", store.saves, len(client.reqs))
		}
	})

	t.Run("reports a reasoning model that ran out of budget instead of retrying", func(t *testing.T) {
		t.Parallel()
		client := &scriptedClient{replies: []string{"", ""}, finish: "length"}
		store := &fakeMascotStore{art: "default"}
		sr, _ := newMascotRouter(t, client, store)

		_, err := sr.Dispatch(context.Background(), "/mascot con mèo")
		if err == nil || !strings.Contains(err.Error(), "budget") {
			t.Fatalf("err = %v, want an out-of-budget error", err)
		}
		if store.saves != 0 || len(client.reqs) != 1 {
			t.Errorf("saves = %d, requests = %d; want one request and nothing saved", store.saves, len(client.reqs))
		}
		if client.reqs[0].MaxTokens < 2048 {
			t.Errorf("MaxTokens = %d, want room for hidden reasoning", client.reqs[0].MaxTokens)
		}
	})

	t.Run("shows the current mascot and resets to the default", func(t *testing.T) {
		t.Parallel()
		store := &fakeMascotStore{art: "(^_^)"}
		sr, _ := newMascotRouter(t, &scriptedClient{}, store)

		res, err := sr.Dispatch(context.Background(), "/mascot")
		if err != nil || !strings.Contains(res.Output, "(^_^)") {
			t.Errorf("/mascot = %q, %v; want the current art", res.Output, err)
		}
		if _, err := sr.Dispatch(context.Background(), "/mascot reset"); err != nil || !store.reset {
			t.Errorf("/mascot reset: err %v, reset %v", err, store.reset)
		}
	})
}

type fakePermController struct {
	modes []string
	idx   int
}

func (f *fakePermController) Mode() string { return f.modes[f.idx] }
func (f *fakePermController) CycleMode() string {
	f.idx = (f.idx + 1) % len(f.modes)
	return f.modes[f.idx]
}
func (f *fakePermController) Modes() []string                   { return f.modes }
func (f *fakePermController) ModeDoes(string) string            { return "" }
func (f *fakePermController) SetMode(string) error              { return errors.New("not supported") }
func (f *fakePermController) Rules() []config.PermissionRule    { return nil }
func (f *fakePermController) RuleFile(config.RuleSource) string { return "" }
func (f *fakePermController) EditRule(config.RuleSource, config.RuleList, config.RuleList, string) error {
	return errors.New("not supported")
}

func TestDoctorSandboxReportAndPermissionsCommand(t *testing.T) {
	t.Parallel()

	perms := &fakePermController{modes: []string{"default", "acceptEdits", "plan"}}
	sbUnavailable := sandbox.Status{Available: false, Backend: "landlock", Detail: "kernel too old"}

	sr := slash.NewRouter(slash.Options{
		Models:        newTestLLMRouter(t, false),
		Session:       &fakeSession{},
		Permissions:   perms,
		SandboxStatus: &sbUnavailable,
		LookPath:      func(string) (string, error) { return "", errors.New("not found") },
	})

	docRes, err := sr.Dispatch(context.Background(), "/doctor")
	if err != nil || !docRes.Handled {
		t.Fatalf("/doctor: %v", err)
	}
	if !strings.Contains(docRes.Output, "[warn] sandbox: unavailable") || !strings.Contains(docRes.Output, "every shell command will ask") {
		t.Errorf("expected /doctor to warn when OS sandbox is unavailable and say commands will ask:\n%s", docRes.Output)
	}

	permRes, err := sr.Dispatch(context.Background(), "/permissions")
	if err != nil || !permRes.Handled {
		t.Fatalf("/permissions: %v", err)
	}
	if !strings.Contains(permRes.Output, "default") {
		t.Errorf("expected current mode in /permissions output:\n%s", permRes.Output)
	}

	cycleRes, err := sr.Dispatch(context.Background(), "/permissions cycle")
	if err != nil || !cycleRes.Handled {
		t.Fatalf("/permissions cycle: %v", err)
	}
	if !strings.Contains(cycleRes.Output, "acceptEdits") || perms.Mode() != "acceptEdits" {
		t.Errorf("expected /permissions cycle to advance to acceptEdits, got:\n%s", cycleRes.Output)
	}
}

func TestDoctorShowsToolPacks(t *testing.T) {
	t.Parallel()

	for packs, want := range map[string]string{
		"core, web; off: browser": "[ok] tool packs: core, web; off: browser",
		"":                        "",
	} {
		sr := slash.NewRouter(slash.Options{
			Models:    newTestLLMRouter(t, false),
			Session:   &fakeSession{},
			ToolPacks: packs,
			LookPath:  func(string) (string, error) { return "", errors.New("not found") },
		})
		res, err := sr.Dispatch(context.Background(), "/doctor")
		if err != nil {
			t.Fatalf("/doctor: %v", err)
		}
		if want == "" && strings.Contains(res.Output, "tool packs") || !strings.Contains(res.Output, want) {
			t.Errorf("packs %q: want %q in:\n%s", packs, want, res.Output)
		}
	}
}

func TestDoctorReportsSecretsInKodesEnvironment(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		status *config.SecretEnvStatus
		want   string
	}{
		{"moved", &config.SecretEnvStatus{Removed: 3}, "[ok] secrets: removed from kode's environment (3 vars)"},
		{"one moved", &config.SecretEnvStatus{Removed: 1}, "[ok] secrets: removed from kode's environment (1 var)"},
		{"none exported", &config.SecretEnvStatus{}, "[ok] secrets: none in kode's environment"},
		{
			"re-exec failed", &config.SecretEnvStatus{Exposed: 2, Err: errors.New("re-exec /x: permission denied")},
			"[warn] secrets: API keys exported in your shell are visible to commands kode runs on this machine; keep them in ~/.kode/.env (2 vars; re-exec /x: permission denied)",
		},
		{"restore failed", &config.SecretEnvStatus{Removed: 1, Err: errors.New("bad entry")}, "[warn] secrets: removed from kode's environment, but restoring them failed after 1 vars: bad entry"},
		{"unsupported platform", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := slash.NewRouter(slash.Options{
				Models:    newTestLLMRouter(t, false),
				Session:   &fakeSession{},
				SecretEnv: tc.status,
				LookPath:  func(string) (string, error) { return "", errors.New("not found") },
			})
			res, err := sr.Dispatch(context.Background(), "/doctor")
			if err != nil {
				t.Fatalf("/doctor: %v", err)
			}
			if tc.want == "" {
				if strings.Contains(res.Output, "secrets:") {
					t.Errorf("/doctor shows a secrets line without a status:\n%s", res.Output)
				}
				return
			}
			if !strings.Contains(res.Output, tc.want) {
				t.Errorf("missing %q in:\n%s", tc.want, res.Output)
			}
		})
	}
}

func TestDoctorShowsSandboxCoverage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		status sandbox.Status
		want   []string
	}{
		{
			name:   "available backend shows what it enforces",
			status: sandbox.Status{Available: true, Backend: "seatbelt", Detail: "/usr/bin/sandbox-exec", Coverage: "seatbelt: deny-default; network off unless a command needs it"},
			want:   []string{"[ok] sandbox: seatbelt: deny-default; network off unless a command needs it"},
		},
		{
			name:   "available with a gap",
			status: sandbox.Status{Available: true, Backend: "landlock", Coverage: "landlock ABI 7", Gap: func(context.Context) string { return "no new files in the root" }},
			want:   []string{"[ok] sandbox: landlock ABI 7", "[warn] sandbox: no new files in the root"},
		},
		{
			name:   "partial kernel support is named and not used",
			status: sandbox.Status{Backend: "landlock", Detail: "Landlock ABI 3 cannot isolate network", Coverage: "landlock ABI 3: filesystem only, network NOT isolated"},
			want:   []string{"[warn] sandbox: unavailable (Landlock ABI 3 cannot isolate network)", "landlock ABI 3: filesystem only, network NOT isolated", "every shell command will ask"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := tc.status
			sr := slash.NewRouter(slash.Options{
				Models:        newTestLLMRouter(t, false),
				Session:       &fakeSession{},
				SandboxStatus: &st,
				LookPath:      func(string) (string, error) { return "", errors.New("not found") },
			})
			res, err := sr.Dispatch(context.Background(), "/doctor")
			if err != nil {
				t.Fatalf("/doctor: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(res.Output, w) {
					t.Errorf("missing %q in:\n%s", w, res.Output)
				}
			}
		})
	}
}

type fakeCompactor struct {
	calls int
	focus string
	out   string
}

func (f *fakeCompactor) Compact(_ context.Context, focus string) (string, error) {
	f.calls++
	f.focus = focus
	return f.out, nil
}

func TestSlashCompactCommand(t *testing.T) {
	t.Parallel()

	fc := &fakeCompactor{out: "conversation compacted:\n## Goal & User Constraints\n- Test"}
	sr := slash.NewRouter(slash.Options{
		Models:    newTestLLMRouter(t, false),
		Session:   &fakeSession{},
		Compactor: fc,
	})

	for i, tc := range []struct{ line, focus string }{{"/compact", ""}, {"/compact  keep the auth work, and why ", "keep the auth work, and why"}} {
		res, err := sr.Dispatch(context.Background(), tc.line)
		if err != nil || !res.Handled {
			t.Fatalf("%s failed: handled=%v err=%v", tc.line, res.Handled, err)
		}
		if fc.calls != i+1 || fc.focus != tc.focus || !strings.Contains(res.Output, "conversation compacted:") {
			t.Errorf("unexpected %s result: calls=%d focus=%q out=%q", tc.line, fc.calls, fc.focus, res.Output)
		}
	}
}

func TestDoctorReportsCodeIndexStatus(t *testing.T) {
	t.Parallel()

	synced := time.Date(2026, 12, 15, 10, 4, 5, 0, time.Local)
	cases := []struct {
		name   string
		status codeindex.IndexStatus
		err    error
		want   []string
	}{
		{
			name:   "embeddings on",
			status: codeindex.IndexStatus{Files: 1600, Chunks: 5400, EmbeddedChunks: 5000, PendingEmbeddings: 400, EmbeddingModel: "text-embed-3", LastSync: synced},
			want:   []string{"[ok] index: 1600 files in 5400 pieces", "embeddings text-embed-3 (5000 embedded, 400 pending)", "last looked at 2026-12-15 10:04:05"},
		},
		{
			name:   "remote upload failing",
			status: codeindex.IndexStatus{Files: 3, Chunks: 9, RemoteUpload: "remote code index upload failed 3 times in a row: kode server error (HTTP 503)"},
			want:   []string{"[ok] index: 3 files", "\n  [warn] remote code index upload failed 3 times in a row: kode server error (HTTP 503)"},
		},
		{
			name: "never built, embeddings off",
			want: []string{"[info] index: not made yet", "embeddings off"},
		},
		{
			name: "error",
			err:  errors.New("state.db is locked"),
			want: []string{"[warn] index: state.db is locked"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := slash.NewRouter(slash.Options{
				Models:   newTestLLMRouter(t, true),
				Session:  &fakeSession{},
				Config:   config.DefaultConfig(),
				LookPath: func(string) (string, error) { return "", errors.New("not found") },
				IndexStatus: func(context.Context) (codeindex.IndexStatus, error) {
					return tc.status, tc.err
				},
			})
			res, err := sr.Dispatch(context.Background(), "/doctor")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.Output, want) {
					t.Errorf("/doctor missing %q:\n%s", want, res.Output)
				}
			}
		})
	}
}

type fakeResumer struct {
	list    []memory.SessionSummary
	found   []memory.SessionMatch
	words   string
	lastID  string
	removed string
}

func (f *fakeResumer) Search(_ context.Context, words string) ([]memory.SessionMatch, error) {
	f.words = words
	return f.found, nil
}

func (f *fakeResumer) Find(_ context.Context, selector string) (memory.SessionSummary, error) {
	for _, s := range f.list {
		if s.ID == selector {
			return s, nil
		}
	}
	return memory.SessionSummary{}, memory.ErrSessionNotFound
}

func (f *fakeResumer) Remove(_ context.Context, id string) error {
	f.removed = id
	return nil
}

func (f *fakeResumer) List(_ context.Context) ([]memory.SessionSummary, error) {
	return f.list, nil
}

func (f *fakeResumer) Resume(_ context.Context, selector string) (string, error) {
	f.lastID = selector
	return "resumed session 01a278d2 (4 messages)", nil
}

func TestSlashMemoryAndResumeCommands(t *testing.T) {
	t.Parallel()

	pinned := memory.NewPinnedStore(t.TempDir())
	resumer := &fakeResumer{
		list: []memory.SessionSummary{
			{
				ID:           "01a278d2-f9ab-7000-8000-112233445566",
				CWD:          "/repo",
				Title:        "refactor retry loop\x1b[31m",
				MessageCount: 4,
				UpdatedAt:    time.Date(2026, 12, 15, 11, 30, 0, 0, time.UTC),
			},
		},
	}

	sr := slash.NewRouter(slash.Options{
		Models:       newTestLLMRouter(t, false),
		Session:      &fakeSession{},
		Workspace:    config.WorkspacePaths{CWD: "/repo"},
		PinnedMemory: pinned,
		Resumer:      resumer,
	})

	ctx := context.Background()

	// 1. /memory add appends and warns about active frozen prefix invariance.
	addRes, err := sr.Dispatch(ctx, "/memory add use PostgreSQL 17 for billing")
	if err != nil || !addRes.Handled || !strings.Contains(addRes.Output, "counts from the next one on, or after /clear") {
		t.Fatalf("/memory add = (%+v, %v)", addRes, err)
	}
	showRes, err := sr.Dispatch(ctx, "/memory")
	if err != nil || !strings.Contains(showRes.Output, "PostgreSQL 17") || !strings.Contains(showRes.Output, "1/150 lines") {
		t.Fatalf("/memory = (%+v, %v)", showRes, err)
	}
	clearRes, err := sr.Dispatch(ctx, "/memory clear")
	if err != nil || !strings.Contains(clearRes.Output, "cleared") {
		t.Fatalf("/memory clear = (%+v, %v)", clearRes, err)
	}

	// 2. /resume lists CWD sessions with TermSafe titles, and /resume 1 restores the selected session.
	listRes, err := sr.Dispatch(ctx, "/resume")
	if err != nil || !strings.Contains(listRes.Output, "01a278d2") || strings.ContainsRune(listRes.Output, 0x1b) {
		t.Fatalf("/resume list = (%+v, %v)", listRes, err)
	}
	pickRes, err := sr.Dispatch(ctx, "/resume 1")
	if err != nil || resumer.lastID != "1" || !strings.Contains(pickRes.Output, "resumed session 01a278d2") {
		t.Fatalf("/resume 1 = (%+v, %v)", pickRes, err)
	}
}

type fakePicker struct {
	canAnswer bool
	idx       int
	ok        bool
	err       error
	title     string
	items     []ui.PickItem
	yes       bool   // the answer to Confirm
	line      string // the answer to AskLine
	question  string
}

func (f *fakePicker) CanAnswer() bool { return f.canAnswer }

func (f *fakePicker) Pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error) {
	idx, _, ok, err := f.PickKey(ctx, title, items)
	return idx, ok, err
}

func (f *fakePicker) PickKey(_ context.Context, title string, items []ui.PickItem) (int, rune, bool, error) {
	f.title, f.items = title, items
	return f.idx, 0, f.ok, f.err
}

func (f *fakePicker) Confirm(_ context.Context, question string) (bool, error) {
	f.question = question
	return f.yes, f.err
}

func (f *fakePicker) AskLine(context.Context, string, string) (string, bool, error) {
	return f.line, f.line != "", f.err
}

func (f *fakePicker) AskSecret(context.Context, string) (config.Secret, bool, error) {
	return config.Secret{}, false, f.err
}

func TestSlashResumeWithoutArgumentOpensThePicker(t *testing.T) {
	t.Parallel()

	now := time.Now()
	list := []memory.SessionSummary{
		{ID: "aaaaaaaa-0001", Title: "newest", MessageCount: 1, UpdatedAt: now.Add(-150 * time.Second)},
		{ID: "bbbbbbbb-0002", Title: "fix the login bug", MessageCount: 14, UpdatedAt: now.Add(-210 * time.Minute)},
		{ID: "cccccccc-0003", Title: "older", MessageCount: 3, UpdatedAt: now.Add(-30 * time.Hour)},
		{ID: "dddddddd-0004", Title: "oldest", MessageCount: 2, UpdatedAt: time.Date(2020, 3, 9, 10, 0, 0, 0, time.Local)},
	}
	cases := []struct {
		name       string
		picker     *fakePicker
		wantResume string
		wantOutput string
	}{
		{"enter restores the chosen session by id", &fakePicker{canAnswer: true, idx: 1, ok: true}, "bbbbbbbb-0002", "resumed session"},
		{"esc changes nothing", &fakePicker{canAnswer: true}, "", "cancelled"},
		{"ctrl+c changes nothing", &fakePicker{canAnswer: true, err: ui.ErrInputInterrupted}, "", "cancelled"},
		{"no terminal keeps the list", &fakePicker{canAnswer: false}, "", "use /resume <id|#|latest>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resumer := &fakeResumer{list: list}
			sr := slash.NewRouter(slash.Options{Resumer: resumer, Picker: tc.picker, Workspace: config.WorkspacePaths{CWD: "/repo"}})
			res, err := sr.Dispatch(context.Background(), "/resume")
			if err != nil || !res.Handled {
				t.Fatalf("/resume = (%+v, %v)", res, err)
			}
			if resumer.lastID != tc.wantResume {
				t.Errorf("resumed %q, want %q", resumer.lastID, tc.wantResume)
			}
			if tc.wantOutput == "" && res.Output != "" || !strings.Contains(res.Output, tc.wantOutput) {
				t.Errorf("output = %q, want %q", res.Output, tc.wantOutput)
			}
			if !tc.picker.canAnswer {
				return
			}
			wantRows := [][2]string{
				{"2m ago", "1 msg"},
				{"3h ago", "14 msgs"},
				{"yesterday", "3 msgs"},
				{"2020-03-09", "2 msgs"},
			}
			if len(tc.picker.items) != len(wantRows) {
				t.Fatalf("picker got %d rows, want %d", len(tc.picker.items), len(wantRows))
			}
			for i, want := range wantRows {
				it := tc.picker.items[i]
				if !strings.HasPrefix(it.Detail, want[0]) || !strings.HasSuffix(it.Detail, want[1]) || it.Label != list[i].Title {
					t.Errorf("row %d = %+v, want %q ... %q, label %q", i, it, want[0], want[1], list[i].Title)
				}
			}
		})
	}

	t.Run("no sessions says so without a picker", func(t *testing.T) {
		t.Parallel()
		picker := &fakePicker{canAnswer: true}
		sr := slash.NewRouter(slash.Options{Resumer: &fakeResumer{}, Picker: picker, Workspace: config.WorkspacePaths{CWD: "/repo"}})
		res, err := sr.Dispatch(context.Background(), "/resume")
		if err != nil || !strings.Contains(res.Output, "no other saved session") || picker.items != nil {
			t.Fatalf("/resume = (%+v, %v), picker rows %v", res, err, picker.items)
		}
	})
}

func TestSlashHelpWrapsDescriptionsToTheTerminal(t *testing.T) {
	t.Parallel()

	sr := slash.NewRouter(slash.Options{TermWidth: func() int { return 60 }})
	res, err := sr.Dispatch(context.Background(), "/help")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(res.Output, "\n")
	descCol := -1
	for _, ln := range lines {
		if strings.HasPrefix(ln, "  /help") {
			descCol = strings.Index(ln, "show commands")
		}
	}
	wrapped := 0
	for _, ln := range lines[1:] {
		// Command rows, the keys heading and key rows start at the left, the rest
		// of long arguments a little in; only continuation lines must sit in the
		// description column.
		if strings.HasPrefix(ln, "  /") || ln == "" || ln == "keys:" || (len(ln) > 2 && ln[2] != ' ') || (strings.HasPrefix(ln, "    ") && ln[4] != ' ') {
			continue
		}
		wrapped++
		if descCol <= 0 || len(ln) <= descCol || strings.TrimSpace(ln[:descCol]) != "" || ln[descCol] == ' ' {
			t.Errorf("wrapped line not indented to column %d: %q", descCol, ln)
		}
	}
	if wrapped == 0 {
		t.Errorf("no description wrapped at 60 columns:\n%s", res.Output)
	}
	// The renderer indents a result 4 columns and keeps the last one free.
	for _, ln := range lines {
		if len([]rune(ln)) > 60-5 {
			t.Errorf("line longer than 55 columns: %q", ln)
		}
	}
	if args := "/mcp [tools|reconnect|enable|disable|trust|untrust|login|logout]"; !strings.Contains(strings.Join(strings.Fields(res.Output), ""), strings.ReplaceAll(args, " ", "")) {
		t.Errorf("/help does not tell all that %q takes:\n%s", args, res.Output)
	}
	if !strings.Contains(res.Output, "\n  /rewind [turn]") {
		t.Errorf("/help rows changed shape:\n%s", res.Output)
	}
}

type fakeLSPController struct {
	statuses  []lsp.ServerStatus
	restarted int
}

func (f *fakeLSPController) Status() []lsp.ServerStatus {
	return f.statuses
}

func (f *fakeLSPController) Restart() error {
	f.restarted++
	return nil
}

func TestSlashLSPCommand(t *testing.T) {
	t.Parallel()

	ctrl := &fakeLSPController{
		statuses: []lsp.ServerStatus{
			{Language: "go", Binary: "gopls", BinaryPath: "/opt/homebrew/bin/gopls", Installed: true, Running: true, OpenDocuments: 3},
			{Language: "typescript", Binary: "vtsls", BinaryPath: "/usr/local/bin/vtsls", Installed: true, Running: false},
			{Language: "python", Binary: "pyright-langserver", Installed: false, Running: false},
		},
	}

	sr := slash.NewRouter(slash.Options{
		Models:  newTestLLMRouter(t, false),
		Session: &fakeSession{},
		LSP:     ctrl,
	})

	ctx := context.Background()

	statusRes, err := sr.Dispatch(ctx, "/lsp")
	if err != nil || !statusRes.Handled {
		t.Fatalf("/lsp = (%+v, %v)", statusRes, err)
	}
	for _, want := range []string{
		"[running]",
		"gopls",
		"3 open files",
		"[installed]",
		"vtsls",
		"[missing]",
		"pyright-langserver",
	} {
		if !strings.Contains(statusRes.Output, want) {
			t.Errorf("/lsp output missing %q:\n%s", want, statusRes.Output)
		}
	}

	restartRes, err := sr.Dispatch(ctx, "/lsp restart")
	if err != nil || !restartRes.Handled || ctrl.restarted != 1 {
		t.Fatalf("/lsp restart = (%+v, %v), restarted=%d", restartRes, err, ctrl.restarted)
	}

	if _, badErr := sr.Dispatch(ctx, "/lsp unknown-arg"); badErr == nil {
		t.Fatalf("expected error for unknown /lsp subcommand")
	}
}

func TestParseSlash(t *testing.T) {
	t.Parallel()
	cases := []struct {
		line, name, args string
		ok               bool
	}{
		{line: "/Review  internal/lsp now ", name: "review", args: "internal/lsp now", ok: true},
		{line: "  /help", name: "help", ok: true},
		{line: "/", name: "", ok: true},
		{line: "/deploy\tprod", name: "deploy", args: "prod", ok: true},
		{line: "/usr/bin/foo fails, why?", ok: false},
		{line: "plain question", ok: false},
	}
	for _, tc := range cases {
		name, args, ok := slash.ParseSlash(tc.line)
		if name != tc.name || args != tc.args || ok != tc.ok {
			t.Errorf("ParseSlash(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.line, name, args, ok, tc.name, tc.args, tc.ok)
		}
	}
}

func TestSlashOutputShortensHomePathsAndKeepsOneStyle(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	pinned := memory.NewPinnedStore(filepath.Join(home, ".kode", "projects", "abc"))
	if _, err := pinned.Append("- first fact"); err != nil {
		t.Fatal(err)
	}
	ctrl := &fakeLSPController{statuses: []lsp.ServerStatus{
		{Language: "go", Binary: "gopls", BinaryPath: filepath.Join(home, "go", "bin", "gopls"), Installed: true, Running: true, OpenDocuments: 1},
		{Language: "rust", Binary: "rust-analyzer", Error: "exited"},
		{Language: "python", Binary: "pyright-langserver", Error: "exited"},
	}}
	models := newTestLLMRouter(t, true)
	_, spec, _ := models.Main()
	models.RecordUsage(spec, llm.TokenUsage{InputTokens: 1200, CachedInputTokens: 600, OutputTokens: 40})
	sr := slash.NewRouter(slash.Options{
		Models:       models,
		Session:      &fakeSession{},
		Workspace:    config.WorkspacePaths{CWD: filepath.Join(home, "repo"), UserHomeDir: home},
		PinnedMemory: pinned,
		Resumer:      &fakeResumer{list: []memory.SessionSummary{{ID: "01a278d2-0000", Title: "t", MessageCount: 1}}},
		LSP:          ctrl,
		LookPath:     func(bin string) (string, error) { return filepath.Join(home, "bin", bin), nil },
	})
	ctx := context.Background()
	out := map[string]string{}
	for _, cmd := range []string{"/memory", "/resume", "/lsp", "/doctor", "/cost"} {
		res, err := sr.Dispatch(ctx, cmd)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		out[cmd] = res.Output
		if strings.Contains(res.Output, home) {
			t.Errorf("%s shows the home directory in full:\n%s", cmd, res.Output)
		}
	}
	for cmd, want := range map[string]string{
		"/memory": "pinned memory: ~/.kode/projects/abc/MEMORY.md (1/150 lines)\n  - first fact\n",
		"/resume": "saved sessions for ~/repo:",
		"/lsp":    "[running]   go          ~/go/bin/gopls · 1 open file",
		"/doctor": "[ok] tool rg: ~/bin/rg",
	} {
		if !strings.Contains(out[cmd], want) {
			t.Errorf("%s missing %q:\n%s", cmd, want, out[cmd])
		}
	}
	if n := strings.Count(out["/lsp"], "/lsp restart"); n != 1 {
		t.Errorf("/lsp should name the restart once, not per server (%d):\n%s", n, out["/lsp"])
	}
	cost := out["/cost"]
	for _, want := range []string{"  requests         1", "1,200 (cached 600 · 50%)", "  cost ", "(estimated)"} {
		if !strings.Contains(cost, want) {
			t.Errorf("/cost missing %q:\n%s", want, cost)
		}
	}
	if strings.Contains(cost, "turns") || strings.Contains(cost, "usd") || strings.Contains(cost, " / ") {
		t.Errorf("/cost keeps an old label:\n%s", cost)
	}
}

func TestSlashDescriptionsFitTheMenuAtEightyColumns(t *testing.T) {
	t.Parallel()

	// The "/" menu at 80 columns: a 2-column marker, an 18-column name
	// column and the spare last column leave 59 for the description.
	for _, c := range slash.NewRouter(slash.Options{}).Commands() {
		d := c.Description
		if len([]rune(d)) > 59 || strings.HasSuffix(d, ".") || d != strings.ToLower(d[:1])+d[1:] {
			t.Errorf("/%s description %q: want a short lowercase phrase without a period", c.Name, d)
		}
	}
}

func TestSlashPermissionsUsesTheModeNameItIsGiven(t *testing.T) {
	t.Parallel()

	perms := &fakePermController{modes: []string{"default", "accept edits"}}
	sr := slash.NewRouter(slash.Options{Permissions: perms})
	res, err := sr.Dispatch(context.Background(), "/permissions")
	if err != nil || !strings.Contains(res.Output, "mode     default (shift+tab or /permissions cycle to switch)") {
		t.Fatalf("/permissions = (%q, %v)", res.Output, err)
	}
	res, err = sr.Dispatch(context.Background(), "/permissions cycle")
	if err != nil || res.Output != "permission mode set to accept edits" {
		t.Fatalf("/permissions cycle = (%q, %v)", res.Output, err)
	}
}

type fakeTUI struct {
	cur string
	set []string
}

func (f *fakeTUI) Renderer() string { return f.cur }

func (f *fakeTUI) SetRenderer(_ context.Context, name string) (string, error) {
	f.set = append(f.set, name)
	f.cur = name
	return "renderer: " + name, nil
}

func TestTUICommandShowsAndSwitchesTheRenderer(t *testing.T) {
	t.Parallel()

	tui := &fakeTUI{cur: config.TUIFullscreen}
	sr := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, true), Session: &fakeSession{}, TUI: tui})
	for _, tc := range []struct{ line, want string }{
		{"/tui", "renderer: fullscreen\n/tui classic switches to classic"},
		{"/tui Classic", "renderer: classic"},
		{"/tui", "renderer: classic\n/tui fullscreen switches to fullscreen"},
	} {
		res, err := sr.Dispatch(context.Background(), tc.line)
		if err != nil || res.Output != tc.want {
			t.Errorf("%s = %q, %v; want %q", tc.line, res.Output, err, tc.want)
		}
	}
	if _, err := sr.Dispatch(context.Background(), "/tui tiles"); err == nil {
		t.Error("/tui tiles accepted")
	}
	if len(tui.set) != 1 || tui.set[0] != config.TUIClassic {
		t.Errorf("switches = %q", tui.set)
	}

	// /help lists the scrolling keys only while fullscreen is on.
	help := func() string {
		res, _ := sr.Dispatch(context.Background(), "/help")
		return res.Output
	}
	if strings.Contains(help(), "ctrl+end") {
		t.Error("classic /help lists fullscreen keys")
	}
	tui.cur = config.TUIFullscreen
	if !strings.Contains(help(), "ctrl+end") || !strings.Contains(help(), "shift+drag") {
		t.Error("fullscreen /help is missing the scrolling keys")
	}

	headless := slash.NewRouter(slash.Options{Models: newTestLLMRouter(t, true), Session: &fakeSession{}})
	if res, _ := headless.Dispatch(context.Background(), "/tui"); !strings.Contains(res.Output, "classic") {
		t.Errorf("/tui without a terminal = %q", res.Output)
	}
}

func TestSlashRouterRewindCommand(t *testing.T) {
	t.Parallel()

	var gotArgs string
	sr := slash.NewRouter(slash.Options{
		Models:  newTestLLMRouter(t, true),
		Session: &fakeSession{},
		Conversation: slash.ConversationCommands{Rewind: func(_ context.Context, args string) (string, error) {
			gotArgs = args
			return "rewound turn " + args, nil
		}},
	})
	help, err := sr.Dispatch(context.Background(), "/help")
	if err != nil || !strings.Contains(help.Output, "/rewind") || !strings.Contains(help.Output, "esc esc") {
		t.Fatalf("/help missing /rewind or esc esc:\n%s", help.Output)
	}
	res, err := sr.Dispatch(context.Background(), "/rewind 2")
	if err != nil || !res.Handled || gotArgs != "2" || res.Output != "rewound turn 2" {
		t.Fatalf("/rewind 2 = (%+v, %v), gotArgs=%q", res, err, gotArgs)
	}
}
