package slash

import (
	"context"
	"errors"
	"strings"
)

// registerTeams registers the commands for what goes on for more than one turn.
func (r *Router) registerTeams() {
	r.registerTurn(CommandSpec{
		Name:        "recap",
		ArgHint:     "[all]|allow <number>",
		Description: "what happened while you were away",
	}, func(ctx context.Context, args string) (Result, error) {
		return runTeam(ctx, r.opts.Conversation.Recap, args)
	})
	r.registerTurn(CommandSpec{
		Name:        "goal",
		ArgHint:     "[check=\"<command>\"] [x<turns>] [usd=<amount>] <what has to be true>|stop|resume",
		Description: "go on until something is true, or a command passes",
	}, func(ctx context.Context, args string) (Result, error) {
		return runTeam(ctx, r.opts.Conversation.Goal, args)
	})
	r.registerTurn(CommandSpec{
		Name:        "study",
		ArgHint:     "<topic>|stop",
		Description: "learn something step by step, until you can do it alone",
	}, func(ctx context.Context, args string) (Result, error) {
		return runTeam(ctx, r.opts.Conversation.Study, args)
	})
	r.registerTurn(CommandSpec{
		Name:        "swarm",
		ArgHint:     "<goal>|board|status|pause|stop|resume",
		Description: "a team of agents for a goal; alone it lists its options",
	}, func(ctx context.Context, args string) (Result, error) {
		return runTeam(ctx, r.opts.Conversation.Swarm, args)
	})
	r.registerTurn(CommandSpec{
		Name:        "teamwork",
		ArgHint:     "<goal>|board|status|pause|resume|raise|accept|revise|cancel",
		Description: "a long project from a specification; alone lists options",
	}, func(ctx context.Context, args string) (Result, error) {
		return runTeam(ctx, r.opts.Conversation.Teamwork, args)
	})
}

func runTeam(ctx context.Context, run func(context.Context, string) (Result, error), args string) (Result, error) {
	if run == nil {
		return Result{Handled: true}, errors.New("this needs an interactive session")
	}
	res, err := run(ctx, strings.TrimSpace(args))
	res.Handled = true
	return res, err
}
