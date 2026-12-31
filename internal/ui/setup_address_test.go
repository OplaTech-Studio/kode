package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// An address may have a password in it, which is no business of who looks at the screen.
func TestSetupShowsNoPasswordOfAnAddress(t *testing.T) {
	r := newFullscreenRig(t, 100, 30)
	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{"default": {BaseURL: "https://me:hunter2@llm.example/v1", APIKeyEnv: "KODE_API_KEY", APIKey: config.NewSecret("sk-1")}}
	cfg.Remote.URL, cfg.Remote.Mode = "https://me:hunter2@zone.example", "sync"
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.p.RunOnboarding(r.ctx, cfg, OnboardingOptions{})
	}()
	seen := 0
	look := func() {
		t.Helper()
		screen := strings.Join(r.waitScreen(t, "anything", func([]string) bool { return true }), "\n")
		if strings.Contains(screen, "hunter2") {
			t.Errorf("the password is on the screen:\n%s", screen)
		}
		if strings.Contains(screen, "llm.example/v1") || strings.Contains(screen, "zone.example") {
			seen++
		}
	}
	for _, step := range []struct{ question, keys string }{
		{"Choose a provider", "custom\r"}, {"Base URL [", "\r"}, {"API key for", "\r"}, {"Main model", "m\r"}, {"Memory Zone URL", "\r"},
	} {
		r.waitScreen(t, step.question, func(rows []string) bool { return strings.Contains(strings.Join(rows, "\n"), step.question) })
		look()
		r.typeKeys(t, step.keys)
	}
	time.Sleep(200 * time.Millisecond)
	look()
	if seen < 3 {
		t.Errorf("the address was on the screen %d times, so this shows little", seen)
	}
	r.typeKeys(t, "\x1b\x1b\x1b")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

func TestAShownAddress(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://me:pw@a.example/v1": "https://a.example/v1", "https://a.example/v1?x=1": "https://a.example/v1?x=1", "gpt-4.1": "gpt-4.1", "me@home": "me@home", "": "",
		"https://me:p w@a.example": "https://a.example",
	} {
		if got := shownAddress(in); got != want {
			t.Errorf("%q is shown as %q, want %q", in, got, want)
		}
	}
}
