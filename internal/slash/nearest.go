package slash

import (
	_ "embed"
	"maps"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// guide is how kode works, for its user and for the model that is asked about it.
//
//go:embed guide.md
var guide string

// elsewhere are commands of other agents, with what does the same here.
var elsewhere = map[string]string{
	"usage": "/cost", "stats": "/cost", "status": "/doctor", "sandbox": "/doctor", "review": "/challenge", "security-review": "/challenge",
	"login": "/provider", "logout": "/provider", "new": "/clear", "reset": "/clear", "continue": "/resume", "undo": "/rewind", "checkpoint": "/rewind",
	"skills": "/ and the name of a skill: / alone lists them after the commands, and /doctor tells of those left out", "settings": "/config", "allowed-tools": "/permissions", "todos": "ctrl+t", "plan": "shift+tab", "summarize": "/compact", "models": "/model",
}

// glued is the longest command that name begins with, for one typed without the space
// before what it is about.
func (r *Router) glued(name string) (command string) {
	for c := range r.commands {
		if len(c) >= 3 && len(c) > len(command) && len(name) > len(c)+1 && strings.HasPrefix(name, c) {
			command = c
		}
	}
	return command
}

// unknownCommand is the answer to a name that no command has, with the one that was
// probably meant.
func (r *Router) unknownCommand(name string) string {
	hint := "/help lists them"
	if here := elsewhere[name]; here != "" {
		hint = "here it is " + here
	} else if meant := config.Nearest(name, append(slices.Sorted(maps.Keys(r.commands)), "quit")); meant != "" {
		hint = "did you mean /" + meant + "?"
	} else if command := r.glued(name); command != "" {
		hint = "did you mean /" + command + " " + name[len(command):] + "?"
	}
	return "unknown command /" + name + " (" + hint + ")"
}
