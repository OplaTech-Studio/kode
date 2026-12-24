package slash

import "context"

// backgroundAlias is the second name of /bg.
const backgroundAlias = "background"

// registerFleet adds the commands about background sessions.
func (r *Router) registerFleet() {
	r.register(CommandSpec{
		Name:        "bg",
		ArgHint:     "[instruction]",
		Description: "go on in the background and leave (also ← twice in an empty box)",
	}, func(ctx context.Context, args string) (string, error) {
		return runOnSession(ctx, r.opts.Conversation.Background, args)
	})
	r.register(CommandSpec{
		Name:        "stop",
		Description: "end this background session; opening it starts it again",
	}, func(ctx context.Context, args string) (string, error) {
		return runOnSession(ctx, r.opts.Conversation.Stop, args)
	})
	r.register(CommandSpec{
		Name:        "limits",
		ArgHint:     "[steps=n|input=n|output=n|cost=$|time=30m]",
		Description: "show or change how much this background session may use",
	}, func(ctx context.Context, args string) (string, error) {
		return runOnSession(ctx, r.opts.Conversation.Limits, args)
	})
}

// available reports whether the lists show a command: some are only for a session
// that is in the background, or only for one that is not.
func (r *Router) available(name string) bool {
	switch name {
	case "stop", "limits":
		return r.opts.Conversation.Stop != nil
	case "bg":
		return r.opts.Conversation.Stop == nil
	}
	return true
}
