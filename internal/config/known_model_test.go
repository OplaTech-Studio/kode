package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func loadConfigText(t *testing.T, user, project string) config.Config {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"config.yaml": user, ".kode.yaml": project} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(dir, "config.yaml")), config.WithProjectConfigPath(filepath.Join(dir, ".kode.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestTheWindowOfTheMainModelIsTheOneItHas(t *testing.T) {
	t.Parallel()
	const deepseek = "providers:\n  default:\n    base_url: https://api.deepseek.com\n    protocol: deepseek\nmodels:\n  main:\n    model: deepseek-flash\n"
	for user, want := range map[string]int{
		deepseek: 1_000_000, deepseek + "    context_window: 64000\n": 64_000, "models:\n  main:\n    model: something-new\n": 128_000, "": 128_000,
	} {
		if got := loadConfigText(t, user, "").Models.Main.ContextWindow; got != want {
			t.Errorf("window %d, want %d for\n%s", got, want, user)
		}
	}
}

// A repository that names the model which the user has already changes nothing.
func TestAProjectThatNamesTheUsersModelInOtherLettersChangesNothing(t *testing.T) {
	t.Parallel()
	const user = "models:\n  main:\n    model: gpt-4.1\n    context_window: 200000\n    vision: true\n  choices:\n    - model: gpt-4.1\n      context_window: 100000\n"
	if m := loadConfigText(t, user, "models:\n  main:\n    model: GPT-4.1\n").Models.Main; m.ContextWindow != 200_000 || !m.Vision {
		t.Errorf("the main model is %+v", m)
	}
}

// Comments alone are an empty file.
func TestSetupWritesIntoAnEmptyDocument(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"---\n# nothing set here yet\n", "# nothing\n", "---\n", ""} {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.SaveOnboarding(home, config.OnboardingInput{
			BaseURL: "https://api.openai.com/v1", Model: "gpt-4.1", FastModel: "gpt-4.1-mini", ContextWindow: 128000, CacheMode: "none", APIKeyEnv: "KODE_API_KEY", APIKey: config.NewSecret("sk-test-1"),
		}); err != nil {
			t.Errorf("%q: %v", text, err)
		}
	}
}
