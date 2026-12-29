package slash

import (
	_ "embed"
	"maps"
	"slices"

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
	"settings": "/config", "allowed-tools": "/permissions", "todos": "ctrl+t", "plan": "shift+tab", "summarize": "/compact", "models": "/model",
}

// unknownCommand is the answer to a name that no command has, with the one that was
// probably meant.
func (r *Router) unknownCommand(name string) string {
	hint := "/help lists them"
	if here := elsewhere[name]; here != "" {
		hint = "here it is " + here
	} else if meant := config.Nearest(name, append(slices.Sorted(maps.Keys(r.commands)), "quit")); meant != "" {
		hint = "did you mean /" + meant + "?"
	}
	return "unknown command /" + name + " (" + hint + ")"
}
