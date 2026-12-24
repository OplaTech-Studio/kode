package slash_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// fakeChatGPT signs in and out at once, or fails with err.
type fakeChatGPT struct {
	signedIn bool
	err      error
	calls    []string
}

func (f *fakeChatGPT) SignIn(ctx context.Context, open func(context.Context, string)) error {
	f.calls = append(f.calls, "in")
	open(ctx, "https://auth.openai.com/page")
	if f.err == nil {
		f.signedIn = true
	}
	return f.err
}

func (f *fakeChatGPT) SignOut(context.Context) error {
	f.calls = append(f.calls, "out")
	f.signedIn = false
	return f.err
}

func (f *fakeChatGPT) SignedIn() bool { return f.signedIn }

// chatGPTRow is the place of the ChatGPT plan among the presets.
func chatGPTRow(t *testing.T) int {
	t.Helper()
	i := slices.IndexFunc(ui.ProviderPresets(), func(p ui.ProviderPreset) bool { return p.SignIn == config.SignInChatGPT })
	if i < 0 {
		t.Fatal("no preset signs in with ChatGPT")
	}
	return i
}

type signInEnv struct {
	*providerEnv
	opened *[]string
}

func newSignInEnv(t *testing.T, account *fakeChatGPT, dlg *scriptDialogs) (signInEnv, *fakeChatGPT) {
	t.Helper()
	var opened []string
	env := newProviderEnv(t, dlg, func(o *slash.Options) {
		o.ChatGPT = account
		o.Setup = func(context.Context) (string, error) { return "saved", nil }
		o.OpenSignIn = func(_ context.Context, address string) { opened = append(opened, address) }
	})
	return signInEnv{env, &opened}, account
}

func (e signInEnv) addResponses(t *testing.T, name, signIn string) {
	t.Helper()
	in := config.ProviderInput{BaseURL: config.OpenAIBaseURL, Protocol: config.ProtocolResponses, SignIn: signIn}
	if _, err := config.AddProvider(e.home, name, in); err != nil {
		t.Fatal(err)
	}
	cfg, err := e.reload()
	if err != nil {
		t.Fatal(err)
	}
	e.router.SetConfig(cfg)
}

func TestAddChatGPTPlan(t *testing.T) {
	t.Parallel()
	add := []pickAnswer{{idx: 4}, {idx: chatGPTRow(t)}}

	t.Run("signed in", func(t *testing.T) {
		t.Parallel()
		env, account := newSignInEnv(t, &fakeChatGPT{}, &scriptDialogs{picks: add, lines: []string{""}, confirms: []bool{false}})
		out := env.run(t, "/provider")
		if !strings.HasPrefix(out, "added provider chatgpt (api.openai.com)") || !strings.Contains(out, "signed in with ChatGPT") {
			t.Fatalf("/provider =\n%s", out)
		}
		got := env.saved(t).Providers["chatgpt"]
		if got.SignIn != config.SignInChatGPT || got.Protocol != config.ProtocolResponses || got.APIKeyEnv != "" || got.BaseURL != config.OpenAIBaseURL {
			t.Errorf("saved = %+v", got)
		}
		if len(env.dlg.secretLabels) != 0 || env.file(t, ".env") != providersDotEnv {
			t.Errorf("asked for a key: %q", env.dlg.secretLabels)
		}
		if !slices.Equal(account.calls, []string{"in"}) || !slices.Equal(*env.opened, []string{"https://auth.openai.com/page"}) {
			t.Errorf("calls = %q, opened = %q", account.calls, *env.opened)
		}
	})
	for _, tc := range []struct {
		name    string
		err     error
		wantOut string
	}{
		{"refused", errors.New("the sign-in was refused"), ""},
		{"given up", context.Canceled, "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, _ := newSignInEnv(t, &fakeChatGPT{err: tc.err}, &scriptDialogs{picks: add, lines: []string{""}})
			res, err := env.router.Dispatch(context.Background(), "/provider")
			if res.Output != tc.wantOut || (tc.wantOut == "") != errors.Is(err, tc.err) {
				t.Errorf("/provider = %q, %v", res.Output, err)
			}
			if env.file(t, "config.yaml") != providersConfig {
				t.Error("a provider was saved without a sign-in")
			}
		})
	}
}

// A sign-in that no provider uses would be one that nothing in kode ends.
func TestNoSignInIsLeftBehind(t *testing.T) {
	t.Parallel()
	t.Run("the provider cannot be added", func(t *testing.T) {
		t.Parallel()
		env, account := newSignInEnv(t, &fakeChatGPT{}, &scriptDialogs{picks: []pickAnswer{{idx: 4}, {idx: chatGPTRow(t)}}, lines: []string{""}})
		if err := os.WriteFile(filepath.Join(env.home, "config.yaml"), []byte("providers: ["), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := env.router.Dispatch(context.Background(), "/provider"); err == nil || !slices.Equal(account.calls, []string{"in", "out"}) {
			t.Errorf("err = %v, calls = %q", err, account.calls)
		}
	})
	for _, inUse := range []bool{false, true} {
		t.Run(fmt.Sprintf("setup, still in use: %v", inUse), func(t *testing.T) {
			t.Parallel()
			env, account := newSignInEnv(t, &fakeChatGPT{signedIn: true}, &scriptDialogs{})
			if inUse {
				env.addResponses(t, "chatgpt", config.SignInChatGPT)
			}
			if out := env.run(t, "/setup"); !strings.HasPrefix(out, "saved") || strings.Contains(out, "signed out of ChatGPT") == inUse || account.signedIn != inUse {
				t.Errorf("/setup = %q, calls = %q", out, account.calls)
			}
		})
	}
}

func TestChatGPTPlanInTheProviderList(t *testing.T) {
	t.Parallel()
	const row = 0 // "chatgpt" sorts first
	for _, tc := range []struct {
		name     string
		signedIn bool
		note     string
	}{
		{"signed in", true, "api.openai.com · unused · signed in with ChatGPT"},
		{"signed out", false, "api.openai.com · unused · not signed in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, _ := newSignInEnv(t, &fakeChatGPT{signedIn: tc.signedIn}, &scriptDialogs{})
			env.addResponses(t, "chatgpt", config.SignInChatGPT)
			env.run(t, "/provider")
			got := env.dlg.items[0][row]
			if got.Label != "chatgpt" || got.Note != tc.note || len(got.Keys) != 1 || got.Keys[0].Key != 'd' {
				t.Errorf("row = %+v", got)
			}
			mark := map[bool]string{true: "[ok]", false: "[warn]"}[tc.signedIn]
			if out := env.run(t, "/doctor"); !strings.Contains(out, mark+" provider chatgpt: https://api.openai.com/v1, ") {
				t.Errorf("/doctor =\n%s", out)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		idx   int
		calls []string
		out   string
	}{
		{"sign in again", 1, []string{"in"}, "signed in with ChatGPT"},
		{"sign out", 2, []string{"out"}, "signed out of ChatGPT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, account := newSignInEnv(t, &fakeChatGPT{signedIn: true}, &scriptDialogs{picks: []pickAnswer{{idx: row}, {idx: tc.idx}}})
			env.addResponses(t, "chatgpt", config.SignInChatGPT)
			if out := env.run(t, "/provider"); !strings.Contains(out, tc.out) || !slices.Equal(account.calls, tc.calls) {
				t.Errorf("/provider = %q, calls = %q", out, account.calls)
			}
		})
	}

	t.Run("deleting the last one signs out", func(t *testing.T) {
		t.Parallel()
		env, account := newSignInEnv(t, &fakeChatGPT{signedIn: true}, &scriptDialogs{picks: []pickAnswer{{idx: row, key: 'd'}}, confirms: []bool{true}})
		env.addResponses(t, "chatgpt", config.SignInChatGPT)
		if out := env.run(t, "/provider"); !strings.Contains(out, "deleted provider chatgpt") || !strings.Contains(out, "signed out of ChatGPT") || account.signedIn {
			t.Errorf("/provider d = %q, calls = %q", out, account.calls)
		}
	})
	t.Run("deleting one of two keeps the sign-in", func(t *testing.T) {
		t.Parallel()
		env, account := newSignInEnv(t, &fakeChatGPT{signedIn: true}, &scriptDialogs{picks: []pickAnswer{{idx: row, key: 'd'}}, confirms: []bool{true}})
		env.addResponses(t, "chatgpt", config.SignInChatGPT)
		env.addResponses(t, "second", config.SignInChatGPT)
		if out := env.run(t, "/provider"); !strings.Contains(out, "deleted provider chatgpt") || len(account.calls) != 0 {
			t.Errorf("/provider d = %q, calls = %q", out, account.calls)
		}
	})
}

// The same endpoint with an API key is another provider than the plan.
func TestChatGPTPresetNamesOnlyAProviderWithTheSignIn(t *testing.T) {
	t.Parallel()
	for signIn, want := range map[string]bool{"": false, config.SignInChatGPT: true} {
		env, _ := newSignInEnv(t, &fakeChatGPT{}, &scriptDialogs{picks: []pickAnswer{{idx: 5}}})
		env.addResponses(t, "mine", signIn)
		env.run(t, "/provider")
		if note := env.dlg.items[1][chatGPTRow(t)].Note; strings.Contains(note, "configured as mine") != want {
			t.Errorf("sign_in %q: note = %q", signIn, note)
		}
	}
}
