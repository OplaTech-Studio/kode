package main

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// holdBypass keeps a session that is to start in bypass permissions mode in the default one
// until whoever starts it has said that they mean it, and reports whether they are to be
// asked. A background session was agreed to where it was started.
func (r *repl) holdBypass() (asks bool) {
	auth := r.app.Authorizer
	if !auth.Bypasses() {
		return false
	}
	asks = r.opts.Background == nil && !r.app.Config.Permissions.SkipBypassWarning
	mode := agent.ModeBypass // set again, as what the user has agreed to
	if asks {
		mode = agent.ModeDefault
	}
	_ = auth.SetMode(mode) // the main agent's, and a mode that there is
	return asks
}

// startBypassed asks whether the session is to go on in bypass permissions mode, unless it is
// one from before that has a mode of its own. After a no it stays in the default mode.
func (r *repl) startBypassed(ctx context.Context) error {
	if r.opts.ResumeSession != "" && r.opts.PermissionMode == "" {
		return nil
	}
	yes, err := r.agreeToMode(ctx, modeName(string(agent.ModeBypass)))
	switch {
	case err != nil && !errors.Is(err, ui.ErrInputInterrupted):
		return err
	case !yes:
		return nil
	}
	return r.app.Authorizer.SetMode(agent.ModeBypass)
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
