package config_test

import (
	"os"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestTerminalExportedHelpersReadTheEnvironment(t *testing.T) {
	clear := func(names ...string) {
		t.Helper()
		for _, name := range names {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	clear("KODE_HYPERLINKS", "KODE_IMAGES", "TMUX", "TERM_PROGRAM", "TERM", "WT_SESSION", "VTE_VERSION", "VISUAL", "EDITOR")

	t.Setenv("TERM_PROGRAM", "ghostty")
	if !config.TerminalHyperlinks() {
		t.Error("TerminalHyperlinks in ghostty = false, want true")
	}
	if got := config.TerminalImages(); got != "kitty" {
		t.Errorf("TerminalImages in ghostty = %q, want kitty", got)
	}
	if got := config.ConfiguredEditor(); got != nil {
		t.Errorf("ConfiguredEditor with nothing set = %v, want nil", got)
	}
	if got := config.TerminalEditor(); !slices.Equal(got, []string{"vi"}) {
		t.Errorf("TerminalEditor fallback = %v, want vi", got)
	}

	t.Setenv("KODE_HYPERLINKS", "0")
	if config.TerminalHyperlinks() {
		t.Error("KODE_HYPERLINKS=0 was ignored")
	}
	t.Setenv("KODE_IMAGES", "iterm2")
	if got := config.TerminalImages(); got != "iterm2" {
		t.Errorf("KODE_IMAGES=iterm2 = %q, want iterm2", got)
	}
	t.Setenv("VISUAL", "code -w")
	if got := config.ConfiguredEditor(); !slices.Equal(got, []string{"code", "-w"}) {
		t.Errorf("ConfiguredEditor = %v, want code -w", got)
	}
	if got := config.TerminalEditor(); !slices.Equal(got, []string{"code", "-w"}) {
		t.Errorf("TerminalEditor = %v, want code -w", got)
	}
}
