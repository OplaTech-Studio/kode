package slash_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const providersConfig = `# mine
providers:
  default:
    base_url: "https://api.openai.com/v1" # main one
  openrouter:
    base_url: "https://openrouter.ai/api/v1"
    api_key_env: "KODE_OPENROUTER_API_KEY"
  ollama:
    base_url: "http://localhost:11434/v1"
  spare:
    base_url: "https://spare.example.com/v1"
    api_key_env: "KODE_SPARE_API_KEY"
models:
  main:
    model: gpt-4.1 # daily
    context_window: 1000000
    pricing: {input_per_1m: 2.0, output_per_1m: 8.0} # so that /model asks no provider
  choices:
    - model: gpt-4.1
      context_window: 1000000
      pricing: {input_per_1m: 2.0, output_per_1m: 8.0}
    - provider: openrouter
      model: kimi-k2
      context_window: 262144
      pricing: {input_per_1m: 0.6, output_per_1m: 2.5}
`

const providersDotEnv = "KODE_OPENROUTER_API_KEY=sk-or-secret\nKODE_SPARE_API_KEY=sk-spare-secret\n"

// shellEnv stands in for the process environment: KODE_API_KEY comes from it.
func shellEnv(k string) (string, bool) {
	if k == "KODE_API_KEY" {
		return "sk-shell-secret", true
	}
	return "", false
}

type providerEnv struct {
	home   string
	models *llm.Router
	router *slash.Router
	dlg    *scriptDialogs
	// checked records the protocols and base URLs the key check was asked about.
	checked []string
}

// newProviderEnv starts a session on providersConfig with dlg answering; a
// key check rejects sk-bad and cannot reach hosts ending in .invalid.
func newProviderEnv(t *testing.T, dlg *scriptDialogs, more ...func(*slash.Options)) *providerEnv {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(providersConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte(providersDotEnv), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &providerEnv{home: home, dlg: dlg}
	cfg, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	if e.models, err = llm.NewRouter(providerClients(cfg), cfg.Models); err != nil {
		t.Fatal(err)
	}
	opts := slash.Options{
		Models:    e.models,
		Config:    cfg,
		Workspace: config.WorkspacePaths{HomeDir: home, UserHomeDir: home},
		CheckKey: func(_ context.Context, p config.ProviderConfig) ui.KeyCheck {
			e.checked = append(e.checked, p.Protocol+" "+p.BaseURL)
			switch {
			case p.APIKey.Value() == "sk-bad":
				return ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}
			case strings.Contains(p.BaseURL, ".invalid"):
				return ui.KeyCheck{Detail: "no such host"}
			}
			return ui.KeyCheck{}
		},
		Reload: e.reload,
	}
	if dlg != nil {
		opts.Picker = dlg
	}
	for _, set := range more {
		set(&opts)
	}
	e.router = slash.NewRouter(opts)
	return e
}

func (e *providerEnv) load() (config.Config, error) {
	return config.Load(
		config.WithGlobalConfigPath(filepath.Join(e.home, "config.yaml")),
		config.WithDotEnvPath(filepath.Join(e.home, ".env")),
		config.WithEnvLookup(shellEnv),
	)
}

// reload does what the app does after /provider saved: the clients come from
// the file again and the session keeps its main model.
func (e *providerEnv) reload() (config.Config, error) {
	cfg, err := e.load()
	if err != nil {
		return config.Config{}, err
	}
	models := cfg.Models
	models.Main = e.models.ModelsSnapshot().Main
	return cfg, e.models.Reconfigure(providerClients(cfg), models)
}

func providerClients(cfg config.Config) map[string]llm.Client {
	clients := map[string]llm.Client{}
	for name, p := range cfg.Providers {
		clients[name] = openai.NewClient(openai.Options{BaseURL: p.BaseURL, APIKey: p.APIKey, APIKeyEnv: p.APIKeyEnv})
	}
	return clients
}

func (e *providerEnv) run(t *testing.T, line string) string {
	t.Helper()
	res, err := e.router.Dispatch(context.Background(), line)
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return res.Output
}

func (e *providerEnv) file(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.home, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (e *providerEnv) saved(t *testing.T) config.Config {
	t.Helper()
	cfg, err := e.load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// noSecrets fails when any text shown to the user holds an API key.
func noSecrets(t *testing.T, texts ...string) {
	t.Helper()
	for _, s := range texts {
		if strings.Contains(s, "secret") || strings.Contains(s, "sk-") {
			t.Errorf("shown text leaks a key: %q", s)
		}
	}
}

// providerAPI is a provider on this machine: GET /v1/models lists
// local-coder, chat completions answer "hi", and every Authorization header
// it sees is recorded.
type providerAPI struct {
	url  string
	mu   sync.Mutex
	auth []string
	// models holds the model of each chat request.
	models []string
}

func newProviderAPI(t *testing.T) *providerAPI {
	t.Helper()
	api := &providerAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		api.auth = append(api.auth, r.URL.Path+" "+r.Header.Get("Authorization"))
		api.mu.Unlock()
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data": [{"id": "local-coder", "context_length": 32768}]}`)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		api.mu.Lock()
		api.models = append(api.models, body.Model)
		api.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	api.url = srv.URL + "/v1"
	return api
}

func (a *providerAPI) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.auth)
}

func TestSlashProviderPickerRowsShowKeyStatusWithoutKeys(t *testing.T) {
	t.Parallel()

	env := newProviderEnv(t, &scriptDialogs{})
	if out := env.run(t, "/provider"); out != "cancelled" {
		t.Fatalf("/provider = %q", out)
	}
	rows := env.dlg.items[0]
	if env.dlg.titles[0] != "Providers" || len(rows) != 5 {
		t.Fatalf("rows = %+v", rows)
	}
	want := []struct {
		label, note string
		current     bool
	}{
		{"default", "api.openai.com · main + 1 choice · key from env KODE_API_KEY", true},
		{"ollama", "localhost:11434 · unused · no key", false},
		{"openrouter", "openrouter.ai · 1 choice · key set", false},
		{"spare", "spare.example.com · unused · key set", false},
		{"+ Add provider…", "", false},
	}
	for i, w := range want {
		r := rows[i]
		if r.Label != w.label || r.Note != w.note || r.Current != w.current {
			t.Errorf("row %d = %+v, want %+v", i, r, w)
		}
		noSecrets(t, r.Label, r.Note)
	}
	if k := rows[0].Keys; len(k) != 3 || k[0] != (ui.PickKey{Key: 'e', Label: "edit URL"}) || k[1] != (ui.PickKey{Key: 'k', Label: "replace key"}) || k[2] != (ui.PickKey{Key: 'd', Label: "delete"}) {
		t.Errorf("row keys = %+v", k)
	}
	if rows[4].Keys != nil {
		t.Error("the add row answers to keys")
	}

	t.Run("a session switch counts both the session and the saved main", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{})
		kimi, _ := env.models.ModelsSnapshot().FindChoice("kimi-k2")
		if err := env.models.SetMain(kimi); err != nil {
			t.Fatal(err)
		}
		env.run(t, "/provider")
		rows := env.dlg.items[0]
		if rows[0].Note != "api.openai.com · main + 1 choice · key from env KODE_API_KEY" || rows[0].Current {
			t.Errorf("default row = %+v", rows[0])
		}
		if rows[2].Note != "openrouter.ai · main + 1 choice · key set" || !rows[2].Current {
			t.Errorf("openrouter row = %+v", rows[2])
		}
	})
}

func TestSlashProviderWithoutATerminalPrintsTheStatus(t *testing.T) {
	t.Parallel()

	env := newProviderEnv(t, nil)
	out := env.run(t, "/provider")
	want := "providers:\n" +
		"  default     api.openai.com · main + 1 choice · key from env KODE_API_KEY (current)\n" +
		"  ollama      localhost:11434 · unused · no key\n" +
		"  openrouter  openrouter.ai · 1 choice · key set\n" +
		"  spare       spare.example.com · unused · key set\n" +
		"/provider in an interactive session adds, edits or removes providers"
	if out != want {
		t.Fatalf("/provider =\n%s\nwant\n%s", out, want)
	}
	noSecrets(t, out)
}

func TestSlashProviderAdd(t *testing.T) {
	t.Parallel()

	presets := len(ui.ProviderPresets())
	t.Run("a typed local URL, then a model from it serves the next request", func(t *testing.T) {
		t.Parallel()
		api := newProviderAPI(t)
		env := newProviderEnv(t, &scriptDialogs{
			picks:    []pickAnswer{{idx: 4}, {idx: presets}},
			models:   []modelAnswer{{row: "local/local-coder"}},
			lines:    []string{"http://example.com/v1", api.url, ""},
			secrets:  []string{"sk-local"},
			confirms: []bool{true},
		})
		out := env.run(t, "/provider")
		if !strings.HasPrefix(out, "added provider local (127.0.0.1:") || !strings.Contains(out, "as KODE_LOCAL_API_KEY)") || !strings.Contains(out, "model set to local-coder of local for") {
			t.Fatalf("/provider add =\n%s", out)
		}
		noSecrets(t, out)
		if l := env.dlg.labels; len(l) != 3 || l[0] != "base URL" || !strings.Contains(l[1], "must use https") || l[2] != "provider name" {
			t.Errorf("labels = %q", l)
		}
		if l := env.dlg.secretLabels; len(l) != 1 || !strings.HasPrefix(l[0], "API key for 127.0.0.1:") || !strings.HasSuffix(l[0], " (enter for none)") {
			t.Errorf("secret labels = %q", l)
		}
		if q := env.dlg.questions; len(q) != 1 || q[0] != "choose a model of local now?" {
			t.Errorf("questions = %q", q)
		}
		if got := env.file(t, ".env"); got != providersDotEnv+"KODE_LOCAL_API_KEY=sk-local\n" {
			t.Errorf(".env = %q", got)
		}
		if cfgText := env.file(t, "config.yaml"); !strings.Contains(cfgText, "# main one") || !strings.Contains(cfgText, "# daily") {
			t.Errorf("config lost its comments:\n%s", cfgText)
		}
		saved := env.saved(t)
		if p := saved.Providers["local"]; p.BaseURL != api.url || p.APIKeyEnv != "KODE_LOCAL_API_KEY" || p.APIKey.Value() != "sk-local" {
			t.Errorf("saved provider = %+v", p)
		}
		if c, ok := saved.Models.FindChoice("local-coder"); !ok || c.Provider != "local" {
			t.Errorf("saved choice = %+v", c)
		}

		// The next request goes to the new provider with its own key.
		client, spec, err := env.models.Main()
		if err != nil || spec.Provider != "local" {
			t.Fatalf("main = %+v, %v", spec, err)
		}
		if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: spec.Model, Messages: []llm.Message{{Role: llm.RoleUser, Content: "hello"}}}, nil); err != nil {
			t.Fatal(err)
		}
		if got := api.seen(); len(got) != 2 || got[0] != "/v1/models Bearer sk-local" || got[1] != "/v1/chat/completions Bearer sk-local" {
			t.Errorf("provider saw %q", got)
		}
		if api.models[0] != "local-coder" {
			t.Errorf("chat model = %q", api.models)
		}
	})
	t.Run("a preset whose name is taken gets the next free one", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{
			picks:   []pickAnswer{{idx: 4}, {idx: 1}},
			lines:   []string{""},
			secrets: []string{"sk-bad", "sk-good"},
		})
		out := env.run(t, "/provider")
		if !strings.HasPrefix(out, "added provider openrouter-2 (openrouter.ai) (saved to ") || !strings.Contains(out, "as KODE_OPENROUTER_2_API_KEY)") {
			t.Fatalf("/provider add =\n%s", out)
		}
		if row := env.dlg.items[1][1]; row.Label != "OpenRouter" || !strings.HasSuffix(row.Note, " · configured as openrouter") {
			t.Errorf("preset row = %+v", row)
		}
		if l := env.dlg.secretLabels; len(l) != 2 || l[1] != "openrouter.ai rejected this key (HTTP 401); type it again, or enter to keep it" {
			t.Errorf("secret labels = %q", l)
		}
		if len(env.checked) != 2 || env.checked[0] != "openai https://openrouter.ai/api/v1" {
			t.Errorf("checked = %q", env.checked)
		}
		saved := env.saved(t)
		if p := saved.Providers["openrouter-2"]; p.APIKey.Value() != "sk-good" || p.CacheMode != "ephemeral_blocks" {
			t.Errorf("saved = %+v", p)
		}
		if saved.Providers["openrouter"].APIKey.Value() != "sk-or-secret" {
			t.Error("the existing provider's key changed")
		}
	})
	t.Run("enter keeps a rejected key", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{
			picks:   []pickAnswer{{idx: 4}, {idx: presets}},
			lines:   []string{"https://api.gate.example/v1", ""},
			secrets: []string{"sk-bad", ""},
		})
		if out := env.run(t, "/provider"); !strings.HasPrefix(out, "added provider gate ") || !strings.Contains(out, "\nkept a key api.gate.example rejected") {
			t.Fatalf("/provider add =\n%s", out)
		}
		if p := env.saved(t).Providers["gate"]; p.APIKey.Value() != "sk-bad" {
			t.Errorf("saved = %+v", p)
		}
	})
	t.Run("an unreachable check saves with a note", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{
			picks:   []pickAnswer{{idx: 4}, {idx: presets}},
			lines:   []string{"https://api.proxy.invalid/v1", ""},
			secrets: []string{"sk-1"},
		})
		out := env.run(t, "/provider")
		if !strings.Contains(out, "added provider proxy ") || !strings.Contains(out, "could not check the key: no such host; saved it anyway") {
			t.Fatalf("/provider add =\n%s", out)
		}
	})
	t.Run("a local provider may go without a key", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{
			picks:   []pickAnswer{{idx: 4}, {idx: presets}},
			lines:   []string{"http://127.0.0.1:9/v1", "lm"},
			secrets: []string{""},
		})
		out := env.run(t, "/provider")
		if !strings.HasPrefix(out, "added provider lm (127.0.0.1:9) (saved to ") || strings.Contains(out, ".env") {
			t.Fatalf("/provider add =\n%s", out)
		}
		if got := env.file(t, ".env"); got != providersDotEnv {
			t.Errorf(".env = %q", got)
		}
		if len(env.checked) != 0 {
			t.Error("checked a key that was not given")
		}
	})
	t.Run("a remote provider needs a key", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{
			picks:   []pickAnswer{{idx: 4}, {idx: 0}},
			lines:   []string{"oa"},
			secrets: []string{""},
		})
		if out := env.run(t, "/provider"); out != "cancelled" {
			t.Fatalf("/provider = %q", out)
		}
		if l := env.dlg.secretLabels; len(l) != 2 || l[1] != "API key for api.openai.com, which is required" {
			t.Errorf("secret labels = %q", l)
		}
		if env.file(t, "config.yaml") != providersConfig {
			t.Error("a cancelled add changed the config")
		}
	})
	t.Run("a bad or taken name is asked again", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{
			picks: []pickAnswer{{idx: 4}, {idx: 4}},
			lines: []string{"Spare", "bad name", "Remote"},
		})
		env.run(t, "/provider")
		want := []string{
			"provider name",
			"provider name (spare already exists)",
			"provider name (provider name may only use a-z, 0-9 and -)",
			"provider name (remote already reads KODE_REMOTE_API_KEY)",
		}
		if l := env.dlg.labels; !slices.Equal(l, want) {
			t.Errorf("labels = %q", l)
		}
	})
	t.Run("without config.yaml nothing is asked", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 4}}})
		if err := os.Remove(filepath.Join(env.home, "config.yaml")); err != nil {
			t.Fatal(err)
		}
		_, err := env.router.Dispatch(context.Background(), "/provider")
		if err == nil || !strings.Contains(err.Error(), "does not exist; /setup creates it") {
			t.Fatalf("err = %v", err)
		}
		if len(env.dlg.titles) != 1 {
			t.Errorf("asked %q", env.dlg.titles)
		}
	})
}

func TestSlashProviderChecksAKeyWithItsProtocol(t *testing.T) {
	t.Parallel()
	env := newProviderEnv(t, &scriptDialogs{
		picks:   []pickAnswer{{idx: 2, key: 'e'}},
		lines:   []string{"https://r.openai.azure.com"},
		secrets: []string{"sk-new"},
	})
	path := filepath.Join(env.home, "config.yaml")
	src := strings.Replace(providersConfig, "  openrouter:\n", "  openrouter:\n    protocol: azure\n", 1)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := env.reload()
	if err != nil {
		t.Fatal(err)
	}
	env.router.SetConfig(cfg)
	env.run(t, "/provider")
	if p := env.saved(t).Providers["openrouter"]; p.APIKey.Value() != "sk-new" || !slices.Equal(env.checked, []string{"azure https://r.openai.azure.com"}) {
		t.Errorf("saved = %+v, checked = %q", p, env.checked)
	}
}

func TestSlashProviderEditURL(t *testing.T) {
	t.Parallel()

	t.Run("the same host keeps the key", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 2, key: 'e'}}, lines: []string{"https://openrouter.ai/api/v2"}})
		out := env.run(t, "/provider")
		if !strings.HasPrefix(out, "base URL of openrouter set to https://openrouter.ai/api/v2 (saved to ") || strings.Contains(out, ".env") {
			t.Fatalf("/provider e = %q", out)
		}
		if len(env.dlg.secretLabels) != 0 {
			t.Error("asked for a key on the same host")
		}
		if p := env.saved(t).Providers["openrouter"]; p.BaseURL != "https://openrouter.ai/api/v2" || p.APIKey.Value() != "sk-or-secret" {
			t.Errorf("saved = %+v", p)
		}
	})
	t.Run("another host needs a new key", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 2, key: 'e'}}, lines: []string{"https://router.example/v1"}, secrets: []string{"sk-new"}})
		out := env.run(t, "/provider")
		if !strings.Contains(out, "as KODE_OPENROUTER_API_KEY)") {
			t.Fatalf("/provider e = %q", out)
		}
		if l := env.dlg.secretLabels; len(l) != 1 || l[0] != "API key for router.example" {
			t.Errorf("secret labels = %q", l)
		}
		if got := env.file(t, ".env"); strings.Contains(got, "sk-or-secret") || !strings.Contains(got, "KODE_OPENROUTER_API_KEY=sk-new") {
			t.Errorf(".env = %q", got)
		}
	})
	t.Run("esc at the key leaves the provider alone", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 2, key: 'e'}}, lines: []string{"https://router.example/v1"}})
		if out := env.run(t, "/provider"); out != "cancelled" {
			t.Fatalf("/provider e = %q", out)
		}
		if env.file(t, "config.yaml") != providersConfig {
			t.Error("config changed")
		}
	})
	t.Run("an edited default provider serves the session's model", func(t *testing.T) {
		t.Parallel()
		api := newProviderAPI(t)
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 0, key: 'e'}}, lines: []string{api.url}, secrets: []string{"sk-edited"}})
		out := env.run(t, "/provider")
		// The process environment sets KODE_API_KEY, which wins over .env.
		if !strings.Contains(out, "as KODE_API_KEY)") || !strings.HasSuffix(out, "KODE_API_KEY is set in the environment and overrides the key saved in ~/.env") {
			t.Fatalf("/provider e = %q", out)
		}
		client, spec, err := env.models.Main()
		if err != nil || spec.Model != "gpt-4.1" {
			t.Fatalf("main = %+v, %v", spec, err)
		}
		if _, err := client.StreamChat(context.Background(), llm.ChatRequest{Model: spec.Model, Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}, nil); err != nil {
			t.Fatal(err)
		}
		if got := api.seen(); len(got) != 1 || got[0] != "/v1/chat/completions Bearer sk-shell-secret" {
			t.Errorf("provider saw %q", got)
		}
	})
}

func TestSlashProviderReplaceKey(t *testing.T) {
	t.Parallel()

	env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 3, key: 'k'}}, secrets: []string{"sk-spare-2"}})
	out := env.run(t, "/provider")
	if !strings.HasPrefix(out, "replaced the key of spare (saved to ") || !strings.Contains(out, "as KODE_SPARE_API_KEY)") {
		t.Fatalf("/provider k = %q", out)
	}
	noSecrets(t, out)
	if got := env.file(t, ".env"); got != "KODE_OPENROUTER_API_KEY=sk-or-secret\nKODE_SPARE_API_KEY=sk-spare-2\n" {
		t.Errorf(".env = %q", got)
	}
	if env.checked[0] != "openai https://spare.example.com/v1" {
		t.Errorf("checked = %q", env.checked)
	}

	t.Run("a key the environment sets is reported as overriding", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 0, key: 'k'}}, secrets: []string{"sk-typed"}})
		out := env.run(t, "/provider")
		if !strings.HasSuffix(out, "\nKODE_API_KEY is set in the environment and overrides the key saved in ~/.env") {
			t.Fatalf("/provider k = %q", out)
		}
	})
}

func TestSlashProviderDelete(t *testing.T) {
	t.Parallel()

	t.Run("refused while a model uses it", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 2, key: 'd'}}})
		out := env.run(t, "/provider")
		if !strings.HasPrefix(out, "provider openrouter is used by models.choices (kimi-k2)") || len(env.dlg.questions) != 0 {
			t.Fatalf("/provider d = %q (asked %q)", out, env.dlg.questions)
		}
		if env.file(t, "config.yaml") != providersConfig {
			t.Error("config changed")
		}
	})
	t.Run("refused for default", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 0, key: 'd'}}})
		if out := env.run(t, "/provider"); !strings.Contains(out, "cannot be removed") {
			t.Fatalf("/provider d = %q", out)
		}
	})
	t.Run("removes an unused one and its key", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 3, key: 'd'}, {idx: 0}}, confirms: []bool{true}})
		out := env.run(t, "/provider")
		if !strings.HasPrefix(out, "deleted provider spare (saved to ") || !strings.HasSuffix(out, "\nremoved KODE_SPARE_API_KEY from ~/.env") {
			t.Fatalf("/provider d = %q", out)
		}
		if q := env.dlg.questions; len(q) != 1 || q[0] != "delete provider spare?" {
			t.Errorf("questions = %q", q)
		}
		if env.dlg.titles[1] != "Its key KODE_SPARE_API_KEY in ~/.env" || env.dlg.items[1][0].Label != "Remove the key too" {
			t.Errorf("key question = %q %+v", env.dlg.titles[1], env.dlg.items[1])
		}
		if got := env.file(t, ".env"); got != "KODE_OPENROUTER_API_KEY=sk-or-secret\n" {
			t.Errorf(".env = %q", got)
		}
		if _, ok := env.saved(t).Providers["spare"]; ok {
			t.Error("spare still saved")
		}
		if _, err := env.models.ListModels(context.Background(), "spare"); err == nil {
			t.Error("the session still has a client for spare")
		}
	})
	t.Run("keeps the key when asked", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 3, key: 'd'}, {idx: 1}}, confirms: []bool{true}})
		if out := env.run(t, "/provider"); strings.Contains(out, "removed") {
			t.Fatalf("/provider d = %q", out)
		}
		if got := env.file(t, ".env"); got != providersDotEnv {
			t.Errorf(".env = %q", got)
		}
	})
	t.Run("a provider without a key line asks only once", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 1, key: 'd'}}, confirms: []bool{true}})
		if out := env.run(t, "/provider"); !strings.HasPrefix(out, "deleted provider ollama") {
			t.Fatalf("/provider d = %q", out)
		}
		if len(env.dlg.titles) != 1 {
			t.Errorf("asked %q", env.dlg.titles)
		}
	})
	t.Run("no keeps it", func(t *testing.T) {
		t.Parallel()
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 3, key: 'd'}}, confirms: []bool{false}})
		if out := env.run(t, "/provider"); out != "cancelled" {
			t.Fatalf("/provider d = %q", out)
		}
		if env.file(t, "config.yaml") != providersConfig {
			t.Error("config changed")
		}
	})
}

func TestSlashProviderEnterOffersTheActions(t *testing.T) {
	t.Parallel()

	env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: 3}, {idx: 2}}, secrets: []string{"sk-spare-3"}})
	if out := env.run(t, "/provider"); !strings.HasPrefix(out, "replaced the key of spare") {
		t.Fatalf("/provider = %q", out)
	}
	if env.dlg.titles[1] != "Provider spare" || env.dlg.items[1][0].Label != "Choose a model of spare" {
		t.Errorf("actions = %q %+v", env.dlg.titles[1], env.dlg.items[1])
	}
}

// Who has several providers sees the models of each in a tab of its own, that of the main model
// first, and one that does not answer holds nothing up.
func TestSlashModelWithSeveralProviders(t *testing.T) {
	t.Parallel()
	api := newProviderAPI(t)
	env := newProviderEnv(t, &scriptDialogs{
		picks:   []pickAnswer{{idx: 4}, {idx: len(ui.ProviderPresets())}},
		lines:   []string{api.url, "lab"},
		secrets: []string{"sk-lab"},
	})
	env.run(t, "/provider")
	env.dlg.models = []modelAnswer{{row: "lab/local-coder"}}
	env.dlg.lines = []string{"32k"}
	if out := env.run(t, "/model"); !strings.HasPrefix(out, "model set to local-coder of lab for this session") {
		t.Fatalf("/model = %q", out)
	}
	var names []string
	for _, tab := range env.dlg.tabs[0] {
		names = append(names, tab.Name)
	}
	if got := strings.Join(names, ","); got != "Recent,default,lab,ollama,openrouter,spare" {
		t.Errorf("tabs = %q", got)
	}
	if row := env.dlg.tabs[0][0].Rows[1]; row.ID != "openrouter/kimi-k2" || row.From != "openrouter" {
		t.Errorf("rows = %+v", env.dlg.tabs[0][0].Rows)
	}
	if c, ok := env.saved(t).Models.FindChoice("local-coder"); !ok || c.Provider != "lab" {
		t.Errorf("saved = %+v", c)
	}
}

// The provider that every config begins with is none of the user's until they set it up or use it.
func TestTheProviderThatNobodySetUpIsNotShown(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ providers, want string }{
		"as it came": {"", "Recent,mine,yours"},
		"set up":     {"  default: {base_url: http://127.0.0.1:1/v1}\n", "Recent,default,mine,yours"},
	} {
		text := "# mine\nproviders:\n  mine: {base_url: http://127.0.0.1:1/v1}\n  yours: {base_url: http://127.0.0.1:1/v1}\n" + tc.providers +
			"models:\n  main: {provider: mine, model: m, context_window: 1000} # daily\n"
		env := openModelEnv(t, text, map[string]llm.Client{"default": &nopClient{}, "mine": &nopClient{}, "yours": &nopClient{}}, &scriptDialogs{})
		env.run(t, "/model")
		var names []string
		for _, tab := range env.dlg.tabs[0] {
			names = append(names, tab.Name)
		}
		if got := strings.Join(names, ","); got != tc.want {
			t.Errorf("%s: the tabs are %s, want %s", name, got, tc.want)
		}
	}
}

// Vertex AI signs in with a file, so there is no key to replace, and a new URL
// would send its tokens somewhere else.
func TestSlashProviderOffersNoKeyForVertex(t *testing.T) {
	t.Parallel()
	const row = 4 // "vertex" sorts last
	for _, status := range []string{"no credentials file", "credentials file"} {
		env := newProviderEnv(t, &scriptDialogs{picks: []pickAnswer{{idx: row}, {idx: 1}}, confirms: []bool{true}})
		vertex := "protocol: vertex, project: p, location: global"
		if status == "credentials file" {
			path := filepath.Join(env.home, "vertex.json")
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			vertex += ", credentials_file: '" + path + "'"
		}
		src := strings.Replace(providersConfig, "  openrouter:\n", "  vertex: {"+vertex+"}\n  openrouter:\n", 1)
		if err := os.WriteFile(filepath.Join(env.home, "config.yaml"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := env.reload()
		if err != nil {
			t.Fatal(err)
		}
		env.router.SetConfig(cfg)
		if out := env.run(t, "/provider"); !strings.HasPrefix(out, "deleted provider vertex") {
			t.Fatalf("/provider = %q", out)
		}
		got := env.dlg.items[0][row]
		if got.Note != "aiplatform.googleapis.com · unused · "+status || len(got.Keys) != 1 || got.Keys[0].Key != 'd' {
			t.Errorf("row = %+v", got)
		}
		if actions := env.dlg.items[1]; len(actions) != 2 || actions[1].Label != "Delete" {
			t.Errorf("actions = %+v", actions)
		}
	}
}

func TestProviderSignedWithAnAWSAccessKeyIsNotMissingAKey(t *testing.T) {
	t.Parallel()
	bedrock := config.ProviderConfig{
		Protocol: config.ProtocolBedrock, BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com", APIKeyEnv: "AWS_BEARER_TOKEN_BEDROCK", CacheMode: "none",
	}
	signed := bedrock
	signed.AWS = config.AWSCredentials{AccessKeyID: config.NewSecret("ASIAX"), SecretAccessKey: config.NewSecret("aws-secret")}
	router := slash.NewRouter(slash.Options{
		Models: newTestLLMRouter(t, true), Session: &fakeSession{},
		Config: config.Config{
			Providers: map[string]config.ProviderConfig{"missing": bedrock, "signed": signed, "spare": bedrock, "here": {BaseURL: "http://localhost:11434/v1"}},
			Models:    config.ModelsConfig{Main: config.ModelSpec{Provider: "missing", Model: "m"}, Fast: config.ModelSpec{Provider: "here", Model: "small"}},
		},
	})
	for command, want := range map[string][]string{
		"/doctor": {
			"[warn] provider missing: https://bedrock-runtime.us-east-1.amazonaws.com, API key AWS_BEARER_TOKEN_BEDROCK is not set · /provider",
			"[info] provider spare: https://bedrock-runtime.us-east-1.amazonaws.com, unused, no key",
			"[ok] provider here: http://localhost:11434/v1, no key, ",
			"[ok] provider signed: https://bedrock-runtime.us-east-1.amazonaws.com, AWS access key, cache none",
		},
		"/provider": {"· no key", "· AWS access key"},
	} {
		res, err := router.Dispatch(context.Background(), command)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range want {
			if !strings.Contains(res.Output, line) {
				t.Errorf("%s is without %q:\n%s", command, line, res.Output)
			}
		}
		if strings.Contains(res.Output, "ASIAX") || strings.Contains(res.Output, "aws-secret") {
			t.Errorf("%s shows a credential:\n%s", command, res.Output)
		}
	}
}
