package ui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// startSetup runs the setup on r until the returned func has its result.
func startSetup(t *testing.T, r *fullscreenRig, opts OnboardingOptions) (finish func() OnboardingResult) {
	t.Helper()
	done := make(chan OnboardingResult, 1)
	go func() {
		res, _ := r.p.RunOnboarding(r.ctx, config.DefaultConfig(), opts)
		done <- res
	}()
	return func() OnboardingResult {
		t.Helper()
		select {
		case res := <-done:
			return res
		case <-time.After(20 * time.Second):
			t.Fatal("the setup did not end")
			return OnboardingResult{}
		}
	}
}

// hasBox reports whether the input box is on the screen.
func hasBox(rows []string) bool {
	return slices.ContainsFunc(rows, func(row string) bool { return strings.HasPrefix(strings.TrimSpace(row), ">") })
}

// answer types keys once the screen shows question.
func (r *fullscreenRig) answer(t *testing.T, question, keys string) []string {
	t.Helper()
	rows := r.waitScreen(t, question, shows(question))
	r.typeKeys(t, keys)
	return rows
}

// Between two questions of the setup there is no input box: a key that is typed while the
// one before it is checked would end up in a message to the model.
func TestWhatIsTypedWhileAKeyIsCheckedGoesNowhere(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	verdict := make(chan KeyCheck)
	finish := startSetup(t, r, OnboardingOptions{CheckKey: func(context.Context, config.ProviderConfig) KeyCheck { return <-verdict }})
	r.answer(t, "Choose a provider", "\r")
	r.answer(t, "API key for api.openai.com", "sk-wrong\r")
	rows := r.answer(t, "checking the key with api.openai.com", "sk-second\r")
	if hasBox(rows) {
		t.Errorf("the input box is on the screen while the key is checked:\n%s", strings.Join(rows, "\n"))
	}
	r.settle(t)
	verdict <- KeyCheck{Rejected: true, Detail: "HTTP 401"}
	rows = r.answer(t, "enter to keep the rejected key", "sk-good\r")
	if text := strings.Join(rows, "\n"); !strings.Contains(text, "rejected this key") || strings.Contains(text, "•") {
		t.Errorf("the next question begins with keys that were typed before it:\n%s", strings.Join(rows, "\n"))
	}
	verdict <- KeyCheck{}
	r.answer(t, "Main model [", "\r")
	r.answer(t, "Memory Zone URL", "\r")
	if res := finish(); res.Input.APIKey.Value() != "sk-good" || len(res.Warnings) > 0 {
		t.Errorf("the key is %q, the warnings %q", res.Input.APIKey.Value(), res.Warnings)
	}
	r.settle(t)
	if got := r.draftText(); got != "" || r.ed.Queued(func(string) bool { return true }) {
		t.Errorf("the input box holds %q after the setup", got)
	}
}

// The same between two questions of a command: /provider checks a key too.
func TestWhatIsTypedDuringACheckOfACommandGoesNowhere(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 80, 20)
	over, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		r.p.During("checking the key with api.example.com…", func() { <-over })
	}()
	rows := r.answer(t, "checking the key", "sk-second\r")
	if hasBox(rows) {
		t.Errorf("the input box is on the screen:\n%s", strings.Join(rows, "\n"))
	}
	r.settle(t)
	close(over)
	<-done
	r.waitScreen(t, "the input box again", func(rows []string) bool {
		return hasBox(rows) && !strings.Contains(strings.Join(rows, "\n"), "checking the key")
	})
	if got := r.draftText(); got != "" || r.ed.Queued(func(string) bool { return true }) {
		t.Errorf("the input box holds %q", got)
	}
}

// A step back takes away what no longer holds, and the label of a question says what Enter
// does now.
func TestTheSetupShowsOnlyWhatHolds(t *testing.T) {
	t.Parallel()
	for _, size := range [][2]int{{100, 30}, {60, 20}, {40, 15}, {30, 10}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, size[0], size[1])
			finish := startSetup(t, r, OnboardingOptions{CheckKey: func(_ context.Context, p config.ProviderConfig) KeyCheck {
				return KeyCheck{Rejected: !p.APIKey.IsEmpty(), Detail: "HTTP 401"}
			}})
			r.answer(t, "Choose a provider", "\r")
			r.answer(t, "API key for", "sk-wrong\r")
			r.answer(t, "keep", "sk-second")
			r.waitScreen(t, "what Enter does now", func(rows []string) bool {
				text := strings.Join(rows, "\n")
				return strings.Contains(text, "•••••••••") && !strings.Contains(text, "enter to keep") && strings.Contains(text, "enter to go on")
			})
			r.typeKeys(t, "\x1b")
			r.answer(t, "Choose a provider", "ollama\r")
			rows := r.waitScreen(t, "the model", shows("Main model"))
			if text := strings.Join(rows, "\n"); strings.Contains(text, "OpenAI") || strings.Contains(text, "API key") || strings.Count(text, "Provider: ") > 1 {
				t.Errorf("the screen still shows the provider that was not taken:\n%s", text)
			}
			r.typeKeys(t, "\x1b")
			r.answer(t, "Choose a provider", "\x1b")
			if !finish().Cancelled {
				t.Error("the setup was not left")
			}
		})
	}
}

// The list of providers names the way out at every size, begins with a whole line, and
// stays where it is while a filter shortens it.
func TestTheListOfProvidersFitsAndStaysInItsPlace(t *testing.T) {
	t.Parallel()
	for _, size := range [][2]int{{100, 30}, {80, 24}, {60, 20}, {40, 15}, {30, 10}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, size[0], size[1])
			finish := startSetup(t, r, OnboardingOptions{})
			at := func(rows []string) int { // the row under the rule
				return slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(strings.TrimSpace(row), "───") })
			}
			rows := r.waitScreen(t, "the list", shows("Choose a provider"))
			first := strings.TrimSpace(rows[slices.IndexFunc(rows, func(row string) bool { return strings.TrimSpace(row) != "" })])
			if !strings.HasPrefix(first, "kode setup") && !strings.HasPrefix(first, "───") || strings.HasSuffix(first, "…") {
				t.Errorf("the screen begins with %q", first)
			}
			if text := strings.Join(rows, "\n"); !strings.Contains(text, "esc to leave") && !strings.Contains(text, "esc leave") {
				t.Errorf("the way out is cut:\n%s", strings.Join(rows, "\n"))
			}
			r.typeKeys(t, "op")
			filtered := r.waitScreen(t, "the filter", shows("filter: op"))
			if at(filtered) != at(rows) {
				t.Errorf("the list moved from row %d to %d:\n%s", at(rows), at(filtered), strings.Join(filtered, "\n"))
			}
			r.typeKeys(t, "\x1b")
			finish()
		})
	}
}

// In a terminal without fullscreen what stays is the header and one line for each answer.
func TestTheSetupLeavesOneLineForEachAnswer(t *testing.T) {
	t.Parallel()
	term := newScrollTerm(80, 24)
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	ed := NewEditor(EditorOptions{In: pr, Out: term, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	p := NewPrompter(PrompterOptions{Editor: ed, Out: term, Styles: NewStyles(true)})
	screen := func() string {
		term.mu.Lock()
		defer term.mu.Unlock()
		var rows []string
		for _, r := range append(slices.Clone(term.back), term.scr...) {
			rows = append(rows, strings.TrimRight(cellsText(r), " "))
		}
		return strings.TrimSpace(strings.Join(rows, "\n"))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.RunOnboarding(t.Context(), config.DefaultConfig(), OnboardingOptions{})
	}()
	for _, step := range []struct{ question, keys string }{
		{"Choose a provider", "\r"},
		{"API key for", "\x1b"},
		{"Choose a provider", "custom\r"},
		{"Base URL [", "abc\r"},
		{"is not a web address", "\r"},
		{"API key for", "sk-1\r"},
		{"Main model [", "\r"},
		{"Memory Zone URL", "\r"},
	} {
		for deadline := time.Now().Add(20 * time.Second); !strings.Contains(screen(), step.question); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("no %q on the screen:\n%s", step.question, screen())
			}
		}
		if _, err := io.WriteString(pw, step.keys); err != nil {
			t.Fatal(err)
		}
	}
	<-done
	want := strings.Join([]string{
		"kode setup — which model kode talks to; /provider adds more later",
		"  Provider: https://api.openai.com/v1",
		"  API key for api.openai.com: ••••••••",
		"  Main model: gpt-4.1",
		"  Memory Zone: none",
	}, "\n")
	if got := screen(); got != want {
		t.Errorf("the setup leaves\n%s\nwant\n%s", got, want)
	}
}

// Whoever keeps a key that was rejected, or has no server running yet, reads at the end
// what will not work and what helps.
func TestTheSetupEndsWithWhatWillNotWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		check KeyCheck
		keys  [][2]string
		want  []string
	}{
		"a rejected key": {
			KeyCheck{Rejected: true, Detail: "HTTP 401"},
			[][2]string{{"Choose a provider", "\r"}, {"API key for", "sk-bad\r"}, {"keep the rejected key", "\r"}},
			[]string{"api.openai.com does not accept the key", "/provider"},
		},
		"no network": {
			KeyCheck{Unreachable: true, Detail: "GET /models: dial tcp: lookup api.openai.com: no such host"},
			[][2]string{{"Choose a provider", "\r"}, {"API key for", "sk-any\r"}, {"not checked, as api.openai.com could not be reached", ""}},
			[]string{"api.openai.com could not be reached", "/provider"},
		},
		"no server": {
			KeyCheck{Unreachable: true, Detail: "connection refused"},
			[][2]string{{"Choose a provider", "ollama\r"}, {"nothing answers at localhost:11434", ""}},
			[]string{"Nothing answers at localhost:11434", "ollama serve", "/setup"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFullscreenRig(t, 100, 30)
			finish := startSetup(t, r, OnboardingOptions{CheckKey: func(context.Context, config.ProviderConfig) KeyCheck { return tc.check }})
			for _, step := range append(tc.keys, [2]string{"Main model [", "\r"}, [2]string{"Memory Zone URL", "\r"}) {
				r.answer(t, step[0], step[1])
			}
			res := finish()
			if len(res.Warnings) != 1 {
				t.Fatalf("warnings: %q", res.Warnings)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.Warnings[0], want) {
					t.Errorf("the warning is %q, want %q in it", res.Warnings[0], want)
				}
			}
		})
	}
}

// Whoever does not wait for the check of a key goes back with esc and can have the same key
// checked again; Ctrl+C leaves the setup there as it does at every question.
func TestTheCheckOfAKeyCanBeStopped(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	stop, asked := make(chan struct{}), make(chan string, 4)
	r.ed.mu.Lock()
	r.ed.onInterrupt = func() { stop <- struct{}{} }
	r.ed.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := r.p.RunOnboarding(r.ctx, config.DefaultConfig(), OnboardingOptions{CheckKey: func(_ context.Context, p config.ProviderConfig) KeyCheck {
			if asked <- p.APIKey.Value(); p.APIKey.Value() == "sk-bad" {
				return KeyCheck{Rejected: true, Detail: "HTTP 401"}
			}
			<-stop
			return KeyCheck{Stopped: true}
		}})
		done <- err
	}()
	r.answer(t, "Choose a provider", "\r")
	r.answer(t, "API key for", "sk-bad\r")
	r.answer(t, "enter to keep the rejected key", "sk-second\r")
	r.answer(t, "checking the key", "\x1b")
	rows := r.answer(t, "enter to check it again", "\r")
	if text := strings.Join(rows, "\n"); !strings.Contains(text, "you stopped the check of this key") || strings.Contains(text, "reject") {
		t.Errorf("after esc the screen shows\n%s", text)
	}
	r.waitScreen(t, "the check again", shows("checking the key"))
	stop <- struct{}{} // Ctrl+C comes as a signal, not as a key
	select {
	case err := <-done:
		if !errors.Is(err, ErrInputInterrupted) {
			t.Errorf("the setup ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Ctrl+C did not leave the setup")
	}
	close(asked)
	if got := slices.Collect(func(yield func(string) bool) {
		for key := range asked {
			if !yield(key) {
				return
			}
		}
	}); !slices.Equal(got, []string{"sk-bad", "sk-second", "sk-second"}) {
		t.Errorf("checked %q", got)
	}
}

// A step back offers what was typed there, and Enter keeps it.
func TestAStepBackKeepsWhatWasTyped(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	finish := startSetup(t, r, OnboardingOptions{})
	for _, step := range [][2]string{
		{"Choose a provider", "custom\r"},
		{"Base URL [", "https://llm.example/v1\r"},
		{"API key for llm.example", "\x1b"},
		{"Base URL [https://llm.example/v1]", "\x1b"},
		{"Choose a provider", "\r"},
		{"Base URL [https://llm.example/v1]", "\r"},
		{"API key for llm.example", "sk-1\r"},
		{"Main model", "llama3\r"},
		{"Memory Zone URL (optional)", "\x1b"},
		{"Main model [llama3]", "\r"},
		{"Memory Zone URL (optional)", "https://zone.example\r"},
		{"Memory Zone API key", "\x1b"},
		{"Memory Zone URL [https://zone.example]", "\x1b"},
		{"Main model [llama3]", "\r"},
		{"Memory Zone URL [https://zone.example]", "\r"},
		{"Memory Zone API key", "zk-1\r"},
	} {
		r.answer(t, step[0], step[1])
	}
	in := finish().Input
	if in.BaseURL != "https://llm.example/v1" || in.Model != "llama3" || in.Remote == nil || in.Remote.URL != "https://zone.example" {
		t.Errorf("saved %+v", in)
	}
}

// The address of a sign-in stays on the screen, so what became of it stands below it.
func TestASignInThatWasGivenUpIsSaidToBe(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	startSetup(t, r, OnboardingOptions{SignIn: func(context.Context) error {
		_, _ = io.WriteString(r.scr, "Waiting for the sign-in\r\n")
		return context.Canceled
	}})
	r.answer(t, "Choose a provider", "chatgpt\r")
	r.waitScreen(t, "what became of it", func(rows []string) bool {
		return shows("the sign-in was given up")(rows) && shows("esc to leave")(rows)
	})
	r.typeKeys(t, "openai\r")
	rows := strings.Join(r.waitScreen(t, "the next question", shows("API key for api.openai.com")), "\n")
	if _, after, ok := strings.Cut(rows, "Waiting for the sign-in"); !ok || !strings.Contains(after, "the sign-in was given up") {
		t.Errorf("the screen still asks for the sign-in:\n%s", rows)
	}
}

// A list that is longer than the window leaves room for what the setup said so far.
func TestALongListKeepsTheHeadOfTheSetup(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 20)
	startSetup(t, r, OnboardingOptions{ListModels: func(context.Context, config.ProviderConfig) ([]llm.ModelInfo, error) {
		models := make([]llm.ModelInfo, 60)
		for i := range models {
			models[i].ID = fmt.Sprint("model-", i)
		}
		return models, nil
	}})
	r.answer(t, "Choose a provider", "ollama\r")
	if rows := r.waitScreen(t, "the models", shows("Choose the main model")); !shows("kode setup")(rows) || !shows("Provider: Ollama")(rows) || !shows("esc to go back")(rows) {
		t.Errorf("the head or the keys are cut off:\n%s", strings.Join(rows, "\n"))
	}
}

// A key that is typed at a question on the screen is for that question.
func TestNoKeyIsDroppedOnceAQuestionOfTheSetupIsShown(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	var late atomic.Bool
	r.ed.tty.(*resizableTTY).flush = func() int {
		if shows("Base URL [")(frame(r.scr, r.buf)) {
			late.Store(true)
		}
		return 0
	}
	startSetup(t, r, OnboardingOptions{})
	r.answer(t, "Choose a provider", "custom\r")
	r.answer(t, "Base URL [", "x")
	r.waitScreen(t, "what is typed", shows("]: x"))
	if late.Load() {
		t.Error("typed keys were dropped while the question was on the screen")
	}
}

// A model belongs to its provider, and a Memory Zone that was typed can be left out again.
func TestAStepBackCanTakeTheAnswerBack(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	finish := startSetup(t, r, OnboardingOptions{})
	for _, step := range [][2]string{
		{"Choose a provider", "ollama\r"},
		{"Main model", "llama3\r"},
		{"Memory Zone URL", "https://zone.example\r"},
		{"Memory Zone API key", "\x1b"},
		{"Memory Zone URL [https://zone.example]", "\x1b"},
		{"Main model [llama3]", "\x1b"},
		{"Choose a provider", "openai\r"},
		{"API key for", "sk-1\r"},
		{"Main model [gpt-4.1]", "\r"},
		{"off to go without one", "off\r"},
	} {
		r.answer(t, step[0], step[1])
	}
	if in := finish().Input; in.Model != "gpt-4.1" || in.Remote != nil {
		t.Errorf("saved %+v", in)
	}
}

// A question of the setup is laid out again when the window changes, without a key.
func TestAQuestionOfTheSetupFollowsTheWindow(t *testing.T) {
	t.Parallel()
	r := newFullscreenRig(t, 100, 30)
	finish := startSetup(t, r, OnboardingOptions{})
	r.answer(t, "Choose a provider", "\r")
	const long, short = "API key for api.openai.com (KODE_API_KEY, saved to ~/.kode/.env):", "API key for api.openai.com:"
	r.waitScreen(t, "the question", shows(long))
	r.tty.resize(40, 15)
	r.scr.resized()
	r.waitScreen(t, "it in a narrow window", func(rows []string) bool {
		return shows(short)(rows) && !shows("KODE_API")(rows) && !shows("which model")(rows)
	})
	r.tty.resize(100, 30)
	r.scr.resized()
	r.waitScreen(t, "it in a wide window", shows(long))
	r.typeKeys(t, "\x1b")
	r.answer(t, "Choose a provider", "\x1b")
	finish()
}
