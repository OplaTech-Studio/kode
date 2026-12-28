package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

const modelsSrc = `# my settings

providers:
  default:
    base_url: "https://api.example.com/v1" # gateway

models:
  main:
    provider: "default"
    model: "m1" # daily driver
    context_window: 200000
  # what /model offers
  choices:
    - provider: "default"
      model: "m2" # long context
      context_window: 1000000

log:
  level: warn
`

func writeConfig(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadModels(t *testing.T, path string) config.ModelsConfig {
	t.Helper()
	cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(noEnv))
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	return cfg.Models
}

func mustContain(t *testing.T, raw []byte, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(string(raw), want) {
			t.Errorf("saved config lost %q:\n%s", want, raw)
		}
	}
}

func TestSaveModelChoiceAppendsAndKeepsComments(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, modelsSrc)
	spec := config.ModelSpec{
		Provider: "default", Model: "deepseek/r1", ContextWindow: 163840,
		Pricing: config.ModelPricing{InputPer1M: 0.5, OutputPer1M: 2.15, LongPrompt: &config.LongPromptPricing{
			AboveTokens: 100_000, ModelPricing: config.ModelPricing{InputPer1M: 1, CachedPer1M: 0.1, OutputPer1M: 4.3},
		}},
		Efforts: []string{"low", "high"}, Vision: true,
	}
	if saved, err := config.SaveModelChoice(path, spec); err != nil || !saved {
		t.Fatalf("SaveModelChoice = %v, %v", saved, err)
	}
	raw, _ := os.ReadFile(path)
	mustContain(t, raw,
		"# my settings\n\nproviders:", "# gateway", "# daily driver", "# what /model offers", "# long context",
		"\n\nmodels:", "\n\nlog:",
		"model: deepseek/r1", "pricing: {input_per_1m: 0.5, output_per_1m: 2.15, long_prompt: {input_per_1m: 1.0, cached_per_1m: 0.1, output_per_1m: 4.3, above_tokens: 100000}}", "efforts: [low, high]", "vision: true")
	got, ok := loadModels(t, path).FindChoice("DeepSeek/R1")
	if !ok || got.ContextWindow != 163840 || got.Pricing.OutputPer1M != 2.15 || !got.Vision || len(got.Efforts) != 2 ||
		got.Pricing.LongPrompt == nil || *got.Pricing.LongPrompt != *spec.Pricing.LongPrompt {
		t.Fatalf("reloaded choice = %+v, %v", got, ok)
	}

	// Saving the same model again updates its entry instead of listing it twice.
	spec.ContextWindow, spec.Pricing, spec.Vision = 128000, config.ModelPricing{}, false
	if _, err := config.SaveModelChoice(path, spec); err != nil {
		t.Fatal(err)
	}
	models := loadModels(t, path)
	if got, _ := models.FindChoice("deepseek/r1"); len(models.Choices) != 2 || got.ContextWindow != 128000 || got.Pricing != (config.ModelPricing{}) || got.Vision {
		t.Fatalf("updated choices = %+v", models.Choices)
	}
}

func TestRemoveModelChoice(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, modelsSrc)
	if saved, err := config.RemoveModelChoice(path, config.ModelSpec{Model: "M2"}); err != nil || !saved {
		t.Fatalf("RemoveModelChoice = %v, %v", saved, err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "m2") {
		t.Errorf("m2 still listed:\n%s", raw)
	}
	mustContain(t, raw, "# daily driver", "\n\nlog:")
	if _, err := config.RemoveModelChoice(path, config.ModelSpec{Model: "m2"}); err == nil {
		t.Error("removing a model that is not listed succeeded")
	}
}

func TestSaveFallbacks(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, modelsSrc)
	extra := config.ModelSpec{Provider: "default", Model: "extra", ContextWindow: 5000}
	if saved, err := config.SaveFallbacks(path, []string{"extra", "m2"}, extra); err != nil || !saved {
		t.Fatalf("SaveFallbacks = %v, %v", saved, err)
	}
	models := loadModels(t, path)
	if _, listed := models.FindChoice("extra"); !listed || !slices.Equal(models.Main.Fallbacks, []string{"extra", "m2"}) {
		t.Errorf("models = %+v", models)
	}
	// One that is taken off the list is no fallback either: the file would not load.
	if _, err := config.RemoveModelChoice(path, config.ModelSpec{Model: "EXTRA"}); err != nil {
		t.Fatal(err)
	}
	if got := loadModels(t, path).Main.Fallbacks; !slices.Equal(got, []string{"m2"}) {
		t.Errorf("fallbacks = %v", got)
	}
	if _, err := config.SaveFallbacks(path, nil, config.ModelSpec{Model: "m2"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "fallbacks") {
		t.Errorf("an empty list stays:\n%s", raw)
	}
	mustContain(t, raw, "# daily driver", "\n\nlog:")
}

func TestSaveTierModel(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, modelsSrc)
	spec := config.ModelSpec{Model: "m2", ContextWindow: 1000000, ReasoningEffort: "low", Efforts: []string{"low"}, Vision: true}
	for _, tier := range []string{"strong", "fast"} {
		if saved, err := config.SaveTierModel(path, tier, spec); err != nil || !saved {
			t.Fatalf("SaveTierModel %s = %v, %v", tier, saved, err)
		}
	}
	strong, fast := loadModels(t, path).Strong, loadModels(t, path).Fast
	if strong.Model != "m2" || strong.Provider != "default" || !strong.Vision || len(strong.Efforts) != 1 {
		t.Errorf("strong = %+v", strong)
	}
	if fast.Model != "m2" || fast.Provider != "default" || fast.ContextWindow != 1000000 || fast.ReasoningEffort != "low" || fast.Vision || fast.Efforts != nil {
		t.Fatalf("fast = %+v", fast)
	}
}

func TestSaveMainModelKeepsThePreviousMainSelectable(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, modelsSrc)
	spec := config.ModelSpec{
		Provider: "default", Model: "m2", ContextWindow: 1000000,
		Pricing: config.ModelPricing{InputPer1M: 1, CachedPer1M: 0.1, CacheWritePer1M: 1.25, OutputPer1M: 4}, ReasoningEffort: "high",
		Efforts: []string{"low", "high"},
	}
	if saved, err := config.SaveMainModel(path, spec); err != nil || !saved {
		t.Fatalf("SaveMainModel = %v, %v", saved, err)
	}
	models := loadModels(t, path)
	main := models.Main
	if main.Model != "m2" || main.ContextWindow != 1000000 || main.Pricing.CachedPer1M != 0.1 || main.Pricing.CacheWritePer1M != 1.25 || main.ReasoningEffort != "high" {
		t.Fatalf("main = %+v", main)
	}
	prev, ok := models.FindChoice("m1")
	if !ok || prev.ContextWindow != 200000 || len(models.Choices) != 2 {
		t.Fatalf("previous main not kept in choices: %+v", models.Choices)
	}
	raw, _ := os.ReadFile(path)
	mustContain(t, raw, "# daily driver", "# my settings")

	// Back to m1, which is now a choice: it is not listed twice.
	if _, err := config.SaveMainModel(path, prev); err != nil {
		t.Fatal(err)
	}
	if models := loadModels(t, path); models.Main.Model != "m1" || len(models.Choices) != 2 || models.Main.Pricing != (config.ModelPricing{}) {
		t.Fatalf("after switching back: %+v", models)
	}
}

func TestModelEditsGuardTheFile(t *testing.T) {
	t.Parallel()

	t.Run("a missing file is not created", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "config.yaml")
		if saved, err := config.SaveModelChoice(missing, config.ModelSpec{Model: "m", ContextWindow: 1000}); saved || err != nil {
			t.Fatalf("SaveModelChoice on a missing file = %v, %v", saved, err)
		}
		if _, err := os.Stat(missing); err == nil {
			t.Error("the config file was created")
		}
	})
	t.Run("a result kode would not load is not written", func(t *testing.T) {
		t.Parallel()
		path := writeConfig(t, modelsSrc)
		for name, spec := range map[string]config.ModelSpec{
			"unknown provider":  {Provider: "nope", Model: "m3", ContextWindow: 1000},
			"no context window": {Model: "m3"},
		} {
			if _, err := config.SaveModelChoice(path, spec); err == nil {
				t.Errorf("%s: saved", name)
			}
		}
		if raw, _ := os.ReadFile(path); string(raw) != modelsSrc {
			t.Errorf("file changed:\n%s", raw)
		}
	})
	t.Run("names with spaces or controls are refused", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"", "a b", "evil\x1b[2J", "rtl\u202e", strings.Repeat("x", 257)} {
			if err := config.CheckModelName(name); err == nil {
				t.Errorf("CheckModelName(%q) = nil", name)
			}
		}
		if err := config.CheckModelName("openrouter/anthropic/claude-sonnet-4.5:beta"); err != nil {
			t.Error(err)
		}
	})
	t.Run("symlinked config stays a symlink", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		target := filepath.Join(dir, "dotfiles", "kode.yaml")
		if err := os.Mkdir(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(modelsSrc), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o640); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "config.yaml")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if saved, err := config.SaveModelChoice(link, config.ModelSpec{Model: "m3", ContextWindow: 8000}); err != nil || !saved {
			t.Fatalf("SaveModelChoice = %v, %v", saved, err)
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("config.yaml is no longer a symlink: %v, %v", fi, err)
		}
		if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o640 {
			t.Errorf("target mode = %v, %v; want 0640", fi, err)
		}
		raw, _ := os.ReadFile(target)
		mustContain(t, raw, "model: m3", "# daily driver")
	})
}

func TestProjectMayPickAnAddedModelOnly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(modelsSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, ".kode.yaml")
	if err := os.WriteFile(project, []byte("models:\n  main:\n    model: m3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	load := func() config.Config {
		cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithProjectConfigPath(project), config.WithEnvLookup(noEnv))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if cfg := load(); cfg.Models.Main.Model != "m1" || len(cfg.Notices) != 1 {
		t.Fatalf("unlisted project model: main %q, notices %q", cfg.Models.Main.Model, cfg.Notices)
	}
	if _, err := config.SaveModelChoice(path, config.ModelSpec{Model: "m3", ContextWindow: 64000}); err != nil {
		t.Fatal(err)
	}
	if cfg := load(); cfg.Models.Main.Model != "m3" || cfg.Models.Main.ContextWindow != 64000 || len(cfg.Notices) != 0 {
		t.Fatalf("added project model: main %+v, notices %q", cfg.Models.Main, cfg.Notices)
	}
}

// Two roles that share one entry through a YAML alias are two models once one of them
// is changed.
func TestSavingOneModelLeavesItsAliasAlone(t *testing.T) {
	t.Parallel()
	for name, fast := range map[string]string{"alias": "*m", "merged": "{<<: *m, model: small}"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.yaml")
			text := "models:\n  main: &m {model: big, context_window: 1000} # daily\n  fast: " + fast + "\n"
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			load := func() config.ModelsConfig {
				cfg, err := config.Load(config.WithGlobalConfigPath(path), config.WithEnvLookup(func(string) (string, bool) { return "", false }))
				if err != nil {
					t.Fatal(err)
				}
				return cfg.Models
			}
			before := load().Fast
			if _, err := config.SaveMainModel(path, config.ModelSpec{Model: "new", ContextWindow: 2000}); err != nil {
				t.Fatal(err)
			}
			if got := load(); got.Main.Model != "new" || got.Fast.Model != before.Model || got.Fast.ContextWindow != before.ContextWindow {
				t.Errorf("main %+v, fast %+v; fast was %+v", got.Main, got.Fast, before)
			}
			if _, err := config.SaveTierModel(path, "fast", config.ModelSpec{Model: "quick", ContextWindow: 3000}); err != nil {
				t.Fatal(err)
			}
			if got := load(); got.Main.Model != "new" || got.Fast.Model != "quick" {
				t.Errorf("main %+v, fast %+v", got.Main, got.Fast)
			}
			if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), "# daily") || strings.Contains(string(raw), "!!") {
				t.Errorf("%v, saved as\n%s", err, raw)
			}
		})
	}
}
