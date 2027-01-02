package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestToggleFallback(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, modelsSrc)
	extra := config.ModelSpec{Provider: "default", Model: "extra", ContextWindow: 5000}
	if names, saved, err := config.ToggleFallback(path, extra, true); err != nil || !saved || !slices.Equal(names, []string{"extra"}) {
		t.Fatalf("ToggleFallback(extra) = %v, %v, %v", names, saved, err)
	}
	if names, saved, err := config.ToggleFallback(path, config.ModelSpec{Model: "m2"}, true); err != nil || !saved || !slices.Equal(names, []string{"extra", "m2"}) {
		t.Fatalf("ToggleFallback(m2) = %v, %v, %v", names, saved, err)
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
	if names, saved, err := config.ToggleFallback(path, config.ModelSpec{Model: "m2"}, false); err != nil || !saved || len(names) != 0 {
		t.Fatalf("ToggleFallback(remove m2) = %v, %v, %v", names, saved, err)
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

// A price with several steps and one by the hour come back as they were written. What kode knows of
// DeepSeek's own models is not written down, as kode keeps that up to date.
func TestAPriceWithStepsAndHoursIsKept(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("models:\n  main: {model: m, context_window: 1000}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rates := func(times float64) config.ModelPricing {
		return config.ModelPricing{InputPer1M: times, CachedPer1M: times / 10, OutputPer1M: 2 * times}
	}
	steps, hours := rates(1), rates(1)
	steps.LongPrompt = &config.LongPromptPricing{AboveTokens: 32000, ModelPricing: rates(2)}
	steps.LongPrompt.LongPrompt = &config.LongPromptPricing{AboveTokens: 128000, ModelPricing: rates(4)}
	hours.Peak = &config.PeakPricing{Hours: [][2]int{{1, 4}, {6, 10}}, ModelPricing: rates(2)}
	known, _ := config.DeepSeekModel("deepseek-flash")
	for name, p := range map[string]config.ModelPricing{"steps": steps, "hours": hours, "deepseek-flash": known.Pricing} {
		if saved, err := config.SaveModelChoice(path, config.ModelSpec{Model: name, ContextWindow: 1000, Pricing: p}); err != nil || !saved {
			t.Fatal(saved, err)
		}
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]config.ModelPricing{}
	for _, c := range cfg.Models.Choices {
		got[c.Model] = c.Pricing
	}
	if !reflect.DeepEqual(got, map[string]config.ModelPricing{"steps": steps, "hours": hours, "deepseek-flash": {}}) {
		raw, _ := os.ReadFile(path)
		t.Errorf("it reads %+v from\n%s", got, raw)
	}
	for tokens, in := range map[int]float64{1000: 1, 32001: 2, 128001: 4} {
		if p := got["steps"].For(tokens, time.Time{}); p.InputPer1M != in {
			t.Errorf("%d tokens cost %v, want %v", tokens, p.InputPer1M, in)
		}
	}
	// Monday, January 4th: the third hour is one of work.
	if p := got["hours"].For(1, time.Date(2027, 1, 4, 3, 0, 0, 0, time.UTC)); p.InputPer1M != 2 {
		t.Errorf("in the hours of work it costs %v", p.InputPer1M)
	}
}

// A model that was added before its provider told of it learns what the config does not say. What
// the user has written stays.
func TestAModelIsCompletedWhereTheUserSaysNothing(t *testing.T) {
	t.Parallel()
	const before = `models:
  main: {model: main-one, context_window: 1000, pricing: {input_per_1m: 9.0, output_per_1m: 9.0}} # mine
  choices:
    - model: bare # old
      context_window: 2000
      reasoning_effort: high
    - model: blind
      context_window: 2000
      vision: false
      efforts: [low]
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	known := func(name string) config.ModelSpec {
		return config.ModelSpec{Model: name, ContextWindow: 64000, Vision: true, Efforts: []string{"low", "high"}, Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 2}}
	}
	for name, want := range map[string]config.ModelSpec{
		"bare":     {Model: "bare", ContextWindow: 2000, ReasoningEffort: "high", Vision: true, Efforts: []string{"low", "high"}, Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 2}},
		"blind":    {Model: "blind", ContextWindow: 2000, Efforts: []string{"low"}, Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 2}},
		"main-one": {Model: "main-one", ContextWindow: 1000, Vision: true, Efforts: []string{"low", "high"}, Pricing: config.ModelPricing{InputPer1M: 9, OutputPer1M: 9}},
		"unknown":  known("unknown"),
	} {
		for range 2 { // the second time there is nothing to add
			if got, err := config.CompleteModel(path, known(name)); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s is %+v, %v, want %+v", name, got, err, want)
			}
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "# mine") || !strings.Contains(string(raw), "# old") || !strings.Contains(string(raw), "vision: false") || strings.Contains(string(raw), "unknown") {
		t.Errorf("the config is %v\n%s", err, raw)
	}
}

func TestCompleteModelPreservesBuiltInPricing(t *testing.T) {
	t.Parallel()
	const before = `providers:
  default:
    base_url: "https://api.deepseek.com"
models:
  main:
    model: deepseek-flash
`
	path := writeConfig(t, before)
	known, ok := config.DeepSeekModel("deepseek-flash")
	if !ok {
		t.Fatal("DeepSeekModel(deepseek-flash) not found")
	}
	told := config.ModelSpec{
		Provider:      "default",
		Model:         "deepseek-flash",
		ContextWindow: known.ContextWindow,
		Pricing:       known.Pricing,
		Efforts:       known.Efforts,
		Vision:        known.Vision,
	}
	for range 2 {
		done, err := config.CompleteModel(path, told)
		if err != nil {
			t.Fatalf("CompleteModel: %v", err)
		}
		if !reflect.DeepEqual(done.Pricing, known.Pricing) {
			t.Fatalf("CompleteModel pricing = %+v, want %+v", done.Pricing, known.Pricing)
		}
		if !done.Vision || !slices.Equal(done.Efforts, known.Efforts) {
			t.Errorf("CompleteModel = %+v, want vision and built-in efforts", done)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "pricing") {
		t.Errorf("built-in pricing should stay out of config.yaml (%v):\n%s", err, raw)
	}
}

func TestCompleteModelKeepsReasoningEffortOutsideCatalog(t *testing.T) {
	t.Parallel()
	const before = `models:
  main:
    model: o3
    context_window: 200000
    reasoning_effort: xhigh
`
	path := writeConfig(t, before)
	told := config.ModelSpec{
		Provider:      "default",
		Model:         "o3",
		ContextWindow: 200000,
		Pricing:       config.ModelPricing{InputPer1M: 2, OutputPer1M: 8},
		Efforts:       []string{"low", "medium", "high", "max"},
		Vision:        true,
	}
	done, err := config.CompleteModel(path, told)
	if err != nil {
		t.Fatalf("CompleteModel: %v", err)
	}
	if done.ReasoningEffort != "xhigh" || len(done.Efforts) != 0 || done.Pricing.InputPer1M != 2 || !done.Vision {
		t.Errorf("done = %+v, want reasoning_effort xhigh, empty efforts, pricing and vision completed", done)
	}
}

func TestCompleteModelPrefersMainOverStrong(t *testing.T) {
	t.Parallel()
	const before = `models:
  main:
    model: m1
    context_window: 100000
    pricing: {input_per_1m: 9.0, output_per_1m: 9.0}
  strong:
    model: m1
    context_window: 100000
    pricing: {input_per_1m: 3.0, output_per_1m: 3.0}
`
	path := writeConfig(t, before)
	told := config.ModelSpec{
		Model:         "m1",
		ContextWindow: 100000,
		Pricing:       config.ModelPricing{InputPer1M: 1, OutputPer1M: 2},
		Vision:        true,
	}
	for range 12 {
		done, err := config.CompleteModel(path, told)
		if err != nil {
			t.Fatalf("CompleteModel: %v", err)
		}
		if done.Pricing.InputPer1M != 9 || !done.Vision {
			t.Fatalf("done = %+v, want main pricing 9 and vision true", done)
		}
	}
}

func TestConfigEditsValidateWithEnvForUnsetFields(t *testing.T) {
	t.Run("remote.url from sibling .env allows unrelated edits", func(t *testing.T) {
		t.Setenv("KODE_REMOTE_URL", "")
		_ = os.Unsetenv("KODE_REMOTE_URL")
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		const before = `providers:
  default:
    base_url: "https://api.example.com/v1"
models:
  main:
    model: "m1"
    context_window: 128000
remote:
  mode: "sync"
`
		if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("KODE_REMOTE_URL=https://zone.example\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if saved, err := config.SavePlainSetting(path, "ui.bell", "false"); !saved || err != nil {
			t.Fatalf("SavePlainSetting = %v, %v", saved, err)
		}
		cfg, err := config.Load(
			config.WithGlobalConfigPath(path),
			config.WithDotEnvPath(filepath.Join(dir, ".env")),
			config.WithEnvLookup(noEnv),
		)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.UI.Bell {
			t.Error("ui.bell was not saved")
		}
	})

	t.Run("models.main.model from process env allows edits", func(t *testing.T) {
		t.Setenv("KODE_MAIN_MODEL", "m1")
		const before = `providers:
  other:
    base_url: "https://api.example.com/v1"
models:
  main:
    provider: "other"
`
		path := writeConfig(t, before)
		if saved, err := config.SaveTUI(path, config.TUIClassic); !saved || err != nil {
			t.Fatalf("SaveTUI = %v, %v", saved, err)
		}
		cfg, err := config.Load(config.WithGlobalConfigPath(path))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.UI.TUI != config.TUIClassic {
			t.Errorf("ui.tui = %q, want %q", cfg.UI.TUI, config.TUIClassic)
		}
	})

	t.Run("env never masks an invalid value written in config.yaml", func(t *testing.T) {
		t.Setenv("KODE_REMOTE_URL", "https://zone.example")
		const before = `providers:
  default:
    base_url: "https://api.example.com/v1"
models:
  main:
    model: "m1"
    context_window: 128000
remote:
  mode: "sync"
  url: "http://not-https.example"
`
		path := writeConfig(t, before)
		if _, err := config.SavePlainSetting(path, "ui.bell", "false"); err == nil {
			t.Fatal("SavePlainSetting succeeded despite invalid remote.url in YAML")
		}
	})
}

func TestEditConfigRootWaitsForLockFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	unlock, err := config.LockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		saved bool
		err   error
	}
	done := make(chan result, 1)
	go func() {
		saved, err := config.SaveModelChoice(path, config.ModelSpec{Model: "m3", ContextWindow: 32000})
		done <- result{saved, err}
	}()
	select {
	case res := <-done:
		unlock()
		t.Fatalf("SaveModelChoice returned before LockFile was released: saved=%v err=%v", res.saved, res.err)
	case <-time.After(60 * time.Millisecond):
	}
	if err := os.WriteFile(path, []byte(modelsSrc), 0o600); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	res := <-done
	if !res.saved || res.err != nil {
		t.Fatalf("SaveModelChoice = %v, %v, want true, nil", res.saved, res.err)
	}
	if _, ok := loadModels(t, path).FindChoice("m3"); !ok {
		t.Fatal("m3 was not saved after waiting on LockFile")
	}
}

func TestEditConfigRootSerializesSharedSymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dotfilesDir := filepath.Join(base, "dotfiles")
	if err := os.MkdirAll(dotfilesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dotfilesDir, "kode.yaml")
	if err := os.WriteFile(target, []byte(modelsSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	links := make([]string, 2)
	for i := range links {
		home := filepath.Join(base, fmt.Sprintf("home%d", i))
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		links[i] = filepath.Join(home, "config.yaml")
		if err := os.Symlink(target, links[i]); err != nil {
			t.Fatal(err)
		}
	}
	const n = 10
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := config.SaveModelChoice(links[i%2], config.ModelSpec{
				Model:         fmt.Sprintf("m-shared-%d", i),
				ContextWindow: 32000,
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("SaveModelChoice: %v", err)
	}
	models := loadModels(t, target)
	for i := range n {
		name := fmt.Sprintf("m-shared-%d", i)
		if _, ok := models.FindChoice(name); !ok {
			t.Errorf("lost concurrent choice %s; got %d choices", name, len(models.Choices))
		}
	}
	entries, err := os.ReadDir(dotfilesDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			t.Errorf("unexpected lock file left in dotfiles dir: %s", e.Name())
		}
	}
}
