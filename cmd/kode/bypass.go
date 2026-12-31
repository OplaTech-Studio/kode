package main

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// startsBypassed asks whoever starts a session in bypass permissions mode for the first time
// whether they mean it. After a no it goes on in the default mode. A background session was
// agreed to where it was started.
func (r *repl) startsBypassed(ctx context.Context) error {
	if !r.app.Authorizer.Bypasses() {
		return nil
	}
	mode, agreed := agent.ModeDefault, r.opts.Background != nil
	if !agreed {
		var err error
		if agreed, err = r.agreeToMode(ctx, modeName(string(agent.ModeBypass))); err != nil && !errors.Is(err, ui.ErrInputInterrupted) {
			return err
		}
	}
	if agreed {
		mode = agent.ModeBypass
	}
	return r.app.Authorizer.SetMode(mode)
}

// agreeToMode reports whether the user wants mode, which only bypass permissions is asked
// about, and only until the first yes.
func (r *repl) agreeToMode(ctx context.Context, mode string) (bool, error) {
	cfg := &r.app.Config
	if mode != modeName(string(agent.ModeBypass)) || cfg.Permissions.SkipBypassWarning {
		return true, nil
	}
	yes, err := r.prompter.ConfirmRisk(ctx, "Bypass permissions", "Let kode run everything without asking?",
		"Every command runs with all your rights and without the sandbox: it can delete your files, read your keys and send them away, and change other machines you can reach.",
		"No person and no second model looks at it first. Only your own deny and ask rules hold. Use it where a mistake costs little, such as a virtual machine or a container.")
	if err != nil || !yes {
		return false, err
	}
	cfg.Permissions.SkipBypassWarning = true
	if _, err := config.SavePlainSetting(filepath.Join(r.app.Workspace.HomeDir, "config.yaml"), config.SkipBypassWarningKey, "true"); err != nil {
		r.renderer.Warn("kode asks this again next time, as it could not be saved: " + err.Error())
	}
	return true, nil
}
