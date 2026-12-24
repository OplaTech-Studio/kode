package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

const providersSrc = `# my settings

providers:
  default:
    base_url: "https://api.example.com/v1" # gateway
  shared:
    base_url: "https://shared.example.com/v1"
    api_key_env: "KODE_API_KEY"
  spare:
    base_url: "https://spare.example.com/v1"
    api_key_env: "KODE_SPARE_API_KEY"

models:
  main:
    provider: "default"
    model: "m1" # daily driver
    context_window: 200000
  choices:
    - provider: "shared"
      model: "s1"
      context_window: 100000
`

const envSrc = "# keys\nKODE_API_KEY=sk-default\nexport KODE_SPARE_API_KEY=sk-spare\n"

// providerHome writes providersSrc and envSrc into a fresh kode home.
func providerHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(providersSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".env"), []byte(envSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func loadHome(t *testing.T, home string) config.Config {
	t.Helper()
	cfg, err := config.Load(
		config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")),
		config.WithDotEnvPath(filepath.Join(home, ".env")),
		config.WithEnvLookup(noEnv),
	)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	return cfg
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestProviderNameAndKeyEnv(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		ok   bool
		env  string
	}{
		{"openrouter", true, "KODE_OPENROUTER_API_KEY"},
		{"my-proxy2", true, "KODE_MY_PROXY2_API_KEY"},
		{"", false, ""},
		{"Upper", false, ""},
		{"-lead", false, ""},
		{"trail-", false, ""},
		{"has space", false, ""},
		{"x=y", false, ""},
		{strings.Repeat("a", 33), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := config.CheckProviderName(tc.name); (err == nil) != tc.ok {
				t.Fatalf("CheckProviderName(%q) = %v, want ok=%v", tc.name, err, tc.ok)
			}
			if tc.ok && config.ProviderKeyEnv(tc.name) != tc.env {
				t.Errorf("ProviderKeyEnv(%q) = %q, want %q", tc.name, config.ProviderKeyEnv(tc.name), tc.env)
			}
		})
	}
}

func TestAddProvider(t *testing.T) {
	t.Parallel()

	t.Run("stores the key under its own variable and keeps the rest", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		env, err := config.AddProvider(home, "openrouter", config.ProviderInput{
			BaseURL: "https://openrouter.ai/api/v1", APIKey: config.NewSecret("sk-or#1"),
		})
		if err != nil || env != "KODE_OPENROUTER_API_KEY" {
			t.Fatalf("AddProvider = %q, %v", env, err)
		}
		raw := readFile(t, filepath.Join(home, "config.yaml"))
		mustContain(t, []byte(raw), "# my settings", "# gateway", "# daily driver", "openrouter:", "api_key_env: KODE_OPENROUTER_API_KEY")
		dotEnv := readFile(t, filepath.Join(home, ".env"))
		if !strings.HasPrefix(dotEnv, envSrc) || !strings.Contains(dotEnv, "KODE_OPENROUTER_API_KEY=\"sk-or#1\"\n") {
			t.Errorf(".env = %q", dotEnv)
		}
		if fi, err := os.Stat(filepath.Join(home, ".env")); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf(".env mode = %v, %v", fi, err)
		}
		cfg := loadHome(t, home)
		p := cfg.Providers["openrouter"]
		if p.BaseURL != "https://openrouter.ai/api/v1" || p.APIKey.Value() != "sk-or#1" || p.CacheMode != "ephemeral_blocks" {
			t.Errorf("openrouter = %+v (key %q)", p, p.APIKey.Value())
		}
		if cfg.Providers["default"].APIKey.Value() != "sk-default" || cfg.Providers["spare"].APIKey.Value() != "sk-spare" {
			t.Error("existing keys changed")
		}
	})
	t.Run("a local provider without a key reads no variable", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		env, err := config.AddProvider(home, "ollama", config.ProviderInput{BaseURL: "http://localhost:11434/v1"})
		if err != nil || env != "" {
			t.Fatalf("AddProvider = %q, %v", env, err)
		}
		if got := readFile(t, filepath.Join(home, ".env")); got != envSrc {
			t.Errorf(".env changed: %q", got)
		}
		if p := loadHome(t, home).Providers["ollama"]; p.APIKeyEnv != "" || !p.APIKey.IsEmpty() {
			t.Errorf("ollama = %+v", p)
		}
	})
	t.Run("a symlinked config stays a symlink", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		target := filepath.Join(t.TempDir(), "real.yaml")
		if err := os.Rename(filepath.Join(home, "config.yaml"), target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(home, "config.yaml")); err != nil {
			t.Fatal(err)
		}
		if _, err := config.AddProvider(home, "deepseek", config.ProviderInput{BaseURL: "https://api.deepseek.com/v1", APIKey: config.NewSecret("sk-ds")}); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(filepath.Join(home, "config.yaml")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("config.yaml is no longer a symlink: %v, %v", fi, err)
		}
		mustContain(t, []byte(readFile(t, target)), "deepseek:", "# gateway")
	})
	for _, tc := range []struct {
		name, provider, url, key, want string
	}{
		{"an existing name", "spare", "https://x.example/v1", "", "already exists"},
		{"an existing name in another case", "Spare", "https://x.example/v1", "", "a-z"},
		{"plain http to another host", "plain", "http://example.com/v1", "sk", "https"},
		{"a name whose variable the remote server reads", "remote", "https://x.example/v1", "sk", "KODE_REMOTE_API_KEY"},
		{"a key with a space", "spaced", "https://x.example/v1", "sk 1", "space"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			home := providerHome(t)
			_, err := config.AddProvider(home, tc.provider, config.ProviderInput{BaseURL: tc.url, APIKey: config.NewSecret(tc.key)})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("AddProvider = %v, want an error about %q", err, tc.want)
			}
			if readFile(t, filepath.Join(home, "config.yaml")) != providersSrc || readFile(t, filepath.Join(home, ".env")) != envSrc {
				t.Error("a refused add changed a file")
			}
		})
	}
	t.Run("never creates config.yaml", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		if _, err := config.AddProvider(home, "x", config.ProviderInput{BaseURL: "https://x.example/v1", APIKey: config.NewSecret("sk")}); err == nil {
			t.Fatal("added a provider without config.yaml")
		}
		for _, f := range []string{"config.yaml", ".env"} {
			if _, err := os.Stat(filepath.Join(home, f)); err == nil {
				t.Errorf("%s was created", f)
			}
		}
	})
}

func TestUpdateProvider(t *testing.T) {
	t.Parallel()

	t.Run("a new base URL alone keeps the key", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		env, err := config.UpdateProvider(home, "spare", config.ProviderInput{BaseURL: "https://spare.example.com/v2"})
		if err != nil || env != "" {
			t.Fatalf("UpdateProvider = %q, %v", env, err)
		}
		p := loadHome(t, home).Providers["spare"]
		if p.BaseURL != "https://spare.example.com/v2" || p.APIKey.Value() != "sk-spare" {
			t.Errorf("spare = %+v", p)
		}
	})
	t.Run("a key replaces the provider's own variable", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		env, err := config.UpdateProvider(home, "spare", config.ProviderInput{SetKey: true, APIKey: config.NewSecret("sk-new")})
		if err != nil || env != "KODE_SPARE_API_KEY" {
			t.Fatalf("UpdateProvider = %q, %v", env, err)
		}
		if got := readFile(t, filepath.Join(home, ".env")); strings.Contains(got, "sk-spare") || strings.Count(got, "KODE_SPARE_API_KEY=") != 1 {
			t.Errorf(".env = %q", got)
		}
		if p := loadHome(t, home).Providers["spare"]; p.APIKey.Value() != "sk-new" {
			t.Error("key not replaced")
		}
	})
	t.Run("a shared variable is left alone and the provider gets its own", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		env, err := config.UpdateProvider(home, "shared", config.ProviderInput{
			BaseURL: "https://other.example.com/v1", SetKey: true, APIKey: config.NewSecret("sk-other"),
		})
		if err != nil || env != "KODE_SHARED_API_KEY" {
			t.Fatalf("UpdateProvider = %q, %v", env, err)
		}
		cfg := loadHome(t, home)
		if cfg.Providers["default"].APIKey.Value() != "sk-default" || cfg.Providers["shared"].APIKey.Value() != "sk-other" {
			t.Errorf("default key %q, shared key %q", cfg.Providers["default"].APIKey.Value(), cfg.Providers["shared"].APIKey.Value())
		}
	})
	t.Run("an empty key drops the provider's line", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		if _, err := config.UpdateProvider(home, "spare", config.ProviderInput{BaseURL: "http://127.0.0.1:8000/v1", SetKey: true}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(home, ".env")); got != "# keys\nKODE_API_KEY=sk-default\n" {
			t.Errorf(".env = %q", got)
		}
	})
	t.Run("an unknown provider is an error", func(t *testing.T) {
		t.Parallel()
		if _, err := config.UpdateProvider(providerHome(t), "nope", config.ProviderInput{BaseURL: "https://x.example/v1"}); err == nil {
			t.Fatal("updated a provider that does not exist")
		}
	})
}

func TestRemoveProvider(t *testing.T) {
	t.Parallel()

	t.Run("removes it and its own key", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		dropped, shared, err := config.RemoveProvider(home, "spare", true)
		if err != nil || dropped != "KODE_SPARE_API_KEY" || shared != "" {
			t.Fatalf("RemoveProvider = %q, %q, %v", dropped, shared, err)
		}
		if _, ok := loadHome(t, home).Providers["spare"]; ok {
			t.Error("spare still configured")
		}
		if got := readFile(t, filepath.Join(home, ".env")); got != "# keys\nKODE_API_KEY=sk-default\n" {
			t.Errorf(".env = %q", got)
		}
		mustContain(t, []byte(readFile(t, filepath.Join(home, "config.yaml"))), "# gateway", "shared:")
	})
	t.Run("keeps the key when asked", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		if _, _, err := config.RemoveProvider(home, "spare", false); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(home, ".env")); got != envSrc {
			t.Errorf(".env = %q", got)
		}
	})
	for _, tc := range []struct{ name, provider, want string }{
		{"default", "default", "cannot be removed"},
		{"a provider a choice uses", "shared", "models.choices (s1)"},
		{"an unknown provider", "nope", "not in the config file"},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			home := providerHome(t)
			_, _, err := config.RemoveProvider(home, tc.provider, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RemoveProvider = %v, want %q", err, tc.want)
			}
			if readFile(t, filepath.Join(home, "config.yaml")) != providersSrc || readFile(t, filepath.Join(home, ".env")) != envSrc {
				t.Error("a refused removal changed a file")
			}
		})
	}
	t.Run("a variable another provider reads stays", func(t *testing.T) {
		t.Parallel()
		home := providerHome(t)
		src := strings.Replace(providersSrc, "    - provider: \"shared\"", "    - provider: \"default\"", 1)
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		dropped, shared, err := config.RemoveProvider(home, "shared", true)
		if err != nil || dropped != "" || shared != "provider default" {
			t.Fatalf("RemoveProvider = %q, %q, %v", dropped, shared, err)
		}
		if got := readFile(t, filepath.Join(home, ".env")); got != envSrc {
			t.Errorf(".env = %q", got)
		}
	})
}

func TestProviderUsersCountsRolesAndChoices(t *testing.T) {
	t.Parallel()

	models := config.ModelsConfig{
		Main:      config.ModelSpec{Model: "a"},
		Fast:      config.ModelSpec{Provider: "or", Model: "b"},
		Embedding: config.ModelSpec{Provider: "or"},
		Choices:   []config.ModelSpec{{Provider: "or", Model: "c"}, {Model: "d"}},
	}
	if roles, choices := config.ProviderUsers(models, "or"); strings.Join(roles, ",") != "fast" || strings.Join(choices, ",") != "c" {
		t.Errorf("or: %v %v", roles, choices)
	}
	if roles, choices := config.ProviderUsers(models, "default"); strings.Join(roles, ",") != "main" || strings.Join(choices, ",") != "d" {
		t.Errorf("default: %v %v", roles, choices)
	}
}

func TestLoadMarksAKeyFromTheEnvironment(t *testing.T) {
	t.Parallel()

	home := providerHome(t)
	cfg, err := config.Load(
		config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")),
		config.WithDotEnvPath(filepath.Join(home, ".env")),
		config.WithEnvLookup(func(k string) (string, bool) {
			if k == "KODE_SPARE_API_KEY" {
				return "sk-from-shell", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Providers["spare"]; !p.KeyFromEnv || p.APIKey.Value() != "sk-from-shell" {
		t.Errorf("spare = %+v", p)
	}
	if cfg.Providers["default"].KeyFromEnv {
		t.Error("a key from ~/.kode/.env is marked as from the environment")
	}
}
