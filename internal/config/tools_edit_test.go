package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

const plainConfig = `# mine
providers:
  p: {base_url: "https://api.example.com/v1", api_key_env: "P_KEY"}
models:
  main: {provider: p, model: m, context_window: 65536}
`

func writeHome(t *testing.T, text string) (home string, load func() config.Config) {
	t.Helper()
	home = t.TempDir()
	path := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return home, func() config.Config {
		t.Helper()
		cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithDotEnvPath(filepath.Join(home, ".env")),
			config.WithEnvLookup(func(string) (string, bool) { return "", false }))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
}

func TestSaveToolPack(t *testing.T) {
	home, load := writeHome(t, plainConfig+"tools:\n  packs: [web] # few\n  deferred: [debug]\n")
	path := filepath.Join(home, "config.yaml")
	for _, step := range []struct {
		pack            string
		on              bool
		packs, deferred []string
	}{
		{config.PackBrowser, true, []string{"web", "browser"}, []string{"debug"}},
		{config.PackBrowser, true, []string{"web", "browser"}, []string{"debug"}},
		{config.PackWeb, false, []string{"browser"}, []string{"debug"}},
		{config.PackDebug, false, []string{"browser"}, nil},
	} {
		if saved, err := config.SaveToolPack(path, step.pack, step.on); err != nil || !saved {
			t.Fatalf("%+v: %v, %v", step, saved, err)
		}
		if got := load().Tools; !slices.Equal(got.Packs, step.packs) || !slices.Equal(got.Deferred, step.deferred) {
			t.Errorf("%+v: %+v", step, got)
		}
	}
	if raw, _ := os.ReadFile(path); !strings.Contains(string(raw), "# mine") || !strings.Contains(string(raw), "# few") {
		t.Errorf("the comments are lost:\n%s", raw)
	}
	for _, pack := range []string{config.PackCore, "nope"} {
		if _, err := config.SaveToolPack(path, pack, true); err == nil {
			t.Errorf("%s was turned on", pack)
		}
	}

	// Without a tools section the packs of the default count.
	home, load = writeHome(t, plainConfig)
	if _, err := config.SaveToolPack(filepath.Join(home, "config.yaml"), config.PackBrowser, true); err != nil {
		t.Fatal(err)
	}
	if got := load().Tools.Packs; !slices.Equal(got, []string{"web", "artifacts", "browser"}) {
		t.Errorf("packs %q", got)
	}
}

func TestSaveWebSearch(t *testing.T) {
	home, load := writeHome(t, plainConfig+"web:\n  allow_private: true\n")
	if _, err := config.SaveWebSearch(home, "tavily", "", config.NewSecret("tvly-1")); err != nil {
		t.Fatal(err)
	}
	if got := load().Web; got.Search.Provider != "tavily" || got.Search.APIKey.Value() != "tvly-1" || !got.AllowPrivate {
		t.Errorf("%+v", got)
	}
	if _, err := config.SaveWebSearch(home, "searxng", "http://localhost:8888", config.Secret{}); err != nil {
		t.Fatal(err)
	}
	if got := load().Web.Search; got.Provider != "searxng" || got.URL != "http://localhost:8888" {
		t.Errorf("%+v", got)
	}
	for _, bad := range []struct{ provider, address, key string }{{"nope", "", "k"}, {"searxng", "", ""}, {"brave", "", "two words"}} {
		if _, err := config.SaveWebSearch(home, bad.provider, bad.address, config.NewSecret(bad.key)); err == nil {
			t.Errorf("%+v was saved", bad)
		}
	}
	if _, err := config.SaveWebSearch(home, "", "", config.Secret{}); err != nil {
		t.Fatal(err)
	}
	if got := load().Web; got.Search.Enabled() || !got.AllowPrivate {
		t.Errorf("%+v", got)
	}
}
