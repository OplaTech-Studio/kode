package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestDeepSeekIsRecognizedByItsAddress(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ provider, protocol, reasoning string }{
		"its address":      {"base_url: https://api.deepseek.com/v1", config.ProtocolDeepSeek, "always"},
		"its name":         {"protocol: deepseek", config.ProtocolDeepSeek, "always"},
		"another choice":   {"base_url: https://api.deepseek.com\n    protocol: openai", config.ProtocolOpenAI, "auto"},
		"behind a gateway": {"base_url: https://api.deepseek.com.example.com/v1", config.ProtocolOpenAI, "auto"},
	} {
		cfg, err := loadWith(t, "providers:\n  default:\n    "+tc.provider+"\nmodels:\n  main: {model: deepseek-flash, context_window: 5000}\n", "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p := cfg.Providers["default"]
		if p.Protocol != tc.protocol || p.SendReasoning != tc.reasoning {
			t.Errorf("%s: protocol %s, send_reasoning %s", name, p.Protocol, p.SendReasoning)
		}
		if known := cfg.Models.Main.Pricing.Peak != nil; known != (tc.protocol == config.ProtocolDeepSeek) || cfg.Models.Main.ContextWindow != 5000 {
			t.Errorf("%s: main = %+v", name, cfg.Models.Main)
		}
	}
	if cfg, err := loadWith(t, "providers:\n  default: {protocol: deepseek}\nmodels:\n  main: {model: DeepSeek-V4-Pro}\n  choices:\n    - {provider: default, model: deepseek-flash}\n", ""); err != nil ||
		cfg.Providers["default"].BaseURL != config.DeepSeekBaseURL || cfg.Models.Choices[0].ContextWindow != 1_000_000 || !slices.Equal(cfg.Models.Main.Efforts, []string{"none", "low", "high", "max"}) {
		t.Errorf("%+v, %v", cfg.Models, err)
	}
}

func TestPricesOfTheUserBeatThoseKodeKnows(t *testing.T) {
	t.Parallel()
	cfg, err := loadWith(t, "providers:\n  default: {protocol: deepseek}\nmodels:\n  main:\n    model: deepseek-flash\n    efforts: [low]\n    pricing: {input_per_1m: 9, output_per_1m: 9}\n", "")
	if m := cfg.Models.Main; err != nil || m.Pricing.Peak != nil || m.Pricing.InputPer1M != 9 || !slices.Equal(m.Efforts, []string{"low"}) {
		t.Errorf("%+v, %v", m, err)
	}
}

func TestDeepSeekCostsMoreAtPeakHours(t *testing.T) {
	t.Parallel()
	m, ok := config.DeepSeekModel("deepseek-flash")
	if !ok {
		t.Fatal("the model is not known")
	}
	for at, want := range map[string]float64{
		"2026-12-25T00:59:59Z":      0.15, // a Friday
		"2026-12-25T01:00:00Z":      0.30,
		"2026-12-25T03:59:59Z":      0.30,
		"2026-12-25T04:00:00Z":      0.15,
		"2026-12-25T06:00:00Z":      0.30,
		"2026-12-25T10:00:00Z":      0.15,
		"2026-12-25T09:30:00+07:00": 0.30, // 02:30 of UTC
		"2026-12-26T02:00:00Z":      0.15, // a Saturday
		"2026-12-28T00:30:00+07:00": 0.15, // still Sunday
	} {
		moment, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		if got := m.Pricing.For(1000, moment).InputPer1M; got != want {
			t.Errorf("%s: $%v, want $%v", at, got, want)
		}
	}
}

// What is written would be out of date with the next price list.
func TestKnownPricesStayOutOfTheConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("providers:\n  default: {protocol: deepseek}\nmodels:\n  main: {model: deepseek-flash}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, _ := config.DeepSeekModel("deepseek-v4-pro")
	if saved, err := config.SaveMainModel(path, config.ModelSpec{Model: "deepseek-v4-pro", ContextWindow: m.ContextWindow, Pricing: m.Pricing, Efforts: m.Efforts}); !saved || err != nil {
		t.Fatalf("%v, %v", saved, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "pricing") {
		t.Errorf("%v:\n%s", err, raw)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(path))
	if err != nil || cfg.Models.Main.Pricing.InputPer1M != 0.66 || cfg.Models.Main.Pricing.Peak == nil {
		t.Errorf("read back: %+v, %v", cfg.Models.Main, err)
	}
}

func TestSaveMainModelKeepsBuiltInContextWindowAndCompact(t *testing.T) {
	t.Parallel()

	t.Run("default provider keeps 1M window and efforts in choices", func(t *testing.T) {
		t.Parallel()
		path := writeConfig(t, "providers:\n  default:\n    base_url: https://api.deepseek.com\n  other:\n    base_url: https://api.example.com/v1\nmodels:\n  main:\n    model: deepseek-flash\n")
		if saved, err := config.SaveMainModel(path, config.ModelSpec{Provider: "other", Model: "m2", ContextWindow: 64000}); !saved || err != nil {
			t.Fatalf("SaveMainModel = %v, %v", saved, err)
		}
		got, ok := loadModels(t, path).FindChoice("deepseek-flash")
		if !ok {
			t.Fatal("deepseek-flash not preserved in models.choices")
		}
		if got.ContextWindow != 1_000_000 || !slices.Equal(got.Efforts, []string{"none", "low", "high", "max"}) || got.Pricing.Peak == nil {
			t.Errorf("preserved choice = %+v, want 1M window, built-in efforts and peak pricing", got)
		}
	})

	t.Run("named provider keeps 1M window in choices", func(t *testing.T) {
		t.Parallel()
		path := writeConfig(t, "providers:\n  default:\n    base_url: https://api.example.com/v1\n  ds:\n    base_url: https://api.deepseek.com\nmodels:\n  main:\n    provider: ds\n    model: deepseek-flash\n")
		if saved, err := config.SaveMainModel(path, config.ModelSpec{Provider: "default", Model: "m2", ContextWindow: 64000}); !saved || err != nil {
			t.Fatalf("SaveMainModel = %v, %v", saved, err)
		}
		got, ok := loadModels(t, path).FindChoice("deepseek-flash")
		if !ok {
			t.Fatal("deepseek-flash not preserved in models.choices")
		}
		if got.ContextWindow != 1_000_000 || !slices.Equal(got.Efforts, []string{"none", "low", "high", "max"}) || got.Pricing.Peak == nil {
			t.Errorf("preserved choice = %+v, want 1M window, built-in efforts and peak pricing", got)
		}
	})

	t.Run("models.compact receives built-in metadata", func(t *testing.T) {
		t.Parallel()
		cfg, err := loadWith(t, "providers:\n  default:\n    base_url: https://api.deepseek.com\nmodels:\n  main:\n    model: deepseek-v4-pro\n  compact:\n    model: deepseek-flash\n", "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.Models.Compact; got.ContextWindow != 1_000_000 || !slices.Equal(got.Efforts, []string{"none", "low", "high", "max"}) || got.Pricing.Peak == nil {
			t.Errorf("compact = %+v, want 1M window, built-in efforts and peak pricing", got)
		}
	})
}
