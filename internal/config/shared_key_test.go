package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func homeWith(t *testing.T, yaml, env string) (home string, load func() config.Config) {
	t.Helper()
	home = t.TempDir()
	for name, text := range map[string]string{"config.yaml": yaml, ".env": env} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home, func() config.Config {
		cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithDotEnvPath(filepath.Join(home, ".env")),
			config.WithEnvLookup(func(string) (string, bool) { return "", false }))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
}

// The key of the memory server takes a variable of its own when others read the usual ones.
func TestTheKeyOfTheMemoryServerReplacesNoOther(t *testing.T) {
	t.Parallel()
	home, load := homeWith(t, "providers:\n  default:\n    base_url: https://llm.example/v1\n    api_key_env: KODE_REMOTE_API_KEY\n  second:\n    base_url: https://two.example/v1\n    api_key_env: KODE_REMOTE_API_KEY_2\nmodels:\n  main:\n    provider: default\n    model: m\n",
		"KODE_REMOTE_API_KEY=key-of-the-first\nKODE_REMOTE_API_KEY_2=key-of-the-second\n")
	for range 2 { // connecting anew stays with the same one
		env, err := config.SaveRemote(home, config.RemoteInput{Mode: "sync", URL: "https://zone.example", SetKey: true, APIKey: config.NewSecret("key-of-the-server")})
		cfg := load()
		if err != nil || env != "KODE_REMOTE_API_KEY_3" || cfg.Remote.APIKey.Value() != "key-of-the-server" {
			t.Errorf("the key went to %s: %v", env, err)
		}
		if cfg.Providers["default"].APIKey.Value() != "key-of-the-first" || cfg.Providers["second"].APIKey.Value() != "key-of-the-second" {
			t.Error("a provider has lost its key")
		}
	}
}

// A key that an MCP server reads as ${VAR} stays when the provider that shares it goes.
func TestAKeyThatAnMCPServerNamesStays(t *testing.T) {
	t.Parallel()
	for name, server := range map[string]string{
		"env":      "      command: x\n      env:\n        TOKEN: ${SHARED_KEY}\n",
		"headers":  "      url: https://mcp.example/mcp\n      headers:\n        Authorization: Bearer ${SHARED_KEY}\n",
		"env_keys": "      command: x\n      env_keys: [SHARED_KEY]\n",
		"":         "      command: x\n",
	} {
		home, load := homeWith(t, "providers:\n  default:\n    base_url: https://llm.example/v1\n    api_key_env: KODE_API_KEY\n  second:\n    base_url: https://two.example/v1\n    api_key_env: SHARED_KEY\nmodels:\n  main:\n    provider: default\n    model: m\nmcp:\n  servers:\n    tool:\n"+server,
			"KODE_API_KEY=key-of-the-first\nSHARED_KEY=key-of-both\n")
		if user := config.KeyEnvUser(load(), "SHARED_KEY", "second"); (user == "MCP server tool") != (name != "") {
			t.Errorf("%s: the key is also used by %q", name, user)
		}
		if _, _, err := config.RemoveProvider(home, "second", true); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(home, ".env"))
		if err != nil || strings.Contains(string(raw), "key-of-both") != (name != "") {
			t.Errorf("%s: the key is still there: %v, %v", name, strings.Contains(string(raw), "key-of-both"), err)
		}
	}
}
