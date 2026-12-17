package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestNeedsOnboardingAndSaveOnboardingAtomicSecurity(t *testing.T) {
	t.Parallel()

	homeDir := filepath.Join(t.TempDir(), ".kode")

	// 1. Fresh machine with no config.yaml and no KODE_API_KEY needs onboarding.
	cfg, err := config.Load(config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatal(err)
	}
	if !config.NeedsOnboarding(homeDir, cfg) {
		t.Fatalf("expected NeedsOnboarding=true on fresh home without config.yaml or API key")
	}

	// 2. If KODE_API_KEY is already set in env, onboarding is skipped automatically.
	cfgWithEnv, err := config.Load(config.WithEnvLookup(func(k string) (string, bool) {
		if k == "KODE_API_KEY" {
			return "sk-from-env", true
		}
		return "", false
	}))
	if err != nil {
		t.Fatal(err)
	}
	if config.NeedsOnboarding(homeDir, cfgWithEnv) {
		t.Fatalf("expected NeedsOnboarding=false when KODE_API_KEY is already provided via env")
	}

	// 3. Seed an existing unrelated env var in ~/.kode/.env to verify SaveOnboarding preserves it.
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(homeDir, ".env")
	if err := os.WriteFile(envPath, []byte("KODE_REMOTE_API_KEY=keep-me-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	secretKey := "sk-live-super-secret-value"
	if _, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL:       "https://openrouter.ai/api/v1",
		Model:         "anthropic/claude-sonnet-4",
		FastModel:     "anthropic/claude-3.5-haiku",
		ContextWindow: 200000,
		CacheMode:     "ephemeral_blocks",
		APIKeyEnv:     "KODE_API_KEY",
		APIKey:        config.NewSecret(secretKey),
	}); err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}

	// Verify 0700 dir and 0600 file permissions, and raw API key NEVER written to config.yaml.
	dirInfo, err := os.Stat(homeDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("homeDir perm = %o (err=%v), want 0700", dirInfo.Mode().Perm(), err)
	}
	cfgPath := filepath.Join(homeDir, "config.yaml")
	cfgInfo, err := os.Stat(cfgPath)
	if err != nil || cfgInfo.Mode().Perm() != 0o600 {
		t.Errorf("config.yaml perm = %o (err=%v), want 0600", cfgInfo.Mode().Perm(), err)
	}
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgRaw), secretKey) {
		t.Fatalf("raw API key leaked into config.yaml:\n%s", cfgRaw)
	}

	envInfo, err := os.Stat(envPath)
	if err != nil || envInfo.Mode().Perm() != 0o600 {
		t.Errorf(".env perm = %o (err=%v), want 0600", envInfo.Mode().Perm(), err)
	}
	envRaw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envRaw), "KODE_REMOTE_API_KEY=keep-me-123") {
		t.Errorf("SaveOnboarding dropped existing unrelated .env key:\n%s", envRaw)
	}

	// Reload through strict config.Load (KnownFields=true) and verify NeedsOnboarding is now false!
	reloaded, err := config.Load(
		config.WithGlobalConfigPath(cfgPath),
		config.WithDotEnvPath(envPath),
		config.WithEnvLookup(noEnv),
	)
	if err != nil {
		t.Fatalf("config.Load after SaveOnboarding: %v", err)
	}
	if config.NeedsOnboarding(homeDir, reloaded) {
		t.Fatalf("expected NeedsOnboarding=false after SaveOnboarding")
	}
	if reloaded.Providers["default"].BaseURL != "https://openrouter.ai/api/v1" ||
		reloaded.Providers["default"].CacheMode != "ephemeral_blocks" ||
		reloaded.Providers["default"].APIKey.Value() != secretKey ||
		reloaded.Models.Main.Model != "anthropic/claude-sonnet-4" ||
		reloaded.Models.Fast.Model != "anthropic/claude-3.5-haiku" ||
		reloaded.Models.Main.ContextWindow != 200000 {
		t.Fatalf("reloaded config mismatch: %+v", reloaded)
	}
}

func TestSaveOnboardingLocalOllamaSkipsKeyAndPreservesExistingConfigSections(t *testing.T) {
	t.Parallel()

	homeDir := filepath.Join(t.TempDir(), ".kode")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(homeDir, "config.yaml")
	existing := `providers:
  default:
    base_url: "https://api.openai.com/v1"
    api_key_env: "KODE_API_KEY"
models:
  main:
    provider: "default"
    model: "gpt-4.1"
    context_window: 128000
permissions:
  default_mode: "acceptEdits"
  allow_commands:
    - "go test"
`
	if err := os.WriteFile(cfgPath, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL:       "http://localhost:11434/v1",
		Model:         "qwen2.5-coder:14b",
		ContextWindow: 32768,
		CacheMode:     "none",
	}); err != nil {
		t.Fatalf("SaveOnboarding localhost: %v", err)
	}

	reloaded, err := config.Load(config.WithGlobalConfigPath(cfgPath), config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.Permissions.DefaultMode != "acceptEdits" || len(reloaded.Permissions.AllowCommands) != 1 || reloaded.Permissions.AllowCommands[0] != "go test" {
		t.Fatalf("SaveOnboarding clobbered existing permissions: %+v", reloaded.Permissions)
	}
	if reloaded.Providers["default"].BaseURL != "http://localhost:11434/v1" || reloaded.Models.Main.Model != "qwen2.5-coder:14b" {
		t.Fatalf("reloaded provider/model mismatch: %+v", reloaded)
	}
}

func TestValidateProviderBaseURLNeedsHTTPSExceptLoopback(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		url     string
		wantErr string
	}{
		{url: "https://api.openai.com/v1"},
		{url: "http://127.0.0.1:8080/v1"},
		{url: "http://localhost:11434/v1"},
		{url: "http://[::1]:8000/v1"},
		{url: "http://ollama.localhost/v1"},
		{url: "http://evil.example/v1", wantErr: "must use https"},
		{url: "http://localhost.evil.example/v1", wantErr: "must use https"},
		{url: "http://", wantErr: "not an absolute URL"},
		{url: "https://", wantErr: "not an absolute URL"},
		{url: "https://:443/v1", wantErr: "not an absolute URL"},
		{url: "api.openai.com/v1", wantErr: "not an absolute URL"},
		{url: "ftp://files.example/v1", wantErr: "not an absolute URL"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			t.Parallel()
			raw := "providers:\n  default:\n    base_url: \"" + tc.url + "\"\n  second:\n    base_url: \"https://other.example/v1\"\n"
			cfgFile := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(cfgFile, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := config.Load(config.WithGlobalConfigPath(cfgFile), config.WithEnvLookup(noEnv))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "providers.default.base_url") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load err = %v, want providers.default.base_url ... %s", err, tc.wantErr)
			}
		})
	}

	t.Run("KODE_BASE_URL is checked too", func(t *testing.T) {
		t.Parallel()
		_, err := config.Load(config.WithEnvLookup(func(k string) (string, bool) {
			if k == "KODE_BASE_URL" {
				return "http://evil.example/v1", true
			}
			return "", false
		}))
		if err == nil || !strings.Contains(err.Error(), "must use https") {
			t.Fatalf("Load err = %v, want https error", err)
		}
	})
}

func TestDotEnvKeyRoundTripAndDuplicateReplacement(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"sk-plain_123", "sk-with#hash", "'starts-with-quote", "sk=equals=", "sk-ünïcode", "a'b#c"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			homeDir := t.TempDir()
			envPath := filepath.Join(homeDir, ".env")
			seed := "# keys\nexport KODE_API_KEY=old-one\nOTHER=keep\nKODE_API_KEY = old-two\nexport\tKODE_API_KEY=\"old-three\"\n"
			if err := os.WriteFile(envPath, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
				BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", APIKey: config.NewSecret(key),
			}); err != nil {
				t.Fatalf("SaveOnboarding: %v", err)
			}
			raw, _ := os.ReadFile(envPath)
			if n := strings.Count(string(raw), "KODE_API_KEY"); n != 1 {
				t.Fatalf(".env sets KODE_API_KEY %d times, want 1:\n%s", n, raw)
			}
			if !strings.Contains(string(raw), "# keys\n") || !strings.Contains(string(raw), "OTHER=keep\n") {
				t.Fatalf(".env lost unrelated lines:\n%s", raw)
			}
			cfg, err := config.Load(
				config.WithGlobalConfigPath(filepath.Join(homeDir, "config.yaml")),
				config.WithDotEnvPath(envPath),
				config.WithEnvLookup(noEnv),
			)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Providers["default"].APIKey.Value(); got != key {
				t.Fatalf("key read back = %q, want %q", got, key)
			}
		})
	}

	for _, bad := range []string{`sk-"quoted"`, `sk-back\slash`, "sk with space", "sk-\ttab", "sk-\x1bescape", "sk-\u202ebidi"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			t.Parallel()
			homeDir := t.TempDir()
			_, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
				BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", APIKey: config.NewSecret(bad),
			})
			if err == nil || !strings.Contains(err.Error(), "API key") {
				t.Fatalf("SaveOnboarding err = %v, want an API key error", err)
			}
			if entries, _ := os.ReadDir(homeDir); len(entries) != 0 {
				t.Fatalf("rejected key still wrote %v", entries)
			}
		})
	}
}

func TestSaveOnboardingFailedDotEnvWriteLeavesNoConfig(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(homeDir, ".env"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", APIKey: config.NewSecret("sk-test-123"),
	})
	if err == nil {
		t.Fatal("SaveOnboarding succeeded with .env a directory")
	}
	if _, statErr := os.Stat(filepath.Join(homeDir, "config.yaml")); statErr == nil {
		t.Fatal("config.yaml was written although .env failed, so setup would count as done")
	}
}

func TestSaveOnboardingEditsConfigInPlace(t *testing.T) {
	t.Parallel()

	const src = `# my kode settings
providers:
  default:
    base_url: "https://api.openai.com/v1" # work account
    api_key_env: "KODE_API_KEY"
    timeout: 60s
  cheap:
    base_url: "https://cheap.example/v1"
    api_key_env: "CHEAP_KEY"

models:
  main:
    provider: "default"
    model: "gpt-4.1"
    context_window: 1000000
    pricing:
      input_per_1m: 2
  fast:
    provider: "cheap"
    model: "cheap-mini"
    context_window: 64000
  embedding:
    provider: "default"
    model: "text-embedding-3-small"
  choices:
    - model: "gpt-4.1"
      context_window: 1000000
    - provider: "cheap"
      model: "cheap-large"
      context_window: 64000

# keep this
permissions:
  default_mode: "acceptEdits"
`

	t.Run("same model keeps its context window, other providers and comments", func(t *testing.T) {
		t.Parallel()
		homeDir := privateTempDir(t)
		cfgPath := filepath.Join(homeDir, "config.yaml")
		if err := os.WriteFile(cfgPath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		notes, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
			BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", FastModel: "gpt-4.1-mini", ContextWindow: 128000,
		})
		if err != nil {
			t.Fatalf("SaveOnboarding: %v", err)
		}
		if len(notes) != 0 {
			t.Errorf("notes = %q, want none when the base URL did not change", notes)
		}
		raw, _ := os.ReadFile(cfgPath)
		for _, want := range []string{"# my kode settings", "# work account", "# keep this", "timeout: 60s", "CHEAP_KEY", "cheap-large"} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("config lost %q:\n%s", want, raw)
			}
		}
		if strings.Contains(string(raw), "idle_timeout") || strings.Contains(string(raw), "send_reasoning") || strings.Contains(string(raw), "max_turn_input_tokens") {
			t.Errorf("SaveOnboarding wrote defaults into the file:\n%s", raw)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(cfgPath), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Models.Main.ContextWindow != 1000000 || cfg.Models.Main.Pricing.InputPer1M != 2 {
			t.Errorf("main = %+v, want the configured context window and pricing kept", cfg.Models.Main)
		}
		if cfg.Models.Fast.Provider != "cheap" || cfg.Models.Fast.Model != "cheap-mini" {
			t.Errorf("fast = %+v, want the fast model on provider cheap left alone", cfg.Models.Fast)
		}
		if cfg.Permissions.DefaultMode != "acceptEdits" || cfg.Providers["cheap"].BaseURL != "https://cheap.example/v1" {
			t.Errorf("unrelated settings changed: %+v", cfg)
		}
	})

	t.Run("new host warns about roles still on provider default", func(t *testing.T) {
		t.Parallel()
		homeDir := privateTempDir(t)
		cfgPath := filepath.Join(homeDir, "config.yaml")
		if err := os.WriteFile(cfgPath, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		notes, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
			BaseURL: "https://openrouter.ai/api/v1", Model: "anthropic/claude-sonnet-4", ContextWindow: 200000,
		})
		if err != nil {
			t.Fatalf("SaveOnboarding: %v", err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], "models.embedding") || !strings.Contains(notes[0], "1 of models.choices") {
			t.Errorf("notes = %q, want one line naming models.embedding and 1 of models.choices", notes)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(cfgPath), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Models.Main.Model != "anthropic/claude-sonnet-4" || cfg.Models.Main.ContextWindow != 200000 || cfg.Models.Main.Pricing.InputPer1M != 0 {
			t.Errorf("main = %+v, want the new model with its window and no old pricing", cfg.Models.Main)
		}
		if cfg.Providers["default"].Timeout.Std().String() != "1m0s" {
			t.Errorf("default provider lost its timeout: %+v", cfg.Providers["default"])
		}
	})
}

func TestSaveOnboardingWritesThroughSymlinks(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	homeDir := filepath.Join(dir, "home")
	dotfiles := filepath.Join(dir, "dotfiles")
	for _, d := range []string{homeDir, dotfiles} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgTarget := filepath.Join(dotfiles, "kode.yaml")
	envTarget := filepath.Join(dotfiles, "kode.env")
	if err := os.WriteFile(cfgTarget, []byte("# dotfiles\nlog:\n  level: warn\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfgTarget, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envTarget, []byte("OTHER=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"config.yaml": cfgTarget, ".env": envTarget} {
		if err := os.Symlink(target, filepath.Join(homeDir, link)); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", APIKey: config.NewSecret("sk-link-1"),
	}); err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}
	for _, link := range []string{"config.yaml", ".env"} {
		if fi, err := os.Lstat(filepath.Join(homeDir, link)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is no longer a symlink: %v", link, err)
		}
	}
	if fi, err := os.Stat(cfgTarget); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("config target mode = %v, %v; want 0640", fi, err)
	}
	raw, _ := os.ReadFile(cfgTarget)
	if !strings.Contains(string(raw), "# dotfiles") || !strings.Contains(string(raw), "gpt-4.1") {
		t.Errorf("config target = %q", raw)
	}
	if env, _ := os.ReadFile(envTarget); string(env) != "OTHER=1\nKODE_API_KEY=sk-link-1\n" {
		t.Errorf(".env target = %q", env)
	}
}

func TestSaveOnboardingLeavesExistingHomeModeAndWarns(t *testing.T) {
	t.Parallel()

	homeDir := filepath.Join(t.TempDir(), "kode")
	if err := os.Mkdir(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(homeDir, 0o777); err != nil {
		t.Fatal(err)
	}
	notes, err := config.SaveOnboarding(homeDir, config.OnboardingInput{BaseURL: "http://localhost:11434/v1", Model: "qwen"})
	if err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}
	if fi, _ := os.Stat(homeDir); fi.Mode().Perm() != 0o777 {
		t.Errorf("home mode = %o, want it left as the user set it", fi.Mode().Perm())
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "writable by other users") {
		t.Errorf("notes = %q, want a warning about the writable home", notes)
	}
}

func TestSaveOnboardingRejectsInsecureBaseURL(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	for _, u := range []string{"http://evil.example/v1", "http://"} {
		if _, err := config.SaveOnboarding(homeDir, config.OnboardingInput{BaseURL: u, Model: "m", APIKey: config.NewSecret("sk-1")}); err == nil {
			t.Errorf("SaveOnboarding(%q) succeeded", u)
		}
	}
	if entries, _ := os.ReadDir(homeDir); len(entries) != 0 {
		t.Fatalf("rejected base URL still wrote %v", entries)
	}
}

func TestSaveOnboardingFailedConfigWriteRestoresDotEnv(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	homeDir := filepath.Join(dir, "home")
	locked := filepath.Join(dir, "locked")
	for _, d := range []string{homeDir, locked} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// config.yaml points into a directory kode cannot create files in, so the
	// config write fails after .env was written.
	target := filepath.Join(locked, "kode.yaml")
	if err := os.WriteFile(target, []byte("log:\n  level: warn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(homeDir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	envPath := filepath.Join(homeDir, ".env")
	const oldEnv = "KODE_API_KEY=sk-old\n"
	if err := os.WriteFile(envPath, []byte(oldEnv), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL: "https://openrouter.ai/api/v1", Model: "m", APIKey: config.NewSecret("sk-new"),
	})
	if err == nil {
		t.Fatal("SaveOnboarding succeeded with config.yaml unwritable")
	}
	if raw, _ := os.ReadFile(envPath); string(raw) != oldEnv {
		t.Fatalf(".env = %q after a failed save, want the old key back", raw)
	}
}

// privateTempDir returns a 0700 temp dir. t.TempDir applies the umask, and a
// group-writable home (umask 002, common on Linux) adds a permission note the
// tests that count notes do not expect.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
