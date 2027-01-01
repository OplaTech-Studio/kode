package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// loadWith loads a user config and a project config given as YAML; empty
// text leaves the file out.
func loadWith(t *testing.T, global, project string) (config.Config, error) {
	t.Helper()
	dir := t.TempDir()
	paths := map[string]string{"config.yaml": global, ".kode.yaml": project}
	for name, body := range paths {
		if body == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return config.Load(
		config.WithGlobalConfigPath(filepath.Join(dir, "config.yaml")),
		config.WithProjectConfigPath(filepath.Join(dir, ".kode.yaml")),
		config.WithDotEnvPath(filepath.Join(dir, "no.env")),
		config.WithEnvLookup(func(string) (string, bool) { return "", false }),
	)
}

func TestToolPacks(t *testing.T) {
	t.Parallel()
	found := []string{"browser", "terminal", "debug", "desktop"}

	for _, tc := range []struct {
		name, global, project string
		want                  []string
		deferred              []string
		off                   []string // by the project
		notice                string   // part of the one expected notice
	}{
		{name: "the model finds the others by default", want: []string{"web", "artifacts"}, deferred: found},
		{name: "the user's list replaces the default", global: "tools:\n  packs: [browser]\n", want: []string{"browser"}, deferred: []string{"terminal", "debug", "desktop"}},
		{name: "an empty list leaves core", global: "tools:\n  packs: []\n", want: []string{}, deferred: found},
		{name: "nothing is deferred", global: "tools:\n  deferred: []\n", want: []string{"web", "artifacts"}, deferred: []string{}},
		{name: "core may be named", global: "tools:\n  packs: [core, debug]\n", want: []string{"core", "debug"}, deferred: []string{"browser", "terminal", "desktop"}},
		{name: "a project leaves packs out", global: "tools:\n  packs: [web, browser, debug]\n", project: "tools:\n  packs: [core, debug]\n", want: []string{"debug"}, off: []string{"web", "browser", "terminal", "desktop"}},
		{name: "a project can leave every pack out", project: "tools:\n  packs: []\n", want: []string{}, off: []string{"web", "artifacts", "browser", "terminal", "debug", "desktop"}},
		{name: "a project without the setting changes nothing", project: "tools: {}\n", want: []string{"web", "artifacts"}, deferred: found},
		{name: "a project cannot turn a pack on", global: "tools:\n  deferred: []\n", project: "tools:\n  packs: [web, browser]\n", want: []string{"web"}, off: []string{"artifacts"}, notice: `ignored tools.packs "browser"`},
		{name: "a project's unknown pack is ignored", project: "tools:\n  packs: [web, everything]\n", want: []string{"web"}, off: []string{"artifacts", "browser", "terminal", "debug", "desktop"}, notice: `ignored tools.packs "everything"`},
		{name: "deferred packs", global: "tools:\n  packs: [web]\n  deferred: [mcp, browser]\n", want: []string{"web"}, deferred: []string{"mcp", "browser"}},
		{name: "a project leaves a deferred pack out, not the user's servers", global: "tools:\n  packs: [web]\n  deferred: [mcp, browser, debug]\n", project: "tools:\n  packs: [debug]\n", want: []string{}, deferred: []string{"mcp", "debug"}, off: []string{"web", "browser"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := loadWith(t, tc.global, tc.project)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.Tools.Packs, tc.want) {
				t.Errorf("packs = %v, want %v", cfg.Tools.Packs, tc.want)
			}
			if !slices.Equal(cfg.Tools.Deferred, tc.deferred) {
				t.Errorf("deferred = %v, want %v", cfg.Tools.Deferred, tc.deferred)
			}
			if !slices.Equal(cfg.Tools.ProjectOff, tc.off) {
				t.Errorf("turned off by the project = %v, want %v", cfg.Tools.ProjectOff, tc.off)
			}
			switch {
			case tc.notice == "" && len(cfg.Notices) > 0:
				t.Errorf("unexpected notices %q", cfg.Notices)
			case tc.notice != "" && (len(cfg.Notices) != 1 || !strings.Contains(cfg.Notices[0], tc.notice)):
				t.Errorf("notices %q, want one with %q", cfg.Notices, tc.notice)
			}
		})
	}
}

func TestToolPacksRejectsUnknownNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, global, project, want string }{
		{"a typo in the user's config", "tools:\n  packs: [brwser]\n", "", `tools.packs[0] is "brwser"`},
		{"mcp is not a pack to turn on", "tools:\n  packs: [mcp]\n", "", `tools.packs[0] is "mcp"`},
		{"core cannot be deferred", "tools:\n  deferred: [core]\n", "", `tools.deferred[0] is "core"`},
		{"a project cannot defer", "", "tools:\n  deferred: [mcp]\n", "tools.packs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := loadWith(t, tc.global, tc.project); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %s", err, tc.want)
			}
		})
	}
}
