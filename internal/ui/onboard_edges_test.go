package ui_test

import (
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

// noRawTTY is a terminal that cannot be switched to raw mode.
type noRawTTY struct{ mdFakeTTY }

func (noRawTTY) MakeRaw() (func(), error) { return nil, errors.New("not a terminal") }

// failReader fails every read.
type failReader struct{ err error }

func (r failReader) Read([]byte) (int, error) { return 0, r.err }

// cancelWriter cancels a context as the first frame is written, so the next
// check the dialog makes sees it.
type cancelWriter struct {
	w      io.Writer
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelWriter) Write(p []byte) (int, error) {
	c.once.Do(c.cancel)
	return c.w.Write(p)
}

func TestReadSecretLineWithoutATerminal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		in            string
		readErr       error
		want          string
		wantCancelled bool
	}{
		{"line ending in a newline", "sk-line\r\n", nil, "sk-line", false},
		{"last line without a newline", "sk-tail", nil, "sk-tail", false},
		{"empty input", "", nil, "", true},
		{"read error", "", errors.New("boom"), "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var in io.Reader = strings.NewReader(tc.in)
			if tc.readErr != nil {
				in = failReader{tc.readErr}
			}
			var out lockedBuffer
			ed := ui.NewEditor(ui.EditorOptions{
				In: in, Out: &out, Styles: ui.NewStyles(true), Terminal: nonTTY{},
			})
			got, cancelled, err := ed.ReadSecretLine(context.Background(), func() string { return "API key: " })
			if cancelled != tc.wantCancelled || got != tc.want {
				t.Fatalf("ReadSecretLine = %q, %v, %v; want %q, cancelled %v", got, cancelled, err, tc.want, tc.wantCancelled)
			}
			if !errors.Is(err, tc.readErr) {
				t.Fatalf("err = %v, want %v", err, tc.readErr)
			}
			if !strings.Contains(stripANSI(out.String()), "API key: ") {
				t.Errorf("prompt was not printed without a terminal:\n%s", stripANSI(out.String()))
			}
		})
	}
}

func TestReadSecretLineRefusesCancelledContextAndBrokenTerminal(t *testing.T) {
	t.Parallel()

	t.Run("a cancelled context is refused before anything is shown", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader("sk-never\r"), Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90},
		})
		got, cancelled, err := ed.ReadSecretLine(ctx, func() string { return "API key: " })
		if !errors.Is(err, context.Canceled) || !cancelled || got != "" {
			t.Fatalf("ReadSecretLine = %q, %v, %v; want cancelled with context.Canceled", got, cancelled, err)
		}
		if out.String() != "" {
			t.Fatalf("the dialog wrote %q although its context had ended", out.String())
		}
	})

	t.Run("a terminal that cannot go raw is reported", func(t *testing.T) {
		t.Parallel()
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader("sk-1\r"), Out: &out, Styles: ui.NewStyles(true), Terminal: noRawTTY{mdFakeTTY{cols: 90}},
		})
		got, cancelled, err := ed.ReadSecretLine(context.Background(), func() string { return "API key: " })
		if err == nil || !strings.Contains(err.Error(), "enable raw terminal") || !cancelled || got != "" {
			t.Fatalf("ReadSecretLine = %q, %v, %v; want the raw mode error", got, cancelled, err)
		}
	})
}

func TestReadSecretLineStopsOnInputEndAndContext(t *testing.T) {
	t.Parallel()

	t.Run("end of input cancels", func(t *testing.T) {
		t.Parallel()
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader(""), Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90},
		})
		got, cancelled, err := ed.ReadSecretLine(context.Background(), func() string { return "API key: " })
		if err != nil || !cancelled || got != "" {
			t.Fatalf("ReadSecretLine = %q, %v, %v; want cancelled at end of input", got, cancelled, err)
		}
	})

	t.Run("cancelled while waiting for a key", func(t *testing.T) {
		t.Parallel()
		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close() })
		ctx, cancel := context.WithCancel(context.Background())
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{
			In: pr, Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90},
		})
		type answer struct {
			got       string
			cancelled bool
			err       error
		}
		done := make(chan answer, 1)
		go func() {
			got, cancelled, err := ed.ReadSecretLine(ctx, func() string { return "API key: " })
			done <- answer{got, cancelled, err}
		}()
		waitForOutput(t, &out, "API key: ")
		cancel()
		select {
		case res := <-done:
			if !errors.Is(res.err, context.Canceled) || !res.cancelled || res.got != "" {
				t.Fatalf("ReadSecretLine = %q, %v, %v; want cancelled with context.Canceled", res.got, res.cancelled, res.err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("ReadSecretLine did not return after its context was cancelled:\n%s", stripANSI(out.String()))
		}
	})

	t.Run("cancelled as its own frame goes out", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader("sk-1\r"), Out: &cancelWriter{w: &out, cancel: cancel},
			Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90},
		})
		got, cancelled, err := ed.ReadSecretLine(ctx, func() string { return "API key: " })
		if !errors.Is(err, context.Canceled) || !cancelled || got != "" {
			t.Fatalf("ReadSecretLine = %q, %v, %v; want cancelled with context.Canceled", got, cancelled, err)
		}
	})
}

func TestReadSecretLineEditingKeys(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		cols  int
		input string
		want  string
	}{
		{"home, delete under the cursor and end", 90, "abc\x01\x1b[3~d\x05e\r", "dbce"},
		{"ctrl-w clears a secret", 90, "sk-abc\x17\r", ""},
		{"unknown terminal width still lays the field out", 0, "sk-cols\r", "sk-cols"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out lockedBuffer
			ed := ui.NewEditor(ui.EditorOptions{
				In: strings.NewReader(tc.input), Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: tc.cols},
			})
			got, cancelled, err := ed.ReadSecretLine(context.Background(), func() string { return "API key: " })
			if err != nil || cancelled || got != tc.want {
				t.Fatalf("ReadSecretLine = %q, %v, %v; want %q", got, cancelled, err, tc.want)
			}
			if !strings.Contains(stripANSI(out.String()), "•") && tc.want != "" {
				t.Errorf("masked input was not drawn as bullets:\n%s", stripANSI(out.String()))
			}
		})
	}
}

func TestReadSecretLineCapsAndIgnoresPastes(t *testing.T) {
	t.Parallel()

	t.Run("a paste that is only a line break is ignored", func(t *testing.T) {
		t.Parallel()
		var out lockedBuffer
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader("\x1b[200~\r\n\x1b[201~ok\r"), Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90},
		})
		got, cancelled, err := ed.ReadSecretLine(context.Background(), func() string { return "API key: " })
		if err != nil || cancelled || got != "ok" {
			t.Fatalf("ReadSecretLine = %q, %v, %v; want %q", got, cancelled, err, "ok")
		}
	})

	t.Run("a long paste stops at the limit and later keys are dropped", func(t *testing.T) {
		t.Parallel()
		const limit = 4096
		var out lockedBuffer
		paste := "\x1b[200~" + strings.Repeat("a", limit+1) + "\x1b[201~Z\r"
		ed := ui.NewEditor(ui.EditorOptions{
			In: strings.NewReader(paste), Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90},
		})
		got, cancelled, err := ed.ReadSecretLine(context.Background(), func() string { return "API key: " })
		if err != nil || cancelled {
			t.Fatalf("ReadSecretLine: %v, cancelled %v", err, cancelled)
		}
		if want := strings.Repeat("a", limit); got != want {
			t.Fatalf("kept %d characters, want the %d-character limit and no typed key after it", len(got), limit)
		}
	})
}

func TestRunOnboardingRefusesWhenNobodyCanAnswer(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	ed := ui.NewEditor(ui.EditorOptions{
		In: strings.NewReader(""), Out: &out, Styles: ui.NewStyles(true), Terminal: mdFakeTTY{cols: 90},
	})
	p := ui.NewPrompter(ui.PrompterOptions{
		Editor: ed, Out: &out, Styles: ui.NewStyles(true), NonInteractive: true,
	})
	res, err := p.RunOnboarding(context.Background(), config.DefaultConfig(), ui.OnboardingOptions{})
	if err != nil {
		t.Fatalf("RunOnboarding: %v", err)
	}
	if !res.Cancelled || res.Input.BaseURL != "" || res.ProviderLabel != "" {
		t.Fatalf("result = %+v, want a cancelled wizard with nothing gathered", res)
	}
	if out.String() != "" {
		t.Fatalf("the wizard wrote %q although nobody can answer", out.String())
	}
}

func TestRunOnboardingModelNameAndChoiceContextWindow(t *testing.T) {
	t.Parallel()

	t.Run("a model name is required when the provider suggests none", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "nanogpt\r")
		w.send(t, "API key for api.nano-gpt.com", "sk-nano-1\r")
		w.send(t, "Main model", "\r")
		w.send(t, "model name is required", "nano-model\r")
		w.send(t, "Memory Zone URL", "\r")
		res := w.wait(t)
		if res.Cancelled || res.Input.Model != "nano-model" || res.Input.ContextWindow != 128000 {
			t.Fatalf("result = %+v, want nano-model with the provider's context window", res)
		}
	})

	t.Run("a models.choices entry gives the context window", func(t *testing.T) {
		t.Parallel()
		current := config.DefaultConfig()
		current.Models.Choices = []config.ModelSpec{{Provider: "default", Model: "team-model", ContextWindow: 64000}}
		w := startWizard(t, current, ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "ollama\r")
		w.send(t, "Main model", "team-model\r")
		w.send(t, "Memory Zone URL", "\r")
		res := w.wait(t)
		if res.Input.Model != "team-model" || res.Input.ContextWindow != 64000 {
			t.Fatalf("model = %q, %d tokens; want team-model with the 64000 of its choice", res.Input.Model, res.Input.ContextWindow)
		}
		if strings.Contains(stripANSI(w.out.String()), "assuming a") {
			t.Errorf("a known model was given an assumed context window:\n%s", stripANSI(w.out.String()))
		}
	})
}

func TestRunOnboardingOnAnEmptyConfigAsksForABaseURL(t *testing.T) {
	t.Parallel()

	w := startWizard(t, config.Config{}, ui.OnboardingOptions{HomeLabel: "/tmp/khome"})
	w.send(t, "Custom base URL", "custom\r")
	w.send(t, "Base URL", "\r")
	w.send(t, "base URL is required", "https://llm.example/v1\r")
	w.send(t, "API key for llm.example", "sk-empty-1\r")
	w.send(t, "Main model", "corp-1\r")
	w.send(t, "Memory Zone URL", "\r")
	res := w.wait(t)
	if res.Cancelled {
		t.Fatalf("wizard was cancelled:\n%s", stripANSI(w.out.String()))
	}
	if res.Input.BaseURL != "https://llm.example/v1" || res.Input.Model != "corp-1" || res.Input.APIKey.Value() != "sk-empty-1" {
		t.Fatalf("input = %+v", res.Input)
	}
}

// The wrong provider was picked: esc at its key goes back. And a gateway on this
// machine may want a key, which a model there does not.
func TestSetupGoesBackFromTheKeyAndAsksForThatOfALocalGateway(t *testing.T) {
	t.Parallel()
	w := startWizard(t, config.Config{}, ui.OnboardingOptions{CheckKey: func(_ context.Context, p config.ProviderConfig) ui.KeyCheck {
		return ui.KeyCheck{Rejected: p.APIKey.Value() != "sk-local", Detail: "HTTP 401"}
	}})
	w.send(t, "Custom base URL", "deepseek\r")
	w.send(t, "API key for api.deepseek.com", "\x1b")
	w.send(t, "to navigate", "custom\r")
	w.send(t, "Base URL", "http://localhost:4000/v1\r")
	w.send(t, "this server wants a key", "sk-local\r")
	w.send(t, "Main model", "corp-1\r")
	w.send(t, "Memory Zone URL", "\r")
	if res := w.wait(t); res.Cancelled || res.Input.BaseURL != "http://localhost:4000/v1" || res.Input.APIKey.Value() != "sk-local" {
		t.Fatalf("input = %+v:\n%s", res.Input, stripANSI(w.out.String()))
	}
}

// Esc goes back by one question, whatever the question is, and leaves the setup at the
// first one.
func TestRunOnboardingEscGoesBackOneQuestion(t *testing.T) {
	t.Parallel()

	type typed struct{ waitFor, keys string }
	const esc = "\x1b"
	first := typed{"Choose a provider", esc}
	for _, tc := range []struct {
		name  string
		list  bool
		steps []typed
	}{
		{"custom base URL", false, []typed{{"Custom base URL", "custom\r"}, {"Base URL [", esc}, first}},
		{"API key", false, []typed{{"Custom base URL", "\r"}, {"API key for api.openai.com", esc}, first}},
		{"main model from the list", true, []typed{
			{"Custom base URL", "\r"},
			{"API key for api.openai.com", "sk-any\r"},
			{"Choose the main model", esc},
			{"enter to keep the key that you typed", esc},
			first,
		}},
		{"main model by name instead of from the list", true, []typed{
			{"Custom base URL", "ollama\r"},
			{"Choose the main model", "type a\r"},
			{"Main model [", esc},
			{"Choose the main model", esc},
			first,
		}},
		{"main model by name", false, []typed{{"Custom base URL", "ollama\r"}, {"Main model [", esc}, first}},
		{"Memory Zone URL", false, []typed{
			{"Custom base URL", "ollama\r"}, {"Main model [", "\r"}, {"Memory Zone URL", esc}, {"Main model [", esc}, first,
		}},
		{"Memory Zone API key", false, []typed{
			{"Custom base URL", "ollama\r"},
			{"Main model [", "\r"},
			{"Memory Zone URL", "https://zone.example\r"},
			{"Memory Zone API key", esc},
			{"Memory Zone URL", esc},
			{"Main model [", esc},
			first,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := ui.OnboardingOptions{}
			if tc.list {
				opts.ListModels = func(context.Context, config.ProviderConfig) ([]llm.ModelInfo, error) {
					return []llm.ModelInfo{{ID: "m1"}}, nil
				}
			}
			w := startWizard(t, config.DefaultConfig(), opts)
			for _, st := range tc.steps {
				w.send(t, st.waitFor, st.keys)
			}
			if res := w.wait(t); !res.Cancelled || res.Input.BaseURL != "" {
				t.Fatalf("result = %+v, want a cancelled wizard with nothing saved", res)
			}
		})
	}

	t.Run("a key that was typed is still there", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "sk-once\r")
		w.send(t, "Main model [", esc)
		w.send(t, "enter to keep the key that you typed", "\r")
		w.send(t, "Main model [", "\r")
		w.send(t, "Memory Zone URL", "\r")
		if res := w.wait(t); res.Input.APIKey.Value() != "sk-once" {
			t.Fatalf("the key is %q", res.Input.APIKey.Value())
		}
	})

	t.Run("but not for another host", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "sk-once\r")
		w.send(t, "Main model [", esc)
		w.send(t, "enter to keep the key that you typed", esc)
		w.send(t, "Choose a provider", "openrouter\r")
		w.send(t, "API key for openrouter.ai (KODE_API_KEY, saved to", "\r")
		w.send(t, "API key is required", esc)
		w.send(t, "Choose a provider", esc)
		w.wait(t)
	})

	t.Run("ctrl+c at the API key prompt is an interrupt", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "\x03")
		res, err := w.waitErr(t)
		if !res.Cancelled || !errors.Is(err, ui.ErrInputInterrupted) {
			t.Fatalf("result = %+v, err = %v; want an interrupted cancel", res, err)
		}
	})
}

func TestRunOnboardingStopsWhenTheContextEnds(t *testing.T) {
	t.Parallel()

	t.Run("while waiting at the API key prompt", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "\r")
		waitForOutput(t, w.out, "API key for api.openai.com")
		w.cancel()
		res, err := w.waitErr(t)
		if !res.Cancelled || !errors.Is(err, context.Canceled) {
			t.Fatalf("result = %+v, err = %v; want context.Canceled", res, err)
		}
	})

	t.Run("while the key is checked", func(t *testing.T) {
		t.Parallel()
		var w *wizard
		opts := ui.OnboardingOptions{CheckKey: func(context.Context, config.ProviderConfig) ui.KeyCheck {
			w.cancel()
			return ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}
		}}
		w = startWizard(t, config.DefaultConfig(), opts)
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "sk-bad\r")
		res, err := w.waitErr(t)
		if !res.Cancelled || !errors.Is(err, context.Canceled) {
			t.Fatalf("result = %+v, err = %v; want context.Canceled", res, err)
		}
		if out := stripANSI(w.out.String()); strings.Contains(out, "rejected this key") {
			t.Errorf("a rejection was reported after the context ended:\n%s", out)
		}
	})

	t.Run("while the model list is fetched", func(t *testing.T) {
		t.Parallel()
		var w *wizard
		opts := ui.OnboardingOptions{ListModels: func(context.Context, config.ProviderConfig) ([]llm.ModelInfo, error) {
			w.cancel()
			return []llm.ModelInfo{{ID: "m1"}}, nil
		}}
		w = startWizard(t, config.DefaultConfig(), opts)
		w.send(t, "Custom base URL", "\r")
		w.send(t, "API key for api.openai.com", "sk-any\r")
		res, err := w.waitErr(t)
		if !res.Cancelled || !errors.Is(err, context.Canceled) {
			t.Fatalf("result = %+v, err = %v; want context.Canceled", res, err)
		}
		if out := stripANSI(w.out.String()); strings.Contains(out, "Choose the main model") {
			t.Errorf("the model list opened after the context ended:\n%s", out)
		}
	})

	t.Run("while waiting at the Memory Zone URL prompt", func(t *testing.T) {
		t.Parallel()
		w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
		w.send(t, "Custom base URL", "ollama\r")
		w.send(t, "Main model", "\r")
		waitForOutput(t, w.out, "Memory Zone URL")
		w.cancel()
		res, err := w.waitErr(t)
		if !res.Cancelled || !errors.Is(err, context.Canceled) {
			t.Fatalf("result = %+v, err = %v; want context.Canceled", res, err)
		}
	})
}

func TestRunOnboardingCtrlWDeletesThePreviousWord(t *testing.T) {
	t.Parallel()

	w := startWizard(t, config.DefaultConfig(), ui.OnboardingOptions{})
	w.send(t, "Custom base URL", "custom\r")
	w.send(t, "Base URL", "https://llm.corp.example/v1 extra   \x17\r")
	w.send(t, "API key for llm.corp.example", "sk-corp-1\r")
	w.send(t, "Main model", "corp-1\r")
	w.send(t, "Memory Zone URL", "\r")
	res := w.wait(t)
	if res.Input.BaseURL != "https://llm.corp.example/v1" {
		t.Fatalf("BaseURL = %q, want the trailing word removed", res.Input.BaseURL)
	}
}

func TestRunOnboardingDefaultsTheMemoryZoneKeyEnv(t *testing.T) {
	t.Parallel()

	current := config.DefaultConfig()
	current.Remote.APIKeyEnv = ""
	w := startWizard(t, current, ui.OnboardingOptions{})
	w.send(t, "Custom base URL", "ollama\r")
	w.send(t, "Main model", "\r")
	w.send(t, "Memory Zone URL", "https://zone.example\r")
	w.send(t, "Memory Zone API key for zone.example ("+config.DefaultRemoteAPIKeyEnv, "rk-zone-1\r")
	res := w.wait(t)
	if res.Input.Remote == nil {
		t.Fatalf("result = %+v, want a Memory Zone input", res)
	}
	if res.Input.Remote.APIKeyEnv != config.DefaultRemoteAPIKeyEnv || res.Input.Remote.APIKey.Value() != "rk-zone-1" {
		t.Fatalf("remote = %+v (key %q)", res.Input.Remote, res.Input.Remote.APIKey.Value())
	}
}

func TestRunOnboardingAtUnknownTerminalSizeUsesTheDefaultWidth(t *testing.T) {
	t.Parallel()

	w := startWizardAt(t, 0, config.DefaultConfig(), ui.OnboardingOptions{HomeLabel: "/tmp/khome"})
	w.send(t, "Custom base URL", "\r")
	w.send(t, "API key for api.openai.com", "sk-cols-1\r")
	w.send(t, "Main model", "\r")
	w.send(t, "Memory Zone URL", "\r")
	res := w.wait(t)
	if res.Cancelled || res.Input.APIKey.Value() != "sk-cols-1" || res.Input.Model != "gpt-4.1" {
		t.Fatalf("input = %+v", res.Input)
	}
}
