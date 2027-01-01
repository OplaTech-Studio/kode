package slash

import (
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

// way is how a command stands to a turn that runs while it is typed.
type way struct {
	// atOnce says for which arguments it is answered beside the turn: it asks no model then, and
	// changes nothing that the turn works with. nil is for none, and it waits for the end.
	atOnce func(args string) bool
	// asks says for which arguments it opens its list to choose from, or a view, beside a turn as
	// well, as a permission does. Otherwise it answers with text.
	asks func(args string) bool
	// leaves is for one that in a session in the background only ends or leaves it, at any time.
	leaves bool
	// apart is for one that has nothing to do with the conversation: while it waits, what is said
	// after it goes to the model. The others keep their place among the messages.
	apart bool
	// afar is for one that does its work without a terminal that shows it, so that it can come from
	// another device or the view of the sessions. Of the others nobody would see the answer.
	afar bool
}

// ways has every command of kode, so that each new one has to say which way it goes.
var ways = map[string]way{
	"help": {atOnce: anyArgs}, "cost": {atOnce: anyArgs, afar: true}, "context": {atOnce: anyArgs, afar: true}, "doctor": {atOnce: anyArgs}, "cwd": {atOnce: anyArgs},
	ui.TasksCommand: {atOnce: anyArgs}, "bashes": {atOnce: anyArgs}, ui.AsideCommand: {atOnce: anyArgs}, "export": {atOnce: anyArgs},
	"copy":  {atOnce: anyArgs, asks: anyArgs},
	"model": {atOnce: anyArgs, asks: anyArgs}, "effort": {atOnce: anyArgs, asks: anyArgs}, // a provider that does not answer is what one switches away from
	"permissions": {atOnce: anyArgs, asks: anyArgs}, "rename": {atOnce: anyArgs, asks: anyArgs},
	// The tools that the session has stay as they are until /clear, whatever its servers do.
	"mcp": {atOnce: anyArgs, asks: anyArgs}, "lsp": {atOnce: anyArgs}, "debug": {atOnce: anyArgs},
	"memory": {atOnce: onlyVerbs("list", "status", "facts", "sync", "graph"), asks: onlyVerbs("facts", "graph"), apart: true},
	"agents": {atOnce: onlyVerbs("list", "show", "preview"), apart: true}, "limits": {atOnce: anyArgs},
	"config":   {atOnce: anyArgs, asks: anyArgs, apart: true}, // but see Setting.Waits
	"provider": {apart: true}, "import": {apart: true}, "setup": {apart: true}, "tui": {apart: true},
	"artifacts": {atOnce: anyArgs, asks: anyArgs}, "diff": {atOnce: anyArgs, asks: anyArgs}, // what is decided there waits
	// A team is paused by taking it down and setting it up again, which a tool of its lead would get
	// in the way of, so that waits.
	"swarm": {atOnce: func(args string) bool {
		return bareVerb(args, "", "status", "board") || onlyVerbs("stop")(args) && args != ""
	}},
	"teamwork": {atOnce: func(args string) bool {
		return bareVerb(args, "", "status", "board", "pause") || onlyVerbs("raise", "cancel")(args) && args != ""
	}},
	"remote-control": {atOnce: anyArgs, asks: anyArgs},
	"bg":             {leaves: true}, "stop": {leaves: true}, "quit": {leaves: true},
	"recap": {atOnce: func(args string) bool { return args == "" || args == "all" }, afar: true},
	// These change the conversation or begin work in it.
	ui.GoalCommand: {atOnce: func(args string) bool { return args == "" }, afar: true},
	"compact":      {afar: true}, "init": {afar: true}, "challenge": {afar: true},
	"loop":  {atOnce: func(args string) bool { return args == "" || args == "stop" }, afar: true},
	"clear": {afar: true}, "resume": {}, "fork": {}, "rewind": {}, "worktrees": {},
}

func anyArgs(string) bool { return true }

// onlyVerbs is for no argument and for those that begin with one of the verbs.
func onlyVerbs(verbs ...string) func(args string) bool {
	return func(args string) bool {
		verb, _, _ := strings.Cut(args, " ")
		return args == "" || slices.Contains(verbs, verb)
	}
}

// bareVerb reports whether args is one of the verbs, alone or with the id of a run: with more words
// it is a goal that begins with that one.
func bareVerb(args string, verbs ...string) bool {
	verb, rest, _ := strings.Cut(args, " ")
	return slices.Contains(verbs, verb) && (rest == "" || strings.HasPrefix(rest, "tw-") && !strings.Contains(rest, " "))
}

func wayOf(line string) (w way, args string) {
	name, args, ok := ParseSlash(line)
	if !ok {
		return way{}, ""
	}
	return ways[canonicalName(name)], strings.ToLower(args)
}

// NeedNotWait reports whether line is a command that can answer while a turn runs, which one that
// nobody knows can as well. background says that the session is in the background.
func (r *Router) NeedNotWait(line string, background bool) bool {
	name, _, ok := ParseSlash(line)
	w, args := wayOf(line)
	switch {
	case !ok:
		return false
	case name == "": // the same as /help
		return true
	case w.leaves:
		return background && args == ""
	case w.atOnce == nil:
		return !r.knows(name)
	case canonicalName(name) == "config" && r.waitsToSet(args):
		return false
	}
	return w.atOnce(args)
}

// knows reports whether name is a command, a skill or a prompt of an MCP server.
func (r *Router) knows(name string) bool {
	return name == "" || IsBuiltin(name) || slices.ContainsFunc(r.Commands(), func(c CommandSpec) bool { return strings.EqualFold(c.Name, name) })
}

// OnlyAtTerminal returns the name of the command of kode that line is when it works only at the
// terminal of its session, or "", and with it the names of those that work from everywhere.
func OnlyAtTerminal(line string) (name string, others []string) {
	name, args, ok := ParseSlash(line)
	if ok && name == "loop" { // it sends its prompt as if it had been typed
		_, _, prompt := SplitLoop(args)
		return OnlyAtTerminal(prompt)
	}
	if !ok || !IsBuiltin(name) || ways[canonicalName(name)].afar {
		return "", nil
	}
	for other, w := range ways {
		if w.afar {
			others = append(others, other)
		}
	}
	slices.Sort(others)
	return name, others
}

// IsApart reports whether line is a command that a message behind it need not wait for.
func IsApart(line string) bool {
	w, _ := wayOf(line)
	return w.apart
}

// SplitLoop takes the arguments of /loop apart. runs is "" when there is no such word.
func SplitLoop(args string) (interval, runs, prompt string) {
	interval, prompt, _ = strings.Cut(strings.TrimSpace(args), " ")
	prompt = strings.TrimSpace(prompt)
	if word, rest, _ := strings.Cut(prompt, " "); strings.HasPrefix(word, "x") {
		if _, err := strconv.Atoi(word[1:]); err == nil {
			return interval, word[1:], strings.TrimSpace(rest)
		}
	}
	return interval, "", prompt
}
