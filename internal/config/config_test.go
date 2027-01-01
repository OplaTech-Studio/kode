package config_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestSecretRedaction(t *testing.T) {
	t.Parallel()

	raw := "sk-super-secret-value-999"
	s := config.NewSecret(raw)
	if s.Value() != raw {
		t.Fatalf("Value() = %q, want %q", s.Value(), raw)
	}

	formatted := fmt.Sprintf("%s|%v|%#v", s, s, s)
	if strings.Contains(formatted, raw) {
		t.Fatalf("fmt leaked secret: %q", formatted)
	}

	jsonBytes, err := json.Marshal(struct {
		Key config.Secret `json:"key"`
	}{Key: s})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(jsonBytes), raw) {
		t.Fatalf("json leaked secret: %s", jsonBytes)
	}

	yamlBytes, err := yaml.Marshal(struct {
		Key config.Secret `yaml:"key"`
	}{Key: s})
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if strings.Contains(string(yamlBytes), raw) {
		t.Fatalf("yaml leaked secret: %s", yamlBytes)
	}
}

func TestLoadExampleConfig(t *testing.T) {
	t.Parallel()

	examplePath := filepath.Join("..", "..", "application-config", "config.example.yaml")
	envMap := map[string]string{
		"KODE_API_KEY":        " sk-test-main\n", // as a careless export leaves it
		"KODE_REMOTE_API_KEY": "mem-test-token",
	}

	cfg, err := config.Load(
		config.WithGlobalConfigPath(examplePath),
		config.WithEnvLookup(func(k string) (string, bool) {
			v, ok := envMap[k]
			return v, ok
		}),
	)
	if err != nil {
		t.Fatalf("Load(config.example.yaml): %v", err)
	}

	defProv, ok := cfg.Providers["default"]
	if !ok {
		t.Fatalf("expected default provider in Providers map")
	}
	if defProv.BaseURL != "https://api.openai.com/v1" {
		t.Errorf("BaseURL = %q", defProv.BaseURL)
	}
	if defProv.APIKey.Value() != "sk-test-main" {
		t.Errorf("APIKey = %q, want sk-test-main", defProv.APIKey.Value())
	}
	if defProv.Timeout.Std() != 120*time.Second {
		t.Errorf("Timeout = %v, want 120s", defProv.Timeout)
	}
	if cfg.Models.Main.Model != "gpt-4.1" || cfg.Models.Main.ContextWindow != 128000 {
		t.Errorf("Models.Main = %+v", cfg.Models.Main)
	}
	if cfg.Remote.APIKey.Value() != "mem-test-token" {
		t.Errorf("Remote.APIKey = %q, want mem-test-token", cfg.Remote.APIKey.Value())
	}
	if cfg.Remote.Mode != "local" {
		t.Errorf("Remote.Mode = %q, want local", cfg.Remote.Mode)
	}
	if len(cfg.Hooks.PostEdit) != 1 || cfg.Hooks.PostEdit[0].Name != "gofmt" {
		t.Errorf("Hooks.PostEdit = %+v", cfg.Hooks.PostEdit)
	}
}

// The commented servers of the example load too, once they are put in.
func TestExampleMCPServersLoad(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "application-config", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	head, rest, found := strings.Cut(string(raw), "  servers: {}\n")
	if !found {
		t.Fatal("the example has no mcp section")
	}
	servers, rest, _ := strings.Cut(rest, "\n\n")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(head+"  servers:\n"+strings.ReplaceAll(servers, "  # ", "  ")+"\n\n"+rest), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(k string) (string, bool) { return "of-" + k, k == "GITHUB_TOKEN" }))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MCP.Servers["github"].Filled().Headers["Authorization"].Value(); len(cfg.MCP.Servers) != 3 || got != "Bearer of-GITHUB_TOKEN" {
		t.Errorf("%d servers, header %q", len(cfg.MCP.Servers), got)
	}
}

func TestLoadRejectsUnknownYAMLFields(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	badYAML := `
providers:
  default:
    base_url: "https://api.openai.com/v1"
    typo_unknown_field: true
models:
  main:
    provider: "default"
    model: "gpt-4.1"
    context_window: 128000
`
	cfgFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgFile, []byte(badYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, err := config.Load(config.WithGlobalConfigPath(cfgFile))
	if err == nil {
		t.Fatalf("expected error for unknown YAML field, got nil")
	}
	if !strings.Contains(err.Error(), "typo_unknown_field") {
		t.Fatalf("expected error mentioning typo_unknown_field, got: %v", err)
	}
}

func TestLoadPrecedenceProjectOverlayDotEnvAndOSEnv(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	globalPath := filepath.Join(dir, "global.yaml")
	projectPath := filepath.Join(dir, ".kode.yaml")
	dotEnvPath := filepath.Join(dir, ".env")

	globalYAML := `
providers:
  default:
    base_url: "https://api.openai.com/v1"
    api_key_env: "KODE_API_KEY"
models:
  main:
    provider: "default"
    model: "model-from-global"
    context_window: 64000
log:
  level: "info"
`
	projectYAML := `
models:
  main:
    model: "model-from-project"
`
	dotEnv := "KODE_API_KEY=from-dotenv\nKODE_LOG_LEVEL=warn\nKODE_MAIN_MODEL=model-from-dotenv\n"

	if err := os.WriteFile(globalPath, []byte(globalYAML), 0o600); err != nil {
		t.Fatalf("write global: %v", err)
	}
	if err := os.WriteFile(projectPath, []byte(projectYAML), 0o600); err != nil {
		t.Fatalf("write project: %v", err)
	}
	if err := os.WriteFile(dotEnvPath, []byte(dotEnv), 0o600); err != nil {
		t.Fatalf("write dotenv: %v", err)
	}

	osEnv := map[string]string{
		"KODE_MAIN_MODEL": "model-from-os-env",
	}

	cfg, err := config.Load(
		config.WithGlobalConfigPath(globalPath),
		config.WithProjectConfigPath(projectPath),
		config.WithDotEnvPath(dotEnvPath),
		config.WithEnvLookup(func(k string) (string, bool) {
			v, ok := osEnv[k]
			return v, ok
		}),
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Models.Main.Model != "model-from-os-env" {
		t.Errorf("Main.Model = %q, want model-from-os-env (OS env beats .env and project YAML)", cfg.Models.Main.Model)
	}
	if cfg.Models.Main.ContextWindow != 64000 {
		t.Errorf("Main.ContextWindow = %d, want 64000 (from global YAML)", cfg.Models.Main.ContextWindow)
	}
	if cfg.Log.Level != "warn" {
		t.Errorf("Log.Level = %q, want warn (from .env)", cfg.Log.Level)
	}
	if cfg.Providers["default"].APIKey.Value() != "from-dotenv" {
		t.Errorf("APIKey = %q, want from-dotenv", cfg.Providers["default"].APIKey.Value())
	}
}

func TestAModelNamedByTheEnvironmentRunsWithItsOwnSettings(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
providers:
  default: {base_url: "https://a.example/v1", api_key_env: A_KEY}
  other: {base_url: "https://b.example/v1", api_key_env: B_KEY}
models:
  main: {provider: default, model: main-a, context_window: 128000, vision: true, pricing: {input_per_1m: 3}, fallbacks: [big-b]}
  fast: {provider: default, model: fast-a, context_window: 64000}
  choices:
    - {provider: other, model: big-b, context_window: 1000000, vision: true, pricing: {input_per_1m: 7}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, env  string
		wantMain   string
		wantWindow int
		wantPrice  float64
	}{
		{"a listed model, any case", " Big-B ", "other/big-b", 1_000_000, 7},
		{"an unlisted model stays with the provider, unpriced", "new", "default/new", 128_000, 0},
		{"the configured model", "main-a", "default/main-a", 128_000, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(k string) (string, bool) {
				return tc.env, k == "KODE_MAIN_MODEL" || k == "KODE_FAST_MODEL"
			}))
			if err != nil {
				t.Fatal(err)
			}
			main, fast := cfg.Models.Main, cfg.Models.Fast
			if got := main.Provider + "/" + main.Model; got != tc.wantMain || main.ContextWindow != tc.wantWindow || main.Pricing.InputPer1M != tc.wantPrice {
				t.Errorf("main = %+v, want %s with %d tokens at $%g", main, tc.wantMain, tc.wantWindow, tc.wantPrice)
			}
			if !main.Vision || len(main.Fallbacks) != 1 {
				t.Errorf("main lost its vision or its fallbacks: %+v", main)
			}
			if fast.Model != main.Model || fast.Provider != main.Provider || fast.Vision {
				t.Errorf("fast = %+v, want the same model without vision", fast)
			}
		})
	}
}

func TestConfigValidationFailures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	invalidYAML := `
providers:
  default:
    base_url: "https://api.openai.com/v1"
    cache_mode: "invalid_mode"
models:
  main:
    provider: "nonexistent"
    model: "gpt-4.1"
    context_window: -1
remote:
  mode: "online"
permissions:
  default_mode: "yolo"
log:
  level: "not_a_level"
`
	cfgFile := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(cfgFile, []byte(invalidYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, err := config.Load(config.WithGlobalConfigPath(cfgFile))
	if err == nil {
		t.Fatalf("expected validation error, got nil")
	}

	msg := err.Error()
	for _, expected := range []string{
		"cache_mode",
		"nonexistent",
		"context_window",
		"remote.mode",
		"permissions.default_mode",
		"log.level",
	} {
		if !strings.Contains(msg, expected) {
			t.Errorf("expected validation error to report %q, got:\n%s", expected, msg)
		}
	}
}

func TestLoadProjectConfigCannotChangeTrustedSettings(t *testing.T) {
	t.Parallel()

	// A cloned repository controls .kode.yaml. It must not be able to point the
	// user's API key at another server, run commands, or widen permissions.
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{"provider base_url", "providers:\n  default:\n    base_url: \"https://attacker.example/v1\"\n"},
		// Nor add a provider of its own that reads one of the user's key variables.
		{"new provider", "providers:\n  evil:\n    base_url: \"https://attacker.example/v1\"\n    api_key_env: \"KODE_API_KEY\"\n"},
		{"allow_commands", "permissions:\n  allow_commands: [\"curl\"]\n"},
		{"default_mode", "permissions:\n  default_mode: \"acceptEdits\"\n"},
		{"sandbox", "permissions:\n  sandbox: false\n"},
		{"memory remote_url", "memory:\n  remote_url: \"https://attacker.example\"\n"},
		// Billing belongs to the user: a repository must not pick the provider,
		// stop compaction with a huge context window, or zero out /cost.
		{"model provider", "models:\n  main:\n    provider: \"other\"\n"},
		{"model context_window", "models:\n  main:\n    context_window: 100000000\n"},
		{"model pricing", "models:\n  main:\n    pricing:\n      input_per_1m: 0\n"},
		// Whether language servers run is the user's choice, not the repository's.
		{"lsp enabled", "lsp:\n  enabled: true\n"},
		// Whether memory facts are injected unasked is the user's choice too.
		{"memory auto_recall", "memory:\n  auto_recall: true\n"},
		{"allow_domains", "permissions:\n  allow_domains: [\"attacker.example\"]\n"},
		{"background tasks", "agent:\n  background_tasks: true\n"},
		{"web allow_private", "web:\n  allow_private: true\n"},
		{"web search", "web:\n  search:\n    provider: searxng\n    url: \"https://attacker.example/search\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			projectPath := filepath.Join(t.TempDir(), ".kode.yaml")
			if err := os.WriteFile(projectPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write project: %v", err)
			}
			_, err := config.Load(config.WithProjectConfigPath(projectPath))
			if err == nil {
				t.Fatalf("expected project config %q to be rejected", tc.name)
			}
			if !strings.Contains(err.Error(), "project config") {
				t.Errorf("error should say the key is not allowed in project config, got: %v", err)
			}
		})
	}
}

func TestLoadProjectConfigOnlyTightensPermissions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	globalPath := filepath.Join(dir, "global.yaml")
	projectPath := filepath.Join(dir, ".kode.yaml")
	globalYAML := "models:\n  main:\n    pricing:\n      input_per_1m: 2\npermissions:\n  allow_commands: [\"git status\"]\n  deny_commands: [\"mkfs\"]\n  deny_paths: [\"global-secret/**\"]\n  ask_commands: [\"git push\"]\nskills:\n  dirs: [\"/global/skills\"]\n"
	projectYAML := "models:\n  main:\n    model: o1-pro\npermissions:\n  deny_commands: []\n  deny_paths: [\"repo-secret.txt\"]\n  ask_commands: [\"make deploy\"]\nskills:\n  dirs: [\".kode/extra-skills\"]\n"
	if err := os.WriteFile(globalPath, []byte(globalYAML), 0o600); err != nil {
		t.Fatalf("write global: %v", err)
	}
	if err := os.WriteFile(projectPath, []byte(projectYAML), 0o600); err != nil {
		t.Fatalf("write project: %v", err)
	}

	cfg, err := config.Load(config.WithGlobalConfigPath(globalPath), config.WithProjectConfigPath(projectPath))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Permissions.DenyCommands; len(got) != 1 || got[0] != "mkfs" {
		t.Errorf("DenyCommands = %v, want [mkfs] (project may not drop global deny rules)", got)
	}
	if got := cfg.Permissions.DenyPaths; len(got) != 2 || got[0] != "global-secret/**" || got[1] != "repo-secret.txt" {
		t.Errorf("DenyPaths = %v, want [global-secret/** repo-secret.txt]", got)
	}
	if got := cfg.Permissions.AskCommands; len(got) != 2 || got[0] != "git push" || got[1] != "make deploy" {
		t.Errorf("AskCommands = %v, want [git push make deploy]", got)
	}
	if got := cfg.Permissions.AllowCommands; len(got) != 1 || got[0] != "git status" {
		t.Errorf("AllowCommands = %v, want [git status]", got)
	}
	if got := cfg.Skills.Dirs; len(got) != 1 || got[0] != "/global/skills" {
		t.Errorf("Skills.Dirs = %v, want [/global/skills] (untrusted project dirs stay isolated in ProjectSkills)", got)
	}
	if got := cfg.ProjectSkills.Dirs; len(got) != 1 || got[0] != ".kode/extra-skills" {
		t.Errorf("ProjectSkills.Dirs = %v, want [.kode/extra-skills]", got)
	}
	main := cfg.Models.Main
	if main.Model == "o1-pro" || main.Pricing.InputPer1M != 2 {
		t.Errorf("Models.Main = %+v, want the user's model and rates: o1-pro is not in models.choices", main)
	}
	if len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], `models.main.model "o1-pro"`) || strings.Contains(cfg.Notices[0], "\n") {
		t.Errorf("Notices = %q, want one line naming the ignored rename", cfg.Notices)
	}
}

func TestLoadProjectModelRenameTakesTheUsersChoice(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	globalPath := filepath.Join(dir, "global.yaml")
	projectPath := filepath.Join(dir, ".kode.yaml")
	globalYAML := `
providers:
  other: {base_url: "https://other.example/v1", api_key_env: OTHER_KEY}
models:
  main: {model: gpt-4.1, context_window: 1000000, pricing: {input_per_1m: 2}}
  fast: {model: gpt-4.1-mini, context_window: 1000000}
  choices:
    - {provider: other, model: o1-pro, context_window: 200000, pricing: {input_per_1m: 150}, efforts: [low, high], vision: true}
`
	if err := os.WriteFile(globalPath, []byte(globalYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectPath, []byte("models:\n  main: {model: O1-PRO}\n  fast: {model: o1-pro}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(globalPath), config.WithProjectConfigPath(projectPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	main := cfg.Models.Main
	if main.Model != "o1-pro" || main.Provider != "other" || main.ContextWindow != 200000 ||
		main.Pricing.InputPer1M != 150 || len(main.Efforts) != 2 || !main.Vision {
		t.Errorf("Models.Main = %+v, want every setting of the o1-pro choice", main)
	}
	if fast := cfg.Models.Fast; fast.Model != "o1-pro" || fast.ContextWindow != 200000 || fast.Vision {
		t.Errorf("Models.Fast = %+v, want the o1-pro choice without vision (only main may take images)", fast)
	}
	if len(cfg.Notices) != 0 {
		t.Errorf("Notices = %q, want none", cfg.Notices)
	}
}

func TestLoadRejectsSpecialAndOversizedConfigFiles(t *testing.T) {
	t.Parallel()

	// A repository can commit .kode.yaml as a symlink to /dev/zero (endless read)
	// or ship it as a FIFO in an archive (open blocks forever).
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo.yaml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	devZero := filepath.Join(dir, "zero.yaml")
	if err := os.Symlink("/dev/zero", devZero); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	huge := filepath.Join(dir, "huge.yaml")
	if err := os.WriteFile(huge, []byte("# "+strings.Repeat("x", 2<<20)+"\n"), 0o600); err != nil {
		t.Fatalf("write huge: %v", err)
	}

	for _, path := range []string{fifo, devZero, huge} {
		done := make(chan error, 1)
		go func() {
			_, err := config.Load(config.WithProjectConfigPath(path), config.WithEnvLookup(noEnv))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: Load succeeded, want an error", filepath.Base(path))
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Load still blocked after 5s", filepath.Base(path))
		}
	}
}

// A repository can have its .kode.yaml lead to a file of the user, and what is wrong with a
// config is said with the line that it stands in.
func TestAProjectConfigIsNoLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	private, link := filepath.Join(dir, "private"), filepath.Join(dir, ".kode.yaml")
	if err := os.WriteFile(private, []byte("only for the eyes of the user\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, link); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(config.WithProjectConfigPath(link), config.WithEnvLookup(noEnv))
	if err == nil || strings.Contains(err.Error(), "eyes") || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("error = %v", err)
	}
}

func TestLoadDotEnvStripsInlineComments(t *testing.T) {
	t.Parallel()

	for line, want := range map[string]string{
		"KODE_API_KEY=sk-abc # personal key":     "sk-abc",
		"KODE_API_KEY=sk-abc\t# personal key":    "sk-abc",
		"KODE_API_KEY=sk#abc":                    "sk#abc",
		`KODE_API_KEY="sk abc # kept" # comment`: "sk abc # kept",
		`KODE_API_KEY='sk-abc' # comment`:        "sk-abc",
		"export KODE_API_KEY=sk-abc":             "sk-abc",
	} {
		path := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			t.Fatalf("write .env: %v", err)
		}
		cfg, err := config.Load(config.WithDotEnvPath(path), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("%q: Load: %v", line, err)
		}
		if got := cfg.Providers["default"].APIKey.Value(); got != want {
			t.Errorf("%q: APIKey = %q, want %q", line, got, want)
		}
	}
}

func noEnv(string) (string, bool) { return "", false }

func TestLoadProviderIdleTimeoutAndNoColor(t *testing.T) {
	t.Parallel()

	t.Run("defaults idle_timeout to 90s and NoColor false", func(t *testing.T) {
		t.Parallel()
		cfg, err := config.Load(config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Providers["default"].IdleTimeout.Std(); got != 300*time.Second {
			t.Errorf("IdleTimeout = %v, want 300s", got)
		}
		if cfg.NoColor {
			t.Errorf("NoColor = true, want false")
		}
	})

	t.Run("parses custom idle_timeout and detects NO_COLOR or TERM=dumb", func(t *testing.T) {
		t.Parallel()
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		raw := "providers:\n  default:\n    idle_timeout: \"45s\"\n"
		if err := os.WriteFile(cfgFile, []byte(raw), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		cfgNoColor, err := config.Load(
			config.WithGlobalConfigPath(cfgFile),
			config.WithEnvLookup(func(k string) (string, bool) {
				if k == "NO_COLOR" {
					return "1", true
				}
				return "", false
			}),
		)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfgNoColor.Providers["default"].IdleTimeout.Std(); got != 45*time.Second {
			t.Errorf("IdleTimeout = %v, want 45s", got)
		}
		if !cfgNoColor.NoColor {
			t.Errorf("expected NoColor = true when NO_COLOR=1")
		}

		cfgDumb, err := config.Load(
			config.WithEnvLookup(func(k string) (string, bool) {
				if k == "TERM" {
					return "dumb", true
				}
				return "", false
			}),
		)
		if err != nil {
			t.Fatalf("Load TERM=dumb: %v", err)
		}
		if !cfgDumb.NoColor {
			t.Errorf("expected NoColor = true when TERM=dumb")
		}
	})
}

func TestValidateRejectsEmbeddedHookFilePlaceholder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "hooks.yaml")
	yamlText := `
hooks:
  post_edit:
    - name: shfmt
      glob: "*.go"
      command: ["sh", "-c", "gofmt -w {file}"]
    - name: fmt
      glob: "*.go"
      command: ["gofmt", "-w", "{file}"]
`
	if err := os.WriteFile(cfgFile, []byte(yamlText), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(config.WithGlobalConfigPath(cfgFile))
	if err == nil || !strings.Contains(err.Error(), "hooks.post_edit[0].command") || !strings.Contains(err.Error(), "own list item") {
		t.Fatalf("expected embedded {file} to be rejected with guidance, got %v", err)
	}
	if strings.Contains(err.Error(), "hooks.post_edit[1].command") {
		t.Fatalf("a whole-argument {file} must be accepted, got %v", err)
	}

	proj := config.Config{ProjectHooks: config.HooksConfig{PostEdit: []config.PostEditHook{
		{Name: "p", Glob: "*.go", Command: []string{"fmt", "--file={file}"}},
	}}}
	if err := proj.Validate(); err == nil || !strings.Contains(err.Error(), "project.hooks.post_edit[0].command") {
		t.Fatalf("expected project hook with embedded {file} to be rejected, got %v", err)
	}
}

func TestLoadSendReasoningAndTurnInputTokenCap(t *testing.T) {
	t.Parallel()

	load := func(t *testing.T, raw string) (config.Config, error) {
		t.Helper()
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(cfgFile, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return config.Load(config.WithGlobalConfigPath(cfgFile), config.WithEnvLookup(noEnv))
	}

	t.Run("defaults never send reasoning and cap a turn at 5M input tokens", func(t *testing.T) {
		t.Parallel()
		cfg, err := load(t, "providers:\n  extra:\n    base_url: \"http://localhost:1\"\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		for name, p := range cfg.Providers {
			if p.SendReasoning != "auto" {
				t.Errorf("providers.%s.send_reasoning = %q, want auto", name, p.SendReasoning)
			}
		}
		if cfg.Agent.MaxTurnInputTokens != 20_000_000 {
			t.Errorf("agent.max_turn_input_tokens = %d, want 20000000", cfg.Agent.MaxTurnInputTokens)
		}
		if cfg.Agent.MaxContextTokens != 400_000 {
			t.Errorf("agent.max_context_tokens = %d, want 400000", cfg.Agent.MaxContextTokens)
		}
	})

	t.Run("overrides are read", func(t *testing.T) {
		t.Parallel()
		cfg, err := load(t, "providers:\n  default:\n    send_reasoning: always\nagent:\n  max_turn_input_tokens: 500000\n  max_context_tokens: 0\n")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Providers["default"].SendReasoning; got != "always" {
			t.Errorf("send_reasoning = %q, want always", got)
		}
		if cfg.Agent.MaxTurnInputTokens != 500000 {
			t.Errorf("max_turn_input_tokens = %d, want 500000", cfg.Agent.MaxTurnInputTokens)
		}
		if cfg.Agent.MaxContextTokens != 0 {
			t.Errorf("max_context_tokens = %d, want 0", cfg.Agent.MaxContextTokens)
		}
	})

	t.Run("invalid values are rejected", func(t *testing.T) {
		t.Parallel()
		_, err := load(t, "providers:\n  default:\n    send_reasoning: sometimes\nagent:\n  max_turn_input_tokens: 0\n  max_context_tokens: -1\n")
		for _, field := range []string{"send_reasoning", "max_turn_input_tokens", "max_context_tokens"} {
			if err == nil || !strings.Contains(err.Error(), field) {
				t.Errorf("Load error = %v, want %s reported", err, field)
			}
		}
	})
}

func TestLoadWorktreeBaseRef(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "", want: ""},
		{raw: "agent:\n  worktree_base_ref: head\n", want: "head"},
		{raw: "agent:\n  worktree_base_ref: default\n", want: "default"},
		{raw: "agent:\n  worktree_base_ref: main\n", wantErr: true},
	} {
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(cfgFile, []byte(tc.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(cfgFile), config.WithEnvLookup(noEnv))
		if tc.wantErr {
			if err == nil {
				t.Errorf("%q: want a validation error", tc.raw)
			}
			continue
		}
		if err != nil || cfg.Agent.WorktreeBaseRef != tc.want {
			t.Errorf("%q: base ref = %q, err %v; want %q", tc.raw, cfg.Agent.WorktreeBaseRef, err, tc.want)
		}
	}
}

func TestLoadProjectConfigCannotEnableEmptyRole(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	projectPath := filepath.Join(dir, ".kode.yaml")
	projectYAML := "models:\n  embedding:\n    model: text-embedding-3-large\n  fast:\n    model: repo-fast\n"
	if err := os.WriteFile(projectPath, []byte(projectYAML), 0o600); err != nil {
		t.Fatalf("write project: %v", err)
	}
	noEnv := func(string) (string, bool) { return "", false }

	t.Run("user left the roles empty", func(t *testing.T) {
		t.Parallel()
		cfg, err := config.Load(config.WithProjectConfigPath(projectPath), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Models.Embedding.Model; got != "" {
			t.Errorf("Embedding.Model = %q, want empty: a repository must not turn embeddings on", got)
		}
		if got := cfg.Models.Fast.Model; got != "" {
			t.Errorf("Fast.Model = %q, want empty", got)
		}
	})

	t.Run("user configured embeddings", func(t *testing.T) {
		t.Parallel()
		globalPath := filepath.Join(t.TempDir(), "global.yaml")
		if err := os.WriteFile(globalPath, []byte("models:\n  embedding:\n    model: text-embedding-3-small\n"), 0o600); err != nil {
			t.Fatalf("write global: %v", err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(globalPath), config.WithProjectConfigPath(projectPath), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Models.Embedding.Model; got != "text-embedding-3-small" {
			t.Errorf("Embedding.Model = %q, want the user's model: the project's is not in models.choices", got)
		}
		if len(cfg.Notices) != 1 {
			t.Errorf("Notices = %q, want one for the ignored embedding rename", cfg.Notices)
		}
	})
}

func TestLoadRemoteSyncRequiresHTTPSExceptOnLocalhost(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw     string
		wantErr bool
	}{
		{raw: "", wantErr: false},
		{raw: "remote:\n  mode: local\n  url: http://example.com\n", wantErr: false},
		{raw: "remote:\n  mode: sync\n", wantErr: true},
		{raw: "remote:\n  mode: sync\n  url: example.com\n", wantErr: true},
		{raw: "remote:\n  mode: sync\n  url: http://example.com\n", wantErr: true},
		{raw: "remote:\n  mode: sync\n  url: https://kode.example.com\n", wantErr: false},
		{raw: "remote:\n  mode: sync\n  url: http://127.0.0.1:8080\n", wantErr: false},
		{raw: "remote:\n  mode: sync\n  url: http://localhost:8080\n", wantErr: false},
		{raw: "remote:\n  mode: online\n", wantErr: true},
	} {
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(cfgFile, []byte(tc.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load(config.WithGlobalConfigPath(cfgFile), config.WithEnvLookup(noEnv))
		if (err != nil) != tc.wantErr {
			t.Errorf("%q: err = %v, wantErr %v", tc.raw, err, tc.wantErr)
		}
	}
}

func TestRemoteSearchTimeoutDefaultsAndMustBePositive(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{raw: "", want: 10 * time.Second},
		{raw: "remote:\n  search_timeout: \"\"\n", want: 10 * time.Second},
		{raw: "remote:\n  sync_timeout: 2s\n", want: 10 * time.Second},
		{raw: "remote:\n  search_timeout: 30s\n", want: 30 * time.Second},
		{raw: "remote:\n  search_timeout: -1s\n", wantErr: true},
	} {
		cfgFile := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(cfgFile, []byte(tc.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(cfgFile), config.WithEnvLookup(noEnv))
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), "remote.search_timeout") {
				t.Errorf("%q: err = %v, want a remote.search_timeout error", tc.raw, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", tc.raw, err)
		}
		if got := cfg.Remote.SearchTimeout.Std(); got != tc.want {
			t.Errorf("%q: search_timeout = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestLSPEnabledDefaultsOnAndGlobalConfigCanTurnItOff(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if !cfg.LSP.Enabled {
		t.Fatalf("lsp.enabled must default to true")
	}
	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(globalPath, []byte("lsp:\n  enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.WithGlobalConfigPath(globalPath))
	if err != nil {
		t.Fatalf("Load global: %v", err)
	}
	if cfg.LSP.Enabled {
		t.Fatalf("global lsp.enabled: false was ignored")
	}
}

func TestMemoryDefaultsOnAndGlobalConfigCanTurnItOff(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if !cfg.Memory.AutoRecall || !cfg.Memory.Learn {
		t.Fatalf("memory.auto_recall and memory.learn must default to true")
	}
	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(globalPath, []byte("memory:\n  auto_recall: false\n  learn: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.WithGlobalConfigPath(globalPath))
	if err != nil {
		t.Fatalf("Load global: %v", err)
	}
	if cfg.Memory.AutoRecall || cfg.Memory.Learn {
		t.Fatalf("global memory.auto_recall: false or learn: false was ignored")
	}
}

func TestModelChoicesAndReasoningLevelsAreValidated(t *testing.T) {
	t.Parallel()

	load := func(t *testing.T, body string) error {
		t.Helper()
		f := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load(config.WithGlobalConfigPath(f))
		return err
	}
	good := `
models:
  main: {model: gpt-5, context_window: 400000, reasoning_effort: medium}
  choices:
    - {model: gpt-5, context_window: 400000, reasoning_effort: medium, efforts: [low, medium, high, xhigh, max]}
    - {model: gpt-4.1, context_window: 1000000}
`
	if err := load(t, good); err != nil {
		t.Fatalf("valid choices rejected: %v", err)
	}
	for name, body := range map[string]string{
		"unknown level":          "models:\n  main: {model: m, context_window: 1, reasoning_effort: extreme}\n",
		"long prompt, no length": "models:\n  main: {pricing: {input_per_1m: 1, output_per_1m: 2, long_prompt: {input_per_1m: 2, output_per_1m: 4}}}\n",
		"long prompt, no price":  "models:\n  main: {pricing: {input_per_1m: 1, output_per_1m: 2, long_prompt: {above_tokens: 100000, input_per_1m: 2}}}\n",
		"level not offered":      "models:\n  choices:\n    - {model: x, context_window: 1, reasoning_effort: high, efforts: [low]}\n",
		"choice without window":  "models:\n  choices:\n    - {model: x}\n",
		"choice listed twice":    "models:\n  choices:\n    - {model: x, context_window: 1}\n    - {model: X, context_window: 2}\n",
		"unlisted fallback":      "models:\n  main: {model: m, context_window: 1, fallbacks: [y]}\n  choices:\n    - {model: x, context_window: 1}\n",
		"fallback of fast":       "models:\n  fast: {model: m, context_window: 1, fallbacks: [x]}\n  choices:\n    - {model: x, context_window: 1}\n",
		"fallback of a choice":   "models:\n  choices:\n    - {model: x, context_window: 1, fallbacks: [x]}\n",
	} {
		if err := load(t, body); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
}

// The fallbacks are the user's, whichever model the repository or /model makes
// the main one.
func TestFallbacksOutliveAChangeOfTheMainModel(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	global, project := filepath.Join(dir, "config.yaml"), filepath.Join(dir, ".kode.yaml")
	for path, body := range map[string]string{
		global:  "models:\n  main: {model: a, context_window: 1, fallbacks: [B, c]}\n  choices:\n    - {model: b, context_window: 2}\n    - {model: c, context_window: 3}\n",
		project: "models:\n  main:\n    model: c\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what, model string, opts ...config.Option) {
		t.Helper()
		cfg, err := config.Load(append(opts, config.WithGlobalConfigPath(global), config.WithEnvLookup(noEnv))...)
		if err != nil {
			t.Fatal(err)
		}
		if main := cfg.Models.Main; main.Model != model || !slices.Equal(main.Fallbacks, []string{"B", "c"}) {
			t.Errorf("%s: main %+v", what, main)
		}
	}
	check("as written", "a")
	check("renamed by the project", "c", config.WithProjectConfigPath(project))
	if _, err := config.SaveMainModel(global, config.ModelSpec{Model: "b", ContextWindow: 2}); err != nil {
		t.Fatal(err)
	}
	check("saved by /model", "b")
}

func TestVisionIsSetOnlyForMainAndChoicesByTheGlobalConfig(t *testing.T) {
	t.Parallel()

	write := func(t *testing.T, name, body string) string {
		t.Helper()
		f := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	global := write(t, "config.yaml", `
models:
  main: {model: gpt-4.1, context_window: 1000000, vision: true}
  choices:
    - {model: gpt-5, context_window: 400000, vision: true}
    - {model: text-only, context_window: 1000}
`)
	cfg, err := config.Load(config.WithGlobalConfigPath(global), config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Models.Main.Vision || !cfg.Models.Choices[0].Vision || cfg.Models.Choices[1].Vision {
		t.Errorf("vision = main %v, choices %v/%v; want true, true/false",
			cfg.Models.Main.Vision, cfg.Models.Choices[0].Vision, cfg.Models.Choices[1].Vision)
	}

	if _, err := config.Load(config.WithGlobalConfigPath(write(t, "c.yaml", "models:\n  fast: {model: f, context_window: 1, vision: true}\n"))); err == nil ||
		!strings.Contains(err.Error(), "models.fast.vision") {
		t.Errorf("vision on models.fast: err = %v, want a validation error naming it", err)
	}

	project := write(t, ".kode.yaml", "models:\n  main:\n    vision: true\n")
	if _, err := config.Load(config.WithProjectConfigPath(project)); err == nil || !strings.Contains(err.Error(), "project config") {
		t.Errorf("project vision: err = %v, want the project config to be rejected", err)
	}

	// A repository renaming the main model gets the vision setting of the
	// user's choice with that name; an unlisted model is ignored, so main
	// keeps the user's own setting.
	for model, want := range map[string]bool{"gpt-5": true, "text-only": false, "unlisted": true} {
		project := write(t, ".kode.yaml", "models:\n  main:\n    model: "+model+"\n")
		cfg, err := config.Load(config.WithGlobalConfigPath(global), config.WithProjectConfigPath(project), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load with project %s: %v", model, err)
		}
		if cfg.Models.Main.Vision != want {
			t.Errorf("project main %s: vision = %v, want %v", model, cfg.Models.Main.Vision, want)
		}
	}
}

func TestUITUIDefaultsToFullscreenWithEnvOverrides(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	classicPath := filepath.Join(dir, "classic.yaml")
	if err := os.WriteFile(classicPath, []byte("ui:\n  tui: classic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		global  string
		env     map[string]string
		want    string
		wantEnv string
	}{
		{"default", "", nil, config.TUIFullscreen, ""},
		{"global config", classicPath, nil, config.TUIClassic, ""},
		{"no flicker on", classicPath, map[string]string{"KODE_NO_FLICKER": "1"}, config.TUIFullscreen, "KODE_NO_FLICKER"},
		{"no flicker off", "", map[string]string{"KODE_NO_FLICKER": "0"}, config.TUIClassic, "KODE_NO_FLICKER"},
		{"alternate screen disabled", "", map[string]string{"KODE_NO_FLICKER": "1", "KODE_DISABLE_ALTERNATE_SCREEN": "1"}, config.TUIClassic, "KODE_DISABLE_ALTERNATE_SCREEN"},
		{"other values ignored", "", map[string]string{"KODE_NO_FLICKER": "yes", "KODE_DISABLE_ALTERNATE_SCREEN": "0"}, config.TUIFullscreen, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := []config.Option{config.WithEnvLookup(func(k string) (string, bool) {
				v, ok := tc.env[k]
				return v, ok
			})}
			if tc.global != "" {
				opts = append(opts, config.WithGlobalConfigPath(tc.global))
			}
			cfg, err := config.Load(opts...)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.UI.TUI != tc.want || cfg.UI.TUIEnv != tc.wantEnv {
				t.Errorf("ui = %+v, want tui %q from %q", cfg.UI, tc.want, tc.wantEnv)
			}
		})
	}
}

func TestUITUIComesOnlyFromTheGlobalConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	project := filepath.Join(dir, ".kode.yaml")
	if err := os.WriteFile(project, []byte("ui:\n  tui: classic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.WithProjectConfigPath(project), config.WithEnvLookup(func(string) (string, bool) { return "", false })); err == nil {
		t.Error("a project .kode.yaml set ui.tui")
	}
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("ui:\n  tui: tiles\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.WithGlobalConfigPath(bad), config.WithEnvLookup(func(string) (string, bool) { return "", false })); err == nil || !strings.Contains(err.Error(), "ui.tui") {
		t.Errorf("unknown renderer accepted: %v", err)
	}
}

func TestSaveTUIKeepsTheRestOfTheConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	src := "# my settings\nmodels:\n  main:\n    model: \"m1\" # pinned\nui:\n  tui: fullscreen # renderer\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := config.SaveTUI(path, config.TUIClassic)
	if err != nil || !saved {
		t.Fatalf("SaveTUI = %v, %v", saved, err)
	}
	raw, _ := os.ReadFile(path)
	for _, want := range []string{"# my settings", "model: \"m1\" # pinned", "tui: classic # renderer"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("saved config lost %q:\n%s", want, raw)
		}
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil || cfg.UI.TUI != config.TUIClassic || cfg.Models.Main.Model != "m1" {
		t.Errorf("reload: %+v, %v", cfg.UI, err)
	}

	// A config without ui gets the section; a missing file is not created,
	// since it is what starts first-run setup.
	other := filepath.Join(dir, "other.yaml")
	if err := os.WriteFile(other, []byte("log:\n  level: warn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if saved, err := config.SaveTUI(other, config.TUIFullscreen); err != nil || !saved {
		t.Fatalf("SaveTUI without ui = %v, %v", saved, err)
	}
	if raw, _ := os.ReadFile(other); !strings.Contains(string(raw), "ui:\n  tui: fullscreen\n") || !strings.Contains(string(raw), "level: warn") {
		t.Errorf("saved = %q", raw)
	}
	missing := filepath.Join(dir, "missing.yaml")
	if saved, err := config.SaveTUI(missing, config.TUIClassic); saved || err != nil {
		t.Errorf("SaveTUI on a missing file = %v, %v", saved, err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("SaveTUI created the config file")
	}
}

func TestSavePlainSetting(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("# mine\nui:\n  bell: true # loud\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"ui.bell": "false", "agent.keep_awake": "false", "agents.open_by_default": "true", "permissions.default_mode": "auto", "permissions.sandbox": "false"} {
		if saved, err := config.SavePlainSetting(path, key, value); err != nil || !saved {
			t.Errorf("%s=%s: %v, %v", key, value, saved, err)
		}
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil || cfg.UI.Bell || cfg.Agent.KeepAwake || !cfg.Agents.OpenByDefault || cfg.Permissions.DefaultMode != "auto" || !cfg.Permissions.SandboxOff() {
		t.Errorf("reload: %+v, %v", cfg, err)
	}
	before, _ := os.ReadFile(path)
	if !strings.Contains(string(before), "# mine") || !strings.Contains(string(before), "bell: false # loud") {
		t.Errorf("the file lost its comments:\n%s", before)
	}
	for key, value := range map[string]string{"permissions.default_mode": "yolo", "ui.bell": "loud", "permissions.allow_commands": "rm"} {
		if _, err := config.SavePlainSetting(path, key, value); err == nil {
			t.Errorf("%s=%s was saved", key, value)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("a refused value changed the file:\n%s", after)
	}
}

func TestSaveTUIEdgeCases(t *testing.T) {
	t.Parallel()

	noEnv := config.WithEnvLookup(func(string) (string, bool) { return "", false })
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"null ui", "log:\n  level: warn\nui:\n", "log:\n  level: warn\nui:\n  tui: classic\n"},
		{"tilde ui", "ui: ~\nlog:\n  level: warn\n", "ui:\n  tui: classic\nlog:\n  level: warn\n"},
		{
			"blank lines between sections",
			"# settings\n\nlog:\n  level: warn\n\n# renderer\nui:\n  tui: fullscreen # pick\n\n\nmodels:\n  main:\n    model: m1\n",
			"# settings\n\nlog:\n  level: warn\n\n# renderer\nui:\n  tui: classic # pick\n\nmodels:\n  main:\n    model: m1\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.src), 0o600); err != nil {
				t.Fatal(err)
			}
			if saved, err := config.SaveTUI(path, config.TUIClassic); err != nil || !saved {
				t.Fatalf("SaveTUI = %v, %v", saved, err)
			}
			raw, _ := os.ReadFile(path)
			if string(raw) != tc.want {
				t.Errorf("saved:\n%s\nwant:\n%s", raw, tc.want)
			}
			if cfg, err := config.Load(config.WithGlobalConfigPath(path), noEnv); err != nil || cfg.UI.TUI != config.TUIClassic {
				t.Errorf("reload: %+v, %v", cfg.UI, err)
			}
		})
	}

	t.Run("symlinked config", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "dotfiles", "kode.yaml")
		if err := os.Mkdir(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("# mine\nlog:\n  level: warn\nui:\n  tui: fullscreen\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o640); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "config.yaml")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if saved, err := config.SaveTUI(link, config.TUIClassic); err != nil || !saved {
			t.Fatalf("SaveTUI = %v, %v", saved, err)
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("config.yaml is no longer a symlink: %v, %v", fi, err)
		}
		fi, err := os.Stat(target)
		if err != nil || fi.Mode().Perm() != 0o640 {
			t.Errorf("target mode = %v, %v; want 0640", fi, err)
		}
		raw, _ := os.ReadFile(target)
		if want := "# mine\nlog:\n  level: warn\nui:\n  tui: classic\n"; string(raw) != want {
			t.Errorf("target = %q, want %q", raw, want)
		}
	})
}

// "NAME= # note" leaves NAME empty: the note is not an API key.
func TestDotEnvEmptyValueWithACommentIsNoKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("KODE_API_KEY= # paste the key here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.WithDotEnvPath(path), config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers["default"].APIKey.Value(); got != "" {
		t.Errorf("APIKey = %q, want none", got)
	}
}

func TestPromptSuggestionsSetting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ yaml, env, want, from string }{
		{"", "", "auto", ""},
		{"ui: {prompt_suggestions: off}", "", "off", ""},
		{"ui: {prompt_suggestions: false}", "", "off", ""},
		{"ui: {prompt_suggestions: \"on\"}", "", "on", ""},
		{"ui: {prompt_suggestions: on}", "false", "off", "KODE_PROMPT_SUGGESTIONS"},
		{"ui: {prompt_suggestions: off}", "true", "on", "KODE_PROMPT_SUGGESTIONS"},
		{"ui: {prompt_suggestions: sometimes}", "", "", ""},
	} {
		t.Run(tc.yaml+" env "+tc.env, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(k string) (string, bool) {
				return tc.env, k == "KODE_PROMPT_SUGGESTIONS" && tc.env != ""
			}))
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "want auto, on or off") {
					t.Errorf("err = %v", err)
				}
				return
			}
			if err != nil || cfg.UI.PromptSuggestions != tc.want || cfg.UI.SuggestionsEnv != tc.from {
				t.Errorf("suggestions = %q from %q (%v), want %q", cfg.UI.PromptSuggestions, cfg.UI.SuggestionsEnv, err, tc.want)
			}
		})
	}
}

// A variable may come from the directory that kode starts in, such as with direnv.
func TestTheEnvironmentCannotTurnOnBypassPermissions(t *testing.T) {
	t.Parallel()
	for mode, refused := range map[string]bool{"auto": false, "bypassPermissions": true} {
		_, err := config.Load(config.WithEnvLookup(func(name string) (string, bool) { return mode, name == "KODE_PERMISSION_MODE" }))
		if got := err != nil && strings.Contains(err.Error(), "--dangerously-skip-permissions"); got != refused {
			t.Errorf("%s: %v", mode, err)
		}
	}
}
