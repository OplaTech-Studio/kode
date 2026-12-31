package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestSaveRemoteConnectUpdateDisconnectAndSharedKey(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	cfgPath := filepath.Join(homeDir, "config.yaml")
	envPath := filepath.Join(homeDir, ".env")

	// SaveRemote fails cleanly before /setup has created config.yaml.
	if _, err := config.SaveRemote(homeDir, config.RemoteInput{Mode: "sync", URL: "https://zone.example"}); err == nil {
		t.Fatal("expected error when config.yaml does not exist")
	}

	initialYAML := "# keep my comment\nproviders:\n  default:\n    base_url: http://127.0.0.1:11434/v1\n    api_key_env: KODE_API_KEY\nmodels:\n  main:\n    provider: default\n    model: qwen2.5-coder:14b\n"
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Connect with HTTPS URL + API key.
	keyEnv, err := config.SaveRemote(homeDir, config.RemoteInput{
		Mode:   "sync",
		URL:    "https://zone.example",
		SetKey: true,
		APIKey: config.NewSecret("rk-zone-secret-1"),
	})
	if err != nil {
		t.Fatalf("SaveRemote connect: %v", err)
	}
	if keyEnv != config.DefaultRemoteAPIKeyEnv {
		t.Fatalf("keyEnv = %q, want %q", keyEnv, config.DefaultRemoteAPIKeyEnv)
	}

	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfgBytes), "# keep my comment") {
		t.Errorf("config.yaml lost user comment:\n%s", cfgBytes)
	}
	if strings.Contains(string(cfgBytes), "rk-zone-secret-1") {
		t.Fatalf("config.yaml must never contain raw secret")
	}
	envBytes, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envBytes), "KODE_REMOTE_API_KEY=rk-zone-secret-1") {
		t.Fatalf(".env missing remote key:\n%s", envBytes)
	}

	loaded, err := config.Load(
		config.WithGlobalConfigPath(cfgPath),
		config.WithDotEnvPath(envPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatalf("Load after connect: %v", err)
	}
	if loaded.Remote.Mode != "sync" || loaded.Remote.URL != "https://zone.example" || loaded.Remote.APIKey.Value() != "rk-zone-secret-1" {
		t.Fatalf("loaded.Remote = %+v (key %q)", loaded.Remote, loaded.Remote.APIKey.Value())
	}

	// Update URL without changing key keeps .env intact.
	if _, err := config.SaveRemote(homeDir, config.RemoteInput{
		Mode: "sync",
		URL:  "https://zone.example/api",
	}); err != nil {
		t.Fatalf("SaveRemote update URL: %v", err)
	}
	envBytes, _ = os.ReadFile(envPath)
	if !strings.Contains(string(envBytes), "KODE_REMOTE_API_KEY=rk-zone-secret-1") {
		t.Fatalf("URL update dropped existing .env key:\n%s", envBytes)
	}

	// Invalid plain HTTP URL to non-loopback host is rejected without modifying config.
	if _, err := config.SaveRemote(homeDir, config.RemoteInput{
		Mode: "sync",
		URL:  "http://evil.example",
	}); err == nil {
		t.Fatal("expected error for plain http non-loopback URL")
	}

	// Disconnect and drop key removes remote.url and the .env entry.
	dropped, err := config.SaveRemote(homeDir, config.RemoteInput{
		Mode:   "local",
		SetKey: true,
	})
	if err != nil {
		t.Fatalf("SaveRemote disconnect: %v", err)
	}
	if dropped != config.DefaultRemoteAPIKeyEnv {
		t.Errorf("dropped = %q, want %q", dropped, config.DefaultRemoteAPIKeyEnv)
	}
	loaded, err = config.Load(
		config.WithGlobalConfigPath(cfgPath),
		config.WithDotEnvPath(envPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatalf("Load after disconnect: %v", err)
	}
	if loaded.Remote.Mode != "local" || loaded.Remote.URL != "" || !loaded.Remote.APIKey.IsEmpty() {
		t.Fatalf("loaded.Remote after disconnect = %+v (key %q)", loaded.Remote, loaded.Remote.APIKey.Value())
	}

	// Shared key protection: if a provider uses the same api_key_env, disconnect must keep it in .env.
	sharedYAML := "providers:\n  default:\n    base_url: http://127.0.0.1:11434/v1\n    api_key_env: SHARED_KEY\nmodels:\n  main:\n    provider: default\n    model: m\nremote:\n  mode: sync\n  url: https://zone.example\n  api_key_env: SHARED_KEY\n"
	if err := os.WriteFile(cfgPath, []byte(sharedYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte("SHARED_KEY=shared-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err = config.Load(
		config.WithGlobalConfigPath(cfgPath),
		config.WithDotEnvPath(envPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatal(err)
	}
	if who := config.RemoteKeyEnvUser(loaded, "SHARED_KEY"); who != "provider default" {
		t.Fatalf("RemoteKeyEnvUser = %q, want %q", who, "provider default")
	}
	if dropped, err := config.SaveRemote(homeDir, config.RemoteInput{
		Mode:      "local",
		APIKeyEnv: "SHARED_KEY",
		SetKey:    true,
	}); err != nil || dropped != "" {
		t.Fatalf("SaveRemote shared key = (%q, %v), want (\"\", nil)", dropped, err)
	}
	envBytes, _ = os.ReadFile(envPath)
	if !strings.Contains(string(envBytes), "SHARED_KEY=shared-secret") {
		t.Fatalf("shared key was removed from .env:\n%s", envBytes)
	}
}

func TestSaveOnboardingOptionalRemote(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	_, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1",
		Model:   "gpt-4.1",
		APIKey:  config.NewSecret("sk-main-1"),
		Remote: &config.RemoteInput{
			Mode:   "sync",
			URL:    "https://zone.example",
			SetKey: true,
			APIKey: config.NewSecret("rk-zone-2"),
		},
	})
	if err != nil {
		t.Fatalf("SaveOnboarding with remote: %v", err)
	}

	cfgPath := filepath.Join(homeDir, "config.yaml")
	envPath := filepath.Join(homeDir, ".env")
	loaded, err := config.Load(
		config.WithGlobalConfigPath(cfgPath),
		config.WithDotEnvPath(envPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Remote.Mode != "sync" || loaded.Remote.URL != "https://zone.example" || loaded.Remote.APIKey.Value() != "rk-zone-2" {
		t.Fatalf("loaded.Remote = %+v (key %q)", loaded.Remote, loaded.Remote.APIKey.Value())
	}

	// Re-running onboarding with Remote == nil keeps existing remote config intact.
	if _, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1",
		Model:   "gpt-4.1",
	}); err != nil {
		t.Fatalf("SaveOnboarding keep remote: %v", err)
	}
	loaded, err = config.Load(
		config.WithGlobalConfigPath(cfgPath),
		config.WithDotEnvPath(envPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Remote.Mode != "sync" || loaded.Remote.URL != "https://zone.example" {
		t.Fatalf("expected remote preserved when Remote == nil, got %+v", loaded.Remote)
	}

	// Re-running onboarding with Remote.Mode == "local" disables sync.
	if _, err := config.SaveOnboarding(homeDir, config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1",
		Model:   "gpt-4.1",
		Remote:  &config.RemoteInput{Mode: "local"},
	}); err != nil {
		t.Fatalf("SaveOnboarding disable remote: %v", err)
	}
	loaded, err = config.Load(
		config.WithGlobalConfigPath(cfgPath),
		config.WithDotEnvPath(envPath),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Remote.Mode != "local" || loaded.Remote.URL != "" {
		t.Fatalf("expected remote disabled, got %+v", loaded.Remote)
	}
}

// A memory key typed for a variable that a provider reads goes to one of its
// own; the provider keeps its key.
func TestSaveRemoteDoesNotReplaceTheKeyOfAProvider(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	yaml := "providers:\n  default:\n    base_url: https://llm.example/v1\n    api_key_env: SHARED_KEY\nmodels:\n  main:\n    provider: default\n    model: m\nremote:\n  mode: sync\n  url: https://zone.example\n  api_key_env: SHARED_KEY\n"
	for name, text := range map[string]string{"config.yaml": yaml, ".env": "SHARED_KEY=provider-secret\n"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env, err := config.SaveRemote(home, config.RemoteInput{Mode: "sync", URL: "https://zone.example", APIKeyEnv: "SHARED_KEY", SetKey: true, APIKey: config.NewSecret("zone-secret")})
	if err != nil || env != config.DefaultRemoteAPIKeyEnv {
		t.Fatalf("SaveRemote = %q, %v, want the key in %s", env, err, config.DefaultRemoteAPIKeyEnv)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithDotEnvPath(filepath.Join(home, ".env")),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers["default"].APIKey.Value(); got != "provider-secret" {
		t.Errorf("the provider's key is now %q", got)
	}
	if got := cfg.Remote.APIKey.Value(); got != "zone-secret" {
		t.Errorf("the memory key is %q", got)
	}
}

// A key that an MCP server reads, too, is not taken away with the provider or the server.
func TestAnMCPServerCountsAsAUserOfAKey(t *testing.T) {
	t.Parallel()
	cfg := config.Config{MCP: config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"wiki": {URL: "https://wiki.example/mcp", APIKeyEnv: "WIKI_KEY"}, "files": {Command: "files", EnvKeys: []string{"FILES_KEY"}},
	}}}
	for env, want := range map[string]string{"WIKI_KEY": "MCP server wiki", "FILES_KEY": "MCP server files", "OTHER": ""} {
		if got := config.KeyEnvUser(cfg, env, "x"); got != want {
			t.Errorf("KeyEnvUser(%q) = %q, want %q", env, got, want)
		}
		if got := config.RemoteKeyEnvUser(cfg, env); got != want {
			t.Errorf("RemoteKeyEnvUser(%q) = %q, want %q", env, got, want)
		}
	}
}
