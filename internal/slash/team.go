package slash

import (
	"context"
	"errors"
	"strings"
)

// registerTeams registers the commands that put several agents to work.
func (r *Router) registerTeams() {
	r.registerTurn(CommandSpec{
		Name:        "swarm",
		ArgHint:     "[members=<n>] [usd=<amount>] <goal>|board|status|pause|stop [member]|resume",
		Description: "put a team of agents to work on a goal",
	}, func(ctx context.Context, args string) (Result, error) {
		return runTeam(ctx, r.opts.Conversation.Swarm, args)
	})
	r.registerTurn(CommandSpec{
		Name:        "teamwork",
		ArgHint:     "<goal>|board|status|pause|resume|raise|accept|revise|cancel",
		Description: "run a long project from an approved specification",
	}, func(ctx context.Context, args string) (Result, error) {
		return runTeam(ctx, r.opts.Conversation.Teamwork, args)
	})
}

func runTeam(ctx context.Context, run func(context.Context, string) (Result, error), args string) (Result, error) {
	if run == nil {
		return Result{Handled: true}, errors.New("teams need an interactive session")
	}
	res, err := run(ctx, strings.TrimSpace(args))
	res.Handled = true
	return res, err
}
