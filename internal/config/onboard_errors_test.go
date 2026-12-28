package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestNeedsOnboardingWithAnUndefinedProvider(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), ".kode")
	cfg := config.DefaultConfig()
	cfg.Models.Main.Provider = "work"
	if !config.NeedsOnboarding(home, cfg) {
		t.Fatal("a config whose main provider is not defined still needs onboarding")
	}
	cfg.Providers["work"] = config.ProviderConfig{BaseURL: "https://work.example/v1", APIKey: config.NewSecret("sk-work")}
	if config.NeedsOnboarding(home, cfg) {
		t.Fatal("a defined provider with a key does not need onboarding")
	}
}

func TestSaveOnboardingRefusesWhatItCannotSave(t *testing.T) {
	t.Parallel()

	valid := config.OnboardingInput{BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1"}
	with := func(edit func(*config.OnboardingInput)) config.OnboardingInput {
		in := valid
		edit(&in)
		return in
	}
	for _, tc := range []struct {
		name string
		in   config.OnboardingInput
		want string
	}{
		{"no base URL", with(func(in *config.OnboardingInput) { in.BaseURL = "  " }), "base_url is required"},
		{"no model", with(func(in *config.OnboardingInput) { in.Model = "  " }), "model is required"},
		{"env name starting with a digit", with(func(in *config.OnboardingInput) { in.APIKeyEnv = "9BAD" }), "invalid api_key_env"},
		{"env name with a dash", with(func(in *config.OnboardingInput) { in.APIKeyEnv = "KODE-KEY" }), "invalid api_key_env"},
		{"sign-in with an API key", with(func(in *config.OnboardingInput) {
			in.SignIn = config.SignInChatGPT
			in.APIKey = config.NewSecret("sk-both")
		}), "takes no API key"},
		{"remote with an unknown mode", with(func(in *config.OnboardingInput) {
			in.Remote = &config.RemoteInput{Mode: "cloud"}
		}), "remote.mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := privateTempDir(t)
			if _, err := config.SaveOnboarding(home, tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("SaveOnboarding err = %v, want %q", err, tc.want)
			}
			if entries, _ := os.ReadDir(home); len(entries) != 0 {
				t.Fatalf("a refused input still wrote %v", entries)
			}
		})
	}

	t.Run("no home directory", func(t *testing.T) {
		t.Parallel()
		if _, err := config.SaveOnboarding("  ", valid); err == nil || !strings.Contains(err.Error(), "home directory is required") {
			t.Fatalf("SaveOnboarding err = %v, want the missing home to be reported", err)
		}
	})
}

func TestSaveOnboardingReportsHomeAndConfigProblems(t *testing.T) {
	t.Parallel()

	in := config.OnboardingInput{BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1"}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (home string)
		want  string
	}{
		{"home is a file", func(t *testing.T) (home string) {
			home = filepath.Join(t.TempDir(), "kode")
			if err := os.WriteFile(home, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return home
		}, "is not a directory"},
		{"home below a file", func(t *testing.T) (home string) {
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(file, "kode")
		}, "not a directory"},
		{"home cannot be created", func(t *testing.T) (home string) {
			parent := t.TempDir()
			if err := os.Chmod(parent, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
			return filepath.Join(parent, "kode")
		}, "permission denied"},
		{"home cannot hold the lock file", func(t *testing.T) (home string) {
			home = privateTempDir(t)
			if err := os.Chmod(home, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
			return home
		}, "lock"},
		{"config.yaml is a dangling symlink", func(t *testing.T) (home string) {
			home = privateTempDir(t)
			if err := os.Symlink(filepath.Join(home, "missing.yaml"), filepath.Join(home, "config.yaml")); err != nil {
				t.Fatal(err)
			}
			return home
		}, "resolve"},
		{"config.yaml is a directory", func(t *testing.T) (home string) {
			home = privateTempDir(t)
			if err := os.Mkdir(filepath.Join(home, "config.yaml"), 0o700); err != nil {
				t.Fatal(err)
			}
			return home
		}, "not a regular file"},
		{"config.yaml has a field kode does not know", func(t *testing.T) (home string) {
			return homeWithConfig(t, "bogus_field: 1\n")
		}, "bogus_field"},
		{"config.yaml holds a provider kode refuses", func(t *testing.T) (home string) {
			return homeWithConfig(t, "providers:\n  default:\n    base_url: \"https://api.openai.com/v1\"\n  broken:\n    base_url: \"http://example.com/v1\"\n")
		}, "must use https"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := tc.setup(t)
			_, err := config.SaveOnboarding(home, in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("SaveOnboarding err = %v, want %q", err, tc.want)
			}
			if _, statErr := os.Stat(filepath.Join(home, ".env")); statErr == nil {
				t.Fatal(".env was written although the config was refused")
			}
		})
	}
}

// homeWithConfig makes a 0700 home holding config.yaml with src.
func homeWithConfig(t *testing.T, src string) string {
	t.Helper()
	home := privateTempDir(t)
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// A section may be a YAML alias of another one. The wizard gives it its own entries and
// leaves the other as it was.
func TestSaveOnboardingWritesASectionGivenAsAYAMLAlias(t *testing.T) {
	t.Parallel()

	in := config.OnboardingInput{BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", FastModel: "gpt-4.1-mini", ContextWindow: 128000}
	withRemote := in
	withRemote.Remote = &config.RemoteInput{Mode: "local"}
	for _, tc := range []struct {
		name string
		src  string
		in   config.OnboardingInput
	}{
		{"providers", "permissions: &empty {}\nproviders: *empty\n", in},
		{"providers.default", "providers:\n  second: &p\n    base_url: \"https://api.openai.com/v1\"\n    api_key_env: \"KODE_API_KEY\"\n  default: *p\n", in},
		{"models", "providers: &empty {}\nmodels: *empty\n", in},
		{"models.main", "models:\n  strong: &s\n    provider: \"default\"\n    model: \"o3\"\n    context_window: 200000\n  main: *s\n", in},
		{"models.fast", "models:\n  main: &m\n    provider: \"default\"\n    model: \"gpt-4.1\"\n    context_window: 128000\n  fast: *m\n", in},
		{"remote", "ui: &e {}\nremote: *e\n", withRemote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := homeWithConfig(t, tc.src)
			if _, err := config.SaveOnboarding(home, tc.in); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
			if err != nil {
				t.Fatal(err)
			}
			if m := cfg.Models; m.Main.Model != "gpt-4.1" || m.Fast.Model != "gpt-4.1-mini" || strings.Contains(tc.src, "strong") && m.Strong.Model != "o3" {
				t.Errorf("saved %+v", m)
			}
		})
	}
}

func TestSaveOnboardingSavesTheChatGPTPlanWithoutAKeyVariable(t *testing.T) {
	t.Parallel()

	home := homeWithConfig(t, "providers:\n  default:\n    base_url: \"https://api.openai.com/v1\"\n    api_key_env: \"KODE_API_KEY\"\n")
	if _, err := config.SaveOnboarding(home, config.OnboardingInput{
		BaseURL:       config.OpenAIBaseURL,
		Protocol:      config.ProtocolResponses,
		SignIn:        config.SignInChatGPT,
		Model:         "gpt-4.1",
		ContextWindow: 128000,
		CacheMode:     "none",
		APIKeyEnv:     "KODE_API_KEY",
	}); err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "sign_in: "+config.SignInChatGPT) || strings.Contains(string(raw), "api_key_env") {
		t.Fatalf("config.yaml = \n%s, want sign_in and no api_key_env", raw)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatal(err)
	}
	prov := cfg.Providers["default"]
	if prov.SignIn != config.SignInChatGPT || prov.Protocol != config.ProtocolResponses || prov.APIKeyEnv != "" {
		t.Fatalf("provider = %+v, want the ChatGPT plan with no key variable", prov)
	}
}

func TestSaveOnboardingClearsAFastModelForTheOldHost(t *testing.T) {
	t.Parallel()

	home := homeWithConfig(t, `providers:
  default:
    base_url: "https://api.openai.com/v1"
    api_key_env: "KODE_API_KEY"
models:
  main:
    provider: "default"
    model: "gpt-4.1"
    context_window: 128000
  fast:
    provider: "default"
    model: "gpt-4.1-mini"
    context_window: 128000
    pricing:
      input_per_1m: 0.4
    reasoning_effort: "low"
`)
	notes, err := config.SaveOnboarding(home, config.OnboardingInput{
		BaseURL:       "https://openrouter.ai/api/v1",
		Model:         "anthropic/claude-sonnet-4",
		ContextWindow: 200000,
		CacheMode:     "ephemeral_blocks",
	})
	if err != nil {
		t.Fatalf("SaveOnboarding: %v", err)
	}
	if len(notes) != 0 {
		t.Errorf("notes = %q, want none: the fast model was cleared, not left stale", notes)
	}
	raw, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"gpt-4.1-mini", "input_per_1m", "reasoning_effort"} {
		if strings.Contains(string(raw), gone) {
			t.Errorf("config.yaml still holds %q after the host changed:\n%s", gone, raw)
		}
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Models.Main.Model != "anthropic/claude-sonnet-4" {
		t.Errorf("main model = %q", cfg.Models.Main.Model)
	}
	if cfg.Models.Fast.Model != "" {
		t.Errorf("fast model = %q, want it cleared so main serves", cfg.Models.Fast.Model)
	}
}

func TestSaveOnboardingDisconnectingRemoteManagesItsKey(t *testing.T) {
	t.Parallel()

	local := config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1",
		Model:   "gpt-4.1",
		Remote:  &config.RemoteInput{Mode: "local", SetKey: true},
	}
	t.Run("key in the variable the file named is removed", func(t *testing.T) {
		t.Parallel()
		home := homeWithConfig(t, `providers:
  default:
    base_url: "https://api.openai.com/v1"
    api_key_env: "KODE_API_KEY"
remote:
  mode: sync
  url: "https://zone.example"
  api_key_env: "ZONE_KEY"
`)
		envPath := filepath.Join(home, ".env")
		if err := os.WriteFile(envPath, []byte("ZONE_KEY=zone-secret\nOTHER=keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.SaveOnboarding(home, local); err != nil {
			t.Fatalf("SaveOnboarding: %v", err)
		}
		env, err := os.ReadFile(envPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(env), "ZONE_KEY") || !strings.Contains(string(env), "OTHER=keep") {
			t.Fatalf(".env = %q, want only the remote key removed", env)
		}
	})

	t.Run("key in the default variable is removed when the file named none", func(t *testing.T) {
		t.Parallel()
		home := homeWithConfig(t, `providers:
  default:
    base_url: "https://api.openai.com/v1"
    api_key_env: "KODE_API_KEY"
remote:
  mode: sync
  url: "https://zone.example"
  api_key_env: ""
`)
		envPath := filepath.Join(home, ".env")
		if err := os.WriteFile(envPath, []byte("KODE_REMOTE_API_KEY=zone-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.SaveOnboarding(home, local); err != nil {
			t.Fatalf("SaveOnboarding: %v", err)
		}
		env, err := os.ReadFile(envPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(env), "KODE_REMOTE_API_KEY") {
			t.Fatalf(".env = %q, want the default remote key removed", env)
		}
	})

	t.Run("a variable a provider still uses is kept", func(t *testing.T) {
		t.Parallel()
		home := homeWithConfig(t, `providers:
  default:
    base_url: "https://api.openai.com/v1"
    api_key_env: "ZONE_KEY"
remote:
  mode: sync
  url: "https://zone.example"
  api_key_env: "ZONE_KEY"
`)
		envPath := filepath.Join(home, ".env")
		const old = "ZONE_KEY=shared-secret\n"
		if err := os.WriteFile(envPath, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.SaveOnboarding(home, local); err != nil {
			t.Fatalf("SaveOnboarding: %v", err)
		}
		env, err := os.ReadFile(envPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(env) != old {
			t.Fatalf(".env = %q, want the provider's key left in place", env)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Remote.Mode != "local" {
			t.Errorf("remote.mode = %q, want local", cfg.Remote.Mode)
		}
	})
}

func TestSaveOnboardingReportsARemoteKeyWriteFailure(t *testing.T) {
	t.Parallel()

	home := privateTempDir(t)
	if err := os.Mkdir(filepath.Join(home, ".env"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := config.SaveOnboarding(home, config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1",
		Model:   "gpt-4.1",
		Remote: &config.RemoteInput{
			Mode: "sync", URL: "https://zone.example", APIKeyEnv: "ZONE_KEY",
			SetKey: true, APIKey: config.NewSecret("rk-zone-1"),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "write") {
		t.Fatalf("SaveOnboarding err = %v, want the .env write to fail", err)
	}
	if _, statErr := os.Stat(filepath.Join(home, "config.yaml")); statErr == nil {
		t.Fatal("config.yaml was written although .env failed")
	}
}

func TestSaveOnboardingRejectsAnUnusableDotEnvSymlink(t *testing.T) {
	t.Parallel()

	t.Run("symlink to a missing file", func(t *testing.T) {
		t.Parallel()
		home := privateTempDir(t)
		if err := os.Symlink(filepath.Join(home, "missing.env"), filepath.Join(home, ".env")); err != nil {
			t.Fatal(err)
		}
		_, err := config.SaveOnboarding(home, config.OnboardingInput{
			BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", APIKey: config.NewSecret("sk-1"),
		})
		if err == nil || !strings.Contains(err.Error(), "resolve") {
			t.Fatalf("SaveOnboarding err = %v, want the dangling .env to be reported", err)
		}
		if _, statErr := os.Stat(filepath.Join(home, "config.yaml")); statErr == nil {
			t.Fatal("config.yaml was written although .env could not be written")
		}
	})

	t.Run("symlink into a directory kode cannot write", func(t *testing.T) {
		t.Parallel()
		dir := privateTempDir(t)
		home := filepath.Join(dir, "home")
		locked := filepath.Join(dir, "locked")
		for _, d := range []string{home, locked} {
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		target := filepath.Join(locked, "kode.env")
		const old = "OTHER=1\n"
		if err := os.WriteFile(target, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		if err := os.Symlink(target, filepath.Join(home, ".env")); err != nil {
			t.Fatal(err)
		}
		_, err := config.SaveOnboarding(home, config.OnboardingInput{
			BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", APIKey: config.NewSecret("sk-1"),
		})
		if err == nil || !strings.Contains(err.Error(), "write") {
			t.Fatalf("SaveOnboarding err = %v, want the .env write to fail", err)
		}
		if raw, _ := os.ReadFile(target); string(raw) != old {
			t.Fatalf(".env target = %q, want it unchanged", raw)
		}
		if _, statErr := os.Stat(filepath.Join(home, "config.yaml")); statErr == nil {
			t.Fatal("config.yaml was written although .env could not be written")
		}
	})
}

func TestSaveOnboardingRemovesCreatedDotEnvWhenConfigWriteFails(t *testing.T) {
	t.Parallel()

	dir := privateTempDir(t)
	home := filepath.Join(dir, "home")
	locked := filepath.Join(dir, "locked")
	for _, d := range []string{home, locked} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(locked, "kode.yaml")
	if err := os.WriteFile(target, []byte("log:\n  level: warn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	_, err := config.SaveOnboarding(home, config.OnboardingInput{
		BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", APIKey: config.NewSecret("sk-new"),
	})
	if err == nil {
		t.Fatal("SaveOnboarding succeeded with config.yaml unwritable")
	}
	if _, statErr := os.Stat(filepath.Join(home, ".env")); !os.IsNotExist(statErr) {
		t.Fatalf(".env was left behind after the config write failed: %v", statErr)
	}
}

func TestAtomicWriteFileReportsRenameAndDirectorySyncFailures(t *testing.T) {
	t.Parallel()

	t.Run("target is a directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "taken")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := config.AtomicWriteFile(target, []byte("x"), 0o600); err == nil {
			t.Fatal("AtomicWriteFile replaced a directory")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "taken" {
			t.Fatalf("temp files left behind: %v", entries)
		}
	})

	t.Run("directory cannot be opened to sync it", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		if err := os.Mkdir(sub, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
		if err := config.AtomicWriteFile(filepath.Join(sub, "f"), []byte("x"), 0o600); err == nil {
			t.Fatal("AtomicWriteFile reported success although it could not sync the directory")
		}
	})
}
