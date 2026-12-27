package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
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

// showTasks is /tasks while a turn is running.
func (r *repl) showTasks(ctx context.Context, args string) {
	go func() {
		defer crash.Recover()
		res, err := r.router.Load().Dispatch(ctx, strings.TrimSpace("/"+ui.TasksCommand+" "+args))
		if err != nil {
			res.Output = ui.TermSafe(err.Error())
		}
		r.activity.Beside(res.Output)
	}()
}

// askAside is /btw while a turn is running.
func (r *repl) askAside(ctx context.Context, question string) {
	go func() {
		defer crash.Recover()
		answer, err := r.aside(ctx, question)
		if err != nil {
			answer = "no answer: " + ui.TermSafe(oneLine(scrubSecretsOnly(err.Error())))
		}
		r.activity.Beside("btw: " + ui.TermSafe(ui.ClipOneLine(question, maxWarningRunes)) + "\n" + answer)
	}()
}
