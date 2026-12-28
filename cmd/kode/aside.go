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
	answer, err := r.askAside(ctx, question)
	if err != nil {
		return "", err
	}
	r.renderer.Answer(answer)
	return "", nil
}

func (r *repl) askAside(ctx context.Context, question string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, asideTimeout)
	defer cancel()
	return r.loop.Aside(ctx, question)
}

// answerBeside runs line, typed while a turn is running, at once if that is
// possible, and reports whether it is.
func (r *repl) answerBeside(ctx context.Context, line string) bool {
	if !slash.NeedNotWait(line) {
		return false
	}
	go func() {
		defer crash.Recover()
		var answer string
		var err error
		name, question, _ := slash.ParseSlash(line)
		ofModel := name == ui.AsideCommand && question != ""
		if ofModel {
			answer, err = r.askAside(ctx, question)
		} else {
			var res slash.Result
			res, err = r.router.Load().DispatchBeside(ctx, line)
			answer = res.Output
		}
		if err != nil {
			answer, ofModel = oneLine(scrubSecretsOnly(err.Error())), false
		}
		r.activity.Answer(line, answer, ofModel)
	}()
	return true
}
