package slash

import (
	"strings"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// way is how a command stands to a turn that runs while it is typed.
type way struct {
	// atOnce says for which arguments it is answered beside the turn: it asks no model then, and
	// changes nothing that the turn works with. nil is for none, and it waits for the end.
	atOnce func(args string) bool
	// asks is for one that opens its list to choose from beside a turn as well, as a permission
	// does. The others show it as text.
	asks bool
	// apart is for one that has nothing to do with the conversation: while it waits, what is said
	// after it goes to the model. The others keep their place among the messages.
	apart bool
}

// ways has every command of kode, so that each new one has to say which way it goes.
var ways = map[string]way{
	"help": {atOnce: anyArgs}, "cost": {atOnce: anyArgs}, "context": {atOnce: anyArgs}, "doctor": {atOnce: anyArgs}, "cwd": {atOnce: anyArgs},
	ui.TasksCommand: {atOnce: anyArgs}, "bashes": {atOnce: anyArgs}, ui.AsideCommand: {atOnce: anyArgs},
	"copy":  {atOnce: anyArgs, asks: true},
	"model": {atOnce: anyArgs, asks: true}, "effort": {atOnce: anyArgs, asks: true}, // a provider that does not answer is what one switches away from
	"mcp": {atOnce: onlyShows, apart: true}, "permissions": {atOnce: onlyShows, apart: true}, "lsp": {atOnce: onlyShows, apart: true},
	"debug": {atOnce: onlyShows, apart: true}, "limits": {atOnce: onlyShows, apart: true}, "memory": {atOnce: onlyShows, apart: true},
	"config": {apart: true}, "provider": {apart: true}, "setup": {apart: true}, "tui": {apart: true},
	"artifacts": {apart: true}, "diff": {apart: true}, "agents": {apart: true}, "rename": {apart: true}, "export": {},
	// These change the conversation or begin work in it.
	ui.GoalCommand: {atOnce: func(args string) bool { return args == "" }},
	"clear":        {}, "compact": {}, "resume": {}, "fork": {}, "rewind": {}, "worktrees": {}, "init": {}, "challenge": {},
	"loop": {}, "swarm": {}, "teamwork": {}, "bg": {}, "stop": {}, "quit": {},
}

func anyArgs(string) bool { return true }

func onlyShows(args string) bool { return args == "" || args == "list" || args == "status" }

func wayOf(line string) (w way, args string) {
	name, args, ok := ParseSlash(line)
	if !ok {
		return way{}, ""
	}
	return ways[canonicalName(name)], args
}

// NeedNotWait reports whether line is a command that can answer while a turn runs.
func NeedNotWait(line string) bool {
	w, args := wayOf(line)
	return w.atOnce != nil && w.atOnce(strings.ToLower(args))
}

// IsApart reports whether line is a command that a message behind it need not wait for.
func IsApart(line string) bool {
	w, _ := wayOf(line)
	return w.apart
}
