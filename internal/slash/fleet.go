package slash

import (
	"context"
	"errors"
)

// backgroundAlias is the second name of /bg.
const backgroundAlias = "background"

// remoteAliases are the other names of /remote-control.
var remoteAliases = []string{"rc", "remote"}

// IsRemoteControl reports whether line turns remote control on, or shows it.
func IsRemoteControl(line string) bool {
	name, args, ok := ParseSlash(line)
	return ok && canonicalName(name) == "remote-control" && args != "off"
}

// registerFleet adds the commands about background sessions.
func (r *Router) registerFleet() {
	r.register(CommandSpec{
		Name:        "remote-control",
		ArgHint:     "[off]",
		Description: "go on with this session from your phone (also /rc)",
	}, onSession(r.opts.Conversation.RemoteControl))
	r.register(CommandSpec{
		Name:        "bg",
		ArgHint:     "[instruction]",
		Description: "go on in the background and leave (also ← twice)",
	}, onSession(r.opts.Conversation.Background))
	r.register(CommandSpec{
		Name:        "stop",
		Description: "end this background session; opening it starts it again",
	}, inBackground(r.opts.Conversation.Stop))
	r.register(CommandSpec{
		Name:        "limits",
		ArgHint:     "[steps=n|input=n|output=n|cost=$|time=30m]",
		Description: "show or change how much this background session may use",
	}, inBackground(r.opts.Conversation.Limits))
}

// inBackground is a command that only a session in the background has.
func inBackground(run func(context.Context, string) (string, error)) handlerFunc {
	if run == nil {
		return func(context.Context, string) (string, error) {
			return "", errors.New("only for a session in the background; /bg moves this one there")
		}
	}
	return onSession(run)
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
