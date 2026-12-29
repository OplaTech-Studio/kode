package ui_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func waitForOutput(t *testing.T, buf *lockedBuffer, substr string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(stripANSI(buf.String()), substr) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output:\n%s", substr, stripANSI(buf.String()))
}

// waitForCount waits until substr shows n times in the output.
func waitForCount(t *testing.T, buf *lockedBuffer, substr string, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Count(stripANSI(buf.String()), substr) >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d x %q in output:\n%s", n, substr, stripANSI(buf.String()))
}

func TestReadSecretLineMasksInputHandlesBackspacePasteAndEsc(t *testing.T) {
	t.Parallel()

	t.Run("typed and pasted secret is never echoed", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		// Type "sk-ab", Backspace removes 'b', bracketed paste "CD99", Enter submits.
		input := "sk-ab\x7f\x1b[200~CD99\x1b[201~\r"
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader(input),
			Out:      &out,
			Styles:   ui.NewStyles(true),
			Terminal: mdFakeTTY{cols: 90},
		})

		got, cancelled, err := ed.ReadSecretLine(context.Background(), "API key: ")
		if err != nil {
			t.Fatalf("ReadSecretLine: %v", err)
		}
		if cancelled {
			t.Fatalf("expected submitted secret, got cancelled")
		}
		if got != "sk-aCD99" {
			t.Fatalf("secret = %q, want %q", got, "sk-aCD99")
		}
		rendered := stripANSI(out.String())
		if strings.Contains(rendered, "sk-a") || strings.Contains(rendered, "CD99") {
			t.Fatalf("terminal output leaked raw secret characters:\n%s", rendered)
		}
		if !strings.Contains(rendered, "••••••••") {
			t.Fatalf("expected masked dots in output, got:\n%s", rendered)
		}
	})

	t.Run("ctrl-u clears line and esc cancels", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("secret\x15\x1b"),
			Out:      &out,
			Styles:   ui.NewStyles(true),
			Terminal: mdFakeTTY{cols: 90},
		})
		got, cancelled, err := ed.ReadSecretLine(context.Background(), "API key: ")
		if err != nil {
			t.Fatalf("ReadSecretLine: %v", err)
		}
		if !cancelled || got != "" {
			t.Fatalf("got (%q, %v), want (\"\", true)", got, cancelled)
		}
		if strings.Contains(stripANSI(out.String()), "secret") {
			t.Fatalf("output leaked raw secret on cancel")
		}
	})

	t.Run("ctrl-c returns ErrInputInterrupted", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("abc\x03"),
			Out:      &out,
			Styles:   ui.NewStyles(true),
			Terminal: mdFakeTTY{cols: 90},
		})
		_, cancelled, err := ed.ReadSecretLine(context.Background(), "API key: ")
		if !errors.Is(err, ui.ErrInputInterrupted) {
			t.Fatalf("err = %v, want ErrInputInterrupted", err)
		}
		if !cancelled {
			t.Fatalf("expected cancelled=true on Ctrl+C")
		}
	})
}

// wizard runs RunOnboarding on a fake terminal; the test types into in and
// reads out, then calls wait for the result.
type wizard struct {
	seen   int // how much of the output send has waited for
	in     *io.PipeWriter
	out    *lockedBuffer
	done   chan struct{}
	cancel context.CancelFunc
	res    ui.OnboardingResult
	err    error
}

func startWizard(t *testing.T, current config.Config, opts ui.OnboardingOptions) *wizard {
	t.Helper()
	return startWizardAt(t, 90, current, opts)
}

func startWizardAt(t *testing.T, cols int, current config.Config, opts ui.OnboardingOptions) *wizard {
	t.Helper()
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	w := &wizard{in: pw, out: &lockedBuffer{}, done: make(chan struct{}), cancel: cancel}
	ed := ui.NewEditor(ui.EditorOptions{In: pr, Out: w.out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: cols}})
	p := ui.NewPrompter(ui.PrompterOptions{Editor: ed, Out: w.out, Styles: ui.NewStyles(true)})
	go func() {
		defer close(w.done)
		w.res, w.err = p.RunOnboarding(ctx, current, opts)
	}()
	t.Cleanup(func() { cancel(); _ = pw.Close() })
	return w
}

// send types keys when waitFor shows, below what the last one waited for.
func (w *wizard) send(t *testing.T, waitFor, keys string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if at := strings.Index(stripANSI(w.out.String())[w.seen:], waitFor); at >= 0 {
			w.seen += at + len(waitFor)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q in output:\n%s", waitFor, stripANSI(w.out.String()))
		}
	}
	if _, err := io.WriteString(w.in, keys); err != nil {
		t.Fatalf("type %q: %v", keys, err)
	}
}

func (w *wizard) wait(t *testing.T) ui.OnboardingResult {
	t.Helper()
	res, err := w.waitErr(t)
	if err != nil {
		t.Fatalf("RunOnboarding: %v", err)
	}
	return res
}

// waitErr is wait for a test that expects RunOnboarding to fail.
func (w *wizard) waitErr(t *testing.T) (ui.OnboardingResult, error) {
	t.Helper()
	select {
	case <-w.done:
	case <-time.After(30 * time.Second):
		_ = w.in.Close()
		t.Fatalf("wizard did not finish; output:\n%s", stripANSI(w.out.String()))
	}
	return w.res, w.err
}

func TestRunOnboardingPresetsCustomAndOllama(t *testing.T) {
	t.Parallel()

	t.Run("OpenAI preset with default model and masked API key", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{HomeLabel: "/tmp/khome"})
		w.send(t, "Custom base URL", "\r") // OpenAI
		w.send(t, "API key for api.openai.com", "sk-live-secret-12345\r")
		w.send(t, "Main model", "\r") // default gpt-4.1
		w.send(t, "Memory Zone URL", "\r")
		res := w.wait(t)

		if res.Cancelled {
			t.Fatalf("expected completed onboarding, got cancelled")
		}
		if res.Input.BaseURL != "https://api.openai.com/v1" || res.Input.Model != "gpt-4.1" || res.Input.FastModel != "gpt-4.1-mini" {
			t.Errorf("Input = %+v", res.Input)
		}
		if res.Input.APIKey.Value() != "sk-live-secret-12345" {
			t.Errorf("APIKey = %q, want sk-live-secret-12345", res.Input.APIKey.Value())
		}
		out := stripANSI(w.out.String())
		if strings.Contains(out, "sk-live-secret-12345") {
			t.Fatalf("onboarding output leaked raw API key")
		}
		if !strings.Contains(out, "saved to /tmp/khome/.env") || strings.Contains(out, "~/.kode") {
			t.Errorf("key prompt should name the real kode home:\n%s", out)
		}
	})

	t.Run("Ollama local skips API key step", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Ollama (local)", "ollama\r")
		w.send(t, "Main model", "qwen2.5-coder:32b\r")
		w.send(t, "Memory Zone URL", "\r")
		res := w.wait(t)

		if res.Cancelled || !config.IsLoopbackURL(res.Input.BaseURL) || res.Input.Model != "qwen2.5-coder:32b" {
			t.Fatalf("result = %+v", res)
		}
		if !res.Input.APIKey.IsEmpty() {
			t.Errorf("expected empty APIKey for Ollama, got non-empty")
		}
		if strings.Contains(stripANSI(w.out.String()), "API key for") {
			t.Errorf("Ollama onboarding should skip API key prompt:\n%s", stripANSI(w.out.String()))
		}
	})

	t.Run("Custom provider prompts for Base URL, model, and API key", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "custom\r")
		w.send(t, "Base URL", "https://llm.corp.example/v1\r")
		w.send(t, "API key for llm.corp.example", "corp-secret-999\r")
		w.send(t, "Main model", "corp-coder-v1\r")
		w.send(t, "Memory Zone URL", "\r")
		res := w.wait(t)

		if res.Input.BaseURL != "https://llm.corp.example/v1" || res.Input.Model != "corp-coder-v1" || res.Input.APIKey.Value() != "corp-secret-999" {
			t.Errorf("Input = %+v (key %q)", res.Input, res.Input.APIKey.Value())
		}
		if res.Input.ContextWindow != 128000 || !strings.Contains(stripANSI(w.out.String()), "assuming a 128000-token context window for corp-coder-v1") {
			t.Errorf("a typed model should get a stated context window; got %d:\n%s", res.Input.ContextWindow, stripANSI(w.out.String()))
		}
	})

	t.Run("Esc cancels onboarding cleanly", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "\x1b")
		if res := w.wait(t); !res.Cancelled {
			t.Fatalf("expected Cancelled=true")
		}
	})
}

func TestRunOnboardingTypedURLFollowsTheURLRule(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, typed, wantErr string
	}{
		{"plain http to another host", "http://evil.example/v1", "must use https"},
		{"scheme only", "http://", "not an absolute URL"},
		{"not a URL", "my provider", "not an absolute URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
			w.send(t, "Custom base URL", "custom\r")
			w.send(t, "Base URL [", tc.typed+"\r")
			// The rejected text is offered again as the default.
			w.send(t, "Base URL ["+tc.typed+"]", "\r")
			waitForCount(t, w.out, tc.wantErr, 2)
			w.send(t, "Base URL", "\x15llm.corp.example/v1\r") // completed
			w.send(t, "API key", "sk-corp-1\r")
			w.send(t, "Main model", "corp\r")
			w.send(t, "Memory Zone URL", "\r")
			res := w.wait(t)
			if res.Input.BaseURL != "https://llm.corp.example/v1" {
				t.Fatalf("BaseURL = %q, want the corrected https URL", res.Input.BaseURL)
			}
		})
	}
}

// Setup and /provider offer the same providers. Those that speak a protocol of
// their own are saved with it, and the model comes from what they list.
func TestRunOnboardingOffersEveryPreset(t *testing.T) {
	t.Parallel()
	listed := func(_ context.Context, p config.ProviderConfig) ([]llm.ModelInfo, error) {
		if p.SignIn == "" && p.APIKey.Value() != "sk-typed" && !config.IsLoopbackURL(p.BaseURL) {
			return nil, errors.New("asked without the typed key")
		}
		return []llm.ModelInfo{{ID: "first-model"}, {ID: "second-model", ContextWindow: 400000}}, nil
	}
	for _, preset := range ui.ProviderPresets() {
		t.Run(preset.Label, func(t *testing.T) {
			t.Parallel()
			signedIn := false
			w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{
				CheckKey: func(_ context.Context, p config.ProviderConfig) ui.KeyCheck {
					if p.Protocol != cmp.Or(preset.Protocol, config.ProtocolOpenAI) || p.BaseURL != preset.BaseURL {
						t.Errorf("the key is checked with %+v", p)
					}
					return ui.KeyCheck{}
				},
				ListModels: listed,
				SignIn:     func(context.Context) error { signedIn = true; return nil },
			})
			w.send(t, "Custom base URL", preset.Label+"\r")
			if preset.SignIn == "" && !config.IsLoopbackURL(preset.BaseURL) {
				w.send(t, "API key for", "sk-typed\r")
			}
			w.send(t, "Choose the main model", "second\r")
			w.send(t, "Memory Zone URL", "\r")
			in := w.wait(t).Input
			if in.BaseURL != preset.BaseURL || in.Protocol != cmp.Or(preset.Protocol, config.ProtocolOpenAI) || in.SignIn != preset.SignIn || signedIn != (preset.SignIn != "") {
				t.Errorf("provider = %+v, signed in %v", in, signedIn)
			}
			if in.Model != "second-model" || in.ContextWindow != 400000 || in.FastModel != "" {
				t.Errorf("model = %q, %d tokens, fast %q", in.Model, in.ContextWindow, in.FastModel)
			}
		})
	}

	t.Run("no plan without a way to sign in", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "\x1b")
		w.wait(t)
		if strings.Contains(stripANSI(w.out.String()), "ChatGPT plan") {
			t.Error("the plan is offered")
		}
	})

	t.Run("a model that is not listed", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{ListModels: listed})
		w.send(t, "Custom base URL", "ollama\r")
		w.send(t, "Choose the main model", "type a\r")
		w.send(t, "Main model", "\x15my-own\r")
		w.send(t, "Memory Zone URL", "\r")
		if in := w.wait(t).Input; in.Model != "my-own" || in.ContextWindow != 32768 {
			t.Errorf("model = %q, %d tokens", in.Model, in.ContextWindow)
		}
	})
}

func TestRunOnboardingKeepsTheKeyOnlyForTheSameHost(t *testing.T) {
	t.Parallel()

	current := config.DefaultConfig()
	prov := current.Providers["default"]
	prov.APIKey = config.NewSecret("sk-openai-current")
	current.Providers["default"] = prov

	t.Run("same host offers to keep the key", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, current, ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "enter to keep the current key", "\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL", "\r")
		if res := w.wait(t); !res.Input.APIKey.IsEmpty() {
			t.Fatalf("APIKey = %q, want empty (keep the current key)", res.Input.APIKey.Value())
		}
	})

	t.Run("Vertex AI signs in with a file, not a key", func(t *testing.T) {
		t.Parallel()
		vertex := config.DefaultConfig()
		vertex.Providers = map[string]config.ProviderConfig{"default": {Protocol: config.ProtocolVertex, BaseURL: "https://aiplatform.googleapis.com"}}
		w := startWizard(t, vertex, ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "custom\r")
		w.send(t, "Base URL", "\r")
		w.send(t, "Main model", "gemini-4-pro\r")
		w.send(t, "Memory Zone URL", "\r")
		if res := w.wait(t); !res.Input.APIKey.IsEmpty() || res.Input.Model != "gemini-4-pro" {
			t.Fatalf("saved %+v", res.Input)
		}
	})

	t.Run("another host needs a new key", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, current, ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "openrouter\r")
		w.send(t, "API key for openrouter.ai", "\r")
		w.send(t, "API key is required", "sk-or-new\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL", "\r")
		res := w.wait(t)
		if res.Input.APIKey.Value() != "sk-or-new" {
			t.Fatalf("APIKey = %q, want the new key", res.Input.APIKey.Value())
		}
		if out := stripANSI(w.out.String()); strings.Contains(out, "keep the current key") {
			t.Fatalf("offered to send the api.openai.com key to openrouter.ai:\n%s", out)
		}
	})
}

func TestRunOnboardingRejectedKeyCanBeRetypedOrKept(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var checked []string
	check := func(_ context.Context, p config.ProviderConfig) ui.KeyCheck {
		mu.Lock()
		defer mu.Unlock()
		key := p.APIKey
		checked = append(checked, p.BaseURL+" "+key.Value())
		if key.Value() == "sk-good" {
			return ui.KeyCheck{}
		}
		if key.Value() == "sk-offline" {
			return ui.KeyCheck{Detail: "no such host"}
		}
		return ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}
	}

	t.Run("retype", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{CheckKey: check})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "sk-bad\r")
		w.send(t, "api.openai.com rejected this key (HTTP 401)", "sk-good\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL", "\r")
		if res := w.wait(t); res.Input.APIKey.Value() != "sk-good" {
			t.Fatalf("APIKey = %q, want sk-good", res.Input.APIKey.Value())
		}
	})

	t.Run("keep the rejected key", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{CheckKey: check})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "sk-bad\r")
		w.send(t, "enter to keep the rejected key", "\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL", "\r")
		if res := w.wait(t); res.Input.APIKey.Value() != "sk-bad" {
			t.Fatalf("APIKey = %q, want the kept sk-bad", res.Input.APIKey.Value())
		}
	})

	t.Run("an unreachable provider only warns", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{CheckKey: check})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "sk-offline\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL", "\r")
		res := w.wait(t)
		if res.Input.APIKey.Value() != "sk-offline" || !strings.Contains(stripANSI(w.out.String()), "could not check the key: no such host") {
			t.Fatalf("APIKey = %q; output:\n%s", res.Input.APIKey.Value(), stripANSI(w.out.String()))
		}
	})

	t.Run("a key .env cannot hold is refused before any check", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{CheckKey: check})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", `sk-"x"`+"\r")
		w.send(t, "check what was pasted", "sk-good\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL", "\r")
		if res := w.wait(t); res.Input.APIKey.Value() != "sk-good" {
			t.Fatalf("APIKey = %q, want sk-good", res.Input.APIKey.Value())
		}
		mu.Lock()
		defer mu.Unlock()
		for _, c := range checked {
			if strings.Contains(c, `"`) {
				t.Fatalf("a refused key was sent for checking: %q", c)
			}
		}
	})
}

func TestRunOnboardingShortensTheKeyHintOnNarrowTerminals(t *testing.T) {
	t.Parallel()

	w := startWizardAt(t, 52, config.DefaultConfig(), ui.OnboardingOptions{HomeLabel: "/Users/someone/.config/kode-home"})
	w.send(t, "Custom base URL", "\r")
	w.send(t, "API key for api.openai.com (KODE_API_KEY):", "sk-narrow-1\r")
	w.send(t, "Main model", "\r")
	w.send(t, "Memory Zone URL", "\r")
	if res := w.wait(t); res.Input.APIKey.Value() != "sk-narrow-1" {
		t.Fatalf("APIKey = %q", res.Input.APIKey.Value())
	}
	if out := stripANSI(w.out.String()); strings.Contains(out, "saved to") {
		t.Errorf("the long hint was used at 52 columns:\n%s", out)
	}
}

func TestRunOnboardingOptionalMemoryZone(t *testing.T) {
	t.Parallel()

	t.Run("https Memory Zone checks key with retry and never echoes secret", func(t *testing.T) {
		t.Parallel()
		checkRemote := func(_ context.Context, _ string, key config.Secret) ui.KeyCheck {
			if key.Value() == "rk-good-secret" {
				return ui.KeyCheck{}
			}
			return ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}
		}
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{CheckRemote: checkRemote})
		w.send(t, "Custom base URL", "ollama\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL (optional, enter to skip)", "http://insecure.example\r")
		w.send(t, "must use https", "https://zone.example\r")
		w.send(t, "Memory Zone API key for zone.example", "rk-wrong\r")
		w.send(t, "zone.example rejected this key (HTTP 401)", "rk-good-secret\r")
		res := w.wait(t)

		if res.Cancelled || res.Input.Remote == nil {
			t.Fatalf("result = %+v", res)
		}
		if res.Input.Remote.Mode != "sync" || res.Input.Remote.URL != "https://zone.example" ||
			!res.Input.Remote.SetKey || res.Input.Remote.APIKey.Value() != "rk-good-secret" {
			t.Fatalf("Remote = %+v (key %q)", res.Input.Remote, res.Input.Remote.APIKey.Value())
		}
		out := stripANSI(w.out.String())
		if strings.Contains(out, "rk-good-secret") || strings.Contains(out, "rk-wrong") {
			t.Fatalf("onboarding leaked Memory Zone API key to terminal")
		}
	})

	t.Run("loopback Memory Zone allows empty key", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "ollama\r")
		w.send(t, "Main model", "\r")
		w.send(t, "Memory Zone URL (optional, enter to skip)", "http://127.0.0.1:8080\r")
		w.send(t, "enter for no key", "\r")
		res := w.wait(t)

		if res.Cancelled || res.Input.Remote == nil || res.Input.Remote.Mode != "sync" ||
			res.Input.Remote.URL != "http://127.0.0.1:8080" || !res.Input.Remote.APIKey.IsEmpty() {
			t.Fatalf("Remote = %+v", res.Input.Remote)
		}
	})

	t.Run("existing sync can be kept with enter or disabled with off", func(t *testing.T) {
		t.Parallel()
		cur := config.DefaultConfig()
		cur.Remote.Mode = "sync"
		cur.Remote.URL = "https://zone.example"
		cur.Remote.APIKey = config.NewSecret("rk-existing")

		wKeep := startWizard(t, cur, ui.OnboardingOptions{})
		wKeep.send(t, "Custom base URL", "ollama\r")
		wKeep.send(t, "Main model", "\r")
		wKeep.send(t, "[https://zone.example] (enter to keep, 'off' to disable)", "\r")
		if res := wKeep.wait(t); res.Input.Remote != nil {
			t.Fatalf("expected Remote == nil when keeping existing, got %+v", res.Input.Remote)
		}

		wOff := startWizard(t, cur, ui.OnboardingOptions{})
		wOff.send(t, "Custom base URL", "ollama\r")
		wOff.send(t, "Main model", "\r")
		wOff.send(t, "[https://zone.example] (enter to keep, 'off' to disable)", "off\r")
		if res := wOff.wait(t); res.Input.Remote == nil || res.Input.Remote.Mode != "local" {
			t.Fatalf("expected Remote.Mode == local when typing off, got %+v", res.Input.Remote)
		}
	})
}
