package main

import (
	"context"
	"errors"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const asideTimeout = 2 * time.Minute

// aside is /btw between turns.
func (r *repl) aside(ctx context.Context, question string) (string, error) {
	if question == "" {
		return "", errors.New("usage: /" + ui.AsideCommand + " <question>, also while kode works; it does not become part of the conversation")
	}
	ctx, cancel := context.WithTimeout(ctx, asideTimeout)
	defer cancel()
	answer, err := r.loop.Aside(ctx, question)
	return ui.TermSafe(answer), err
}

// answerBeside runs line, typed while a turn is running, at once if that is
// possible, and reports whether it is.
func (r *repl) answerBeside(ctx context.Context, line string) bool {
	if !slash.NeedNotWait(line) {
		return false
	}
	go func() {
		defer crash.Recover()
		res, err := r.router.Load().DispatchBeside(ctx, line)
		answer := ui.TermSafe(res.Output)
		if err != nil {
			answer = ui.TermSafe(oneLine(scrubSecretsOnly(err.Error())))
		}
		r.activity.Beside(ui.TermSafe(ui.ClipOneLine(line, maxWarningRunes)) + "\n" + answer)
	}()
	return true
}
