package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/llm"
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
	return r.loop.Aside(llm.ForPart(ctx, "your questions beside the work"), question, earlier, said)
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

// stopsWork reports whether line is the command that ends the goal or the loop whose turn is
// running. The turn ends with it, as with esc: the model may never answer, and what waits for
// the end of the turn would then wait for ever.
func (r *repl) stopsWork(line string) bool {
	name, args, _ := slash.ParseSlash(line)
	if args != "stop" || r.opts.Interrupt == nil || r.mover.moving.Load() {
		return false
	}
	st := r.app.goalState.Load()
	return name == ui.GoalCommand && st != nil && st.Ended.IsZero() || name == "loop" && r.loopCmd.isRun.Load()
}

// stopsTeam reports whether line is the command that ends the team at once, with the turn of its
// lead, which may take long and starts new work meanwhile.
func (r *repl) stopsTeam(line string) bool {
	name, args, _ := slash.ParseSlash(line)
	if name != "swarm" || args != "stop" || r.opts.Interrupt == nil || r.mover.moving.Load() {
		return false
	}
	crew := r.app.swarm().Crew()
	return crew != nil && !crew.Ended()
}

// answerBeside runs line, typed while a turn is running, at once if that is
// possible, and reports whether it is.
func (r *repl) answerBeside(ctx context.Context, line string) bool {
	run := r.besideTurn(ctx, line, false)
	if run == nil {
		return false
	}
	run()
	return true
}

// besideTurn returns what answers line beside a turn, nil when it has to wait for its end. From
// afar there is nobody at the terminal, so nothing opens there.
func (r *repl) besideTurn(ctx context.Context, line string, afar bool) (run func()) {
	name, args, _ := slash.ParseSlash(line)
	router := r.router.Load()
	beside := func(do func()) func() {
		return func() {
			counts := afar && r.opts.Background.answers(1)
			go func() {
				defer crash.Recover()
				if counts {
					defer r.opts.Background.answers(-1)
				}
				do()
			}()
		}
	}
	answer := func(run func() (slash.Result, error)) {
		res, err := run()
		if err != nil {
			res.Output = oneLine(scrubSecretsOnly(err.Error()))
		}
		if res.Output != "" {
			r.opts.Background.commandSaid(line, res)
		}
		switch {
		case afar:
			r.activity.Answer(line, res.Output, res.Lay, res.Markdown)
		case res.Output != "" && res.Output != "cancelled": // or the user has just closed what it showed
			r.activity.AnswerNow(line, res.Output, res.Lay)
		}
	}
	switch {
	case r.stopsWork(line):
		if name != ui.GoalCommand {
			return r.opts.Interrupt
		}
		return func() {
			r.app.goalEnds.Store(true)
			r.opts.Interrupt()
			r.goal.wake() // the turn may have ended by itself just now, and the goal would go on
		}
	case r.stopsTeam(line):
		return beside(func() {
			r.opts.Interrupt()
			answer(func() (slash.Result, error) { return r.app.swarm().command(ctx, args) })
		})
	case router == nil || !router.NeedNotWait(line, r.opts.Background != nil && !afar): // a hook of the start may still be at work
		return nil
	case r.opts.Background == nil && slash.IsRemoteControl(line): // the session moves for it first, between two steps
		return nil
	case name == "quit" || name == "exit": // of a session in the background, which goes on
		return beside(func() { r.opts.Background.stays(ctx) })
	case afar:
		return beside(func() { answer(func() (slash.Result, error) { return router.DispatchAfar(ctx, line) }) })
	case name == ui.AsideCommand:
		return beside(func() { r.openAside(ctx, args) })
	case name == ui.GoalCommand:
		return beside(func() { r.editor.OpenNote("/"+name, r.app.goalPage) })
	}
	return beside(func() { answer(func() (slash.Result, error) { return router.DispatchBeside(ctx, line) }) })
}
