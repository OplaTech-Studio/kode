package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const asideTimeout = 2 * time.Minute

// aside is /btw where there is no input box for its panel to cover.
func (r *repl) aside(ctx context.Context, question string) (string, error) {
	if question == "" {
		return "", errors.New("usage: /" + ui.AsideCommand + " <question>, also while kode works; it does not become part of the conversation")
	}
	answer, err := r.askAside(ctx, question, nil, func(string) { /* it is printed as a whole */ })
	if err != nil {
		return "", err
	}
	r.renderer.Answer(answer)
	return "", nil
}

func (r *repl) askAside(ctx context.Context, question string, earlier []ui.AsideExchange, said func(text string)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, asideTimeout)
	defer cancel()
	return r.loop.Aside(ctx, question, earlier, said)
}

// openAside shows the panel of questions beside the work, and has question answered in it.
func (r *repl) openAside(ctx context.Context, question string) {
	r.editor.OpenAside(r.active.currentID(), question, func(earlier []ui.AsideExchange, said func(text string)) (string, error) {
		answer, err := r.askAside(ctx, question, earlier, said)
		if err != nil {
			why := oneLine(scrubSecretsOnly(ui.FormatError(err.Error())))
			if hint := modelErrorHint(err); hint != "" {
				why += " · " + strings.Replace(hint, "send your message again (↑ brings it back)", "ask it again", 1)
			}
			err = errors.New(why)
		}
		return answer, err
	})
}

// stopsWork ends the goal or the loop whose turn is running when line is the command for
// that, and reports whether it is. The turn ends with it, as with esc: the model may never
// answer, and what waits for the end of the turn would then wait for ever.
func (r *repl) stopsWork(line string) bool {
	name, args, _ := slash.ParseSlash(line)
	switch st := r.app.goalState.Load(); {
	case args != "stop" || r.opts.Interrupt == nil:
		return false
	case name == ui.GoalCommand && st != nil && st.Ended.IsZero():
	case name == "loop" && r.loopCmd.isRun.Load():
	default:
		return false
	}
	r.opts.Interrupt()
	return true
}

// stopsTeam ends the team at once when line is /swarm stop, with the turn of its lead, which
// may take long and starts new work meanwhile, and reports whether it does.
func (r *repl) stopsTeam(ctx context.Context, line string) bool {
	name, args, _ := slash.ParseSlash(line)
	if name != "swarm" || args != "stop" || r.opts.Interrupt == nil {
		return false
	}
	if crew := r.app.swarm().Crew(); crew == nil || crew.Ended() {
		return false
	}
	r.opts.Interrupt()
	go func() {
		defer crash.Recover()
		res, err := r.app.swarm().command(ctx, args)
		if err != nil {
			res.Output = oneLine(scrubSecretsOnly(err.Error()))
		}
		r.activity.Answer(line, res.Output)
	}()
	return true
}

// answerBeside runs line, typed while a turn is running, at once if that is
// possible, and reports whether it is.
func (r *repl) answerBeside(ctx context.Context, line string) bool {
	if r.stopsWork(line) || r.stopsTeam(ctx, line) {
		return true
	}
	router := r.router.Load()
	if router == nil || !slash.NeedNotWait(line) { // a hook of the start may still be at work
		return false
	}
	go func() {
		defer crash.Recover()
		switch name, args, _ := slash.ParseSlash(line); name {
		case ui.AsideCommand:
			r.openAside(ctx, args)
			return
		case ui.GoalCommand:
			r.editor.OpenNote("/"+name, r.app.goalPage)
			return
		}
		res, err := router.DispatchBeside(ctx, line)
		if err != nil {
			res.Output = oneLine(scrubSecretsOnly(err.Error()))
		}
		r.activity.Answer(line, res.Output)
	}()
	return true
}
