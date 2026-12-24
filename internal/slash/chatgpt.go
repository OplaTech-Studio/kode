package slash

import (
	"cmp"
	"context"
	"errors"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// ChatGPTSignIn is the user's sign-in with ChatGPT, which all providers with
// that sign_in use.
type ChatGPTSignIn interface {
	// SignIn takes the user to the sign-in page, which open shows.
	SignIn(ctx context.Context, open func(context.Context, string)) error
	SignOut(ctx context.Context) error
	SignedIn() bool
}

func (r *Router) signIn(ctx context.Context) (string, error) {
	if r.opts.ChatGPT == nil || r.opts.OpenSignIn == nil {
		return "", errors.New("signing in with ChatGPT needs an interactive session")
	}
	if err := r.opts.ChatGPT.SignIn(ctx, r.opts.OpenSignIn); cancelledByUser(err) {
		return pickCancelled, nil
	} else if err != nil {
		return "", err
	}
	return "✓ signed in with ChatGPT; requests count on the limits of your plan", nil
}

func (r *Router) signOut(ctx context.Context) (string, error) {
	if err := r.opts.ChatGPT.SignOut(ctx); err != nil {
		return "", err
	}
	return "signed out of ChatGPT", nil
}

// signInStatus says for a provider without a key whether the user is signed in.
func (r *Router) signInStatus() string {
	if r.opts.ChatGPT != nil && r.opts.ChatGPT.SignedIn() {
		return "signed in with ChatGPT"
	}
	return "not signed in"
}

// pickSignInAction is what Enter offers on a provider that has a sign-in in
// place of a key.
func (r *Router) pickSignInAction(ctx context.Context, name string) (string, error) {
	idx, ok, err := r.pick(ctx, "Provider "+name, []ui.PickItem{
		{Label: "Add a model from " + name},
		{Label: "Sign in with ChatGPT", Note: r.signInStatus()},
		{Label: "Sign out", Note: "also to use another account"},
		{Label: "Delete"},
	})
	switch {
	case err != nil || !ok:
		return pickCancelled, err
	case idx == 0:
		return r.addModel(ctx, name, "", "")
	case idx == 1:
		return r.signIn(ctx)
	case idx == 2:
		return r.signOut(ctx)
	}
	return r.deleteProvider(ctx, name)
}

// signOutOfUnused ends the sign-in when no provider in the config uses it now.
func (r *Router) signOutOfUnused(ctx context.Context) []string {
	for _, p := range r.opts.Config.Providers {
		if p.SignIn != "" {
			return nil
		}
	}
	if r.opts.ChatGPT == nil || !r.opts.ChatGPT.SignedIn() {
		return nil
	}
	note, err := r.signOut(ctx)
	if err != nil {
		note = ui.TermSafe(err.Error())
	}
	return []string{note}
}

// samePreset reports whether p is a provider that preset would add.
func samePreset(p config.ProviderConfig, preset ui.ProviderPreset) bool {
	return p.Protocol == cmp.Or(preset.Protocol, config.ProtocolOpenAI) && p.SignIn == preset.SignIn && config.SameBaseURL(p.BaseURL, preset.BaseURL)
}
