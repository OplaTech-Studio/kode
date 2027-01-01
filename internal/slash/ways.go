package slash

import (
	"context"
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
	// apart says for which arguments it has nothing to do with what is said after it, which goes to
	// the model then while it waits. The others keep their place among the messages: whoever turns
	// the sandbox on, or makes an agent, means the next message for the time after that.
	apart func(args string) bool
	// screen says for which arguments it opens something of its own on the screen or leaves the
	// session, which the model that gives it must not do in the middle of its turn.
	screen func(args string) bool
	// model says whether the model may give it, when the user asks for what it does.
	model func(ctx context.Context, r *Router, args string) Ruling
	// afar is for one that does its work without a terminal that shows it, so that it can come from
	// another device or the view of the sessions. Of the others nobody would see the answer.
	afar bool
}

// ways has every command of kode, so that each new one has to say which way it goes.
var ways = map[string]way{
	"help": {atOnce: anyArgs, model: anyWay(shows)}, "cost": {atOnce: anyArgs, afar: true, model: anyWay(shows)},
	"context": {atOnce: anyArgs, afar: true, model: anyWay(shows)}, "doctor": {atOnce: anyArgs, model: anyWay(shows)}, "cwd": {atOnce: anyArgs, model: anyWay(free)},
	ui.TasksCommand: {atOnce: anyArgs, model: anyWay(shows)}, "export": {atOnce: anyArgs, model: ruleExport},
	"bashes": {atOnce: anyArgs, model: func(_ context.Context, _ *Router, args string) Ruling {
		if verb, id, _ := strings.Cut(args, " "); id != "" || strings.EqualFold(verb, "kill") || strings.EqualFold(verb, "stop") {
			return Ruling{OtherTool, "use the tool bash_kill"}
		}
		return shows
	}},
	ui.AsideCommand: {atOnce: anyArgs, model: anyWay(Ruling{OtherTool, "answer it yourself"})},
	"copy":          {atOnce: anyArgs, asks: anyArgs, model: anyWay(free)},
	"model":         {atOnce: anyArgs, asks: anyArgs, model: ruleModel}, "effort": {atOnce: anyArgs, asks: anyArgs, model: anyWay(free)}, // a provider that does not answer is what one switches away from
	"permissions": {atOnce: anyArgs, asks: anyArgs, model: func(_ context.Context, _ *Router, args string) Ruling {
		if args == "" {
			return shows
		}
		return Ruling{OnlyUser, mayDo}
	}},
	"rename": {atOnce: anyArgs, asks: anyArgs, model: ruleRename},
	// The tools that the session has stay as they are until /clear, whatever its servers do.
	"mcp": {atOnce: anyArgs, asks: anyArgs, model: byVerb(map[string]Ruling{
		"": shows, "list": shows, "status": shows, "tools": shows, "reconnect": free, "restart": free,
		"enable": {WithYes, "Its tools are there from the next session on, until you turn it off."}, "disable": {WithYes, "Its tools are gone until you turn it on again."},
		"trust": {OnlyUser, mayDo}, "network": {OnlyUser, mayDo}, "untrust": {OnlyUser, mayDo}, "revoke": {OnlyUser, mayDo},
		"login": {OnlyUser, keysAreTheirs}, "auth": {OnlyUser, keysAreTheirs}, "logout": {OnlyUser, keysAreTheirs},
	})},
	"lsp":   {atOnce: anyArgs, model: byVerb(map[string]Ruling{"": shows, "restart": free})},
	"debug": {atOnce: anyArgs, model: byVerb(map[string]Ruling{"": shows, "status": shows, "stop": free})},
	"memory": {atOnce: onlyVerbs("list", "status", "facts", "sync", "graph"), asks: onlyVerbs("facts", "graph"), apart: onlyVerbs("connect", "disconnect"), model: byVerb(map[string]Ruling{
		"": shows, "facts": shows, "sync": shows, "graph": shows, "add": {WithYes, "Every session in this project begins with it."},
		"clear": {OnlyUser, "the notes are gone then"}, "connect": {OnlyUser, keysAreTheirs}, "disconnect": {OnlyUser, keysAreTheirs},
	})},
	"agents": {atOnce: onlyVerbs("list", "show", "preview"), model: byVerb(map[string]Ruling{
		"": shows, "list": shows, "show": shows, "preview": shows, "create": {OnlyUser, mayDo}, "new": {OnlyUser, mayDo}, "edit": {OnlyUser, mayDo},
		"trust": {OnlyUser, mayDo}, "untrust": {OnlyUser, mayDo},
	})},
	"limits": {atOnce: anyArgs, model: ruleLimits},
	"config": {atOnce: anyArgs, asks: anyArgs, model: ruleConfig}, // but see Setting.Waits
	// The list of /import asks by itself about all that it takes over.
	"import": {model: anyWay(free)}, "recap": {atOnce: func(args string) bool { return args == "" || args == "all" }, afar: true, model: byVerb(map[string]Ruling{"": shows, "all": shows, "allow": {OnlyUser, mayDo}})},
	"provider": {apart: anyArgs, model: anyWay(Ruling{OnlyUser, keysAreTheirs})}, "setup": {apart: anyArgs, model: anyWay(Ruling{OnlyUser, keysAreTheirs})},
	"tui":       {apart: anyArgs, model: anyWay(free)},
	"artifacts": {atOnce: anyArgs, asks: anyArgs, screen: anyArgs, model: anyWay(shows)}, "diff": {atOnce: anyArgs, asks: anyArgs, screen: anyArgs, model: anyWay(shows)}, // what is decided there waits
	// A team is paused by taking it down and setting it up again, which a tool of its lead would get
	// in the way of, so that waits.
	"swarm": {atOnce: func(args string) bool {
		return bareVerb(args, "", "status", "board") || onlyVerbs("stop")(args) && args != ""
	}, screen: isBoard, model: ruleSwarm},
	"teamwork": {atOnce: func(args string) bool {
		return bareVerb(args, "", "status", "board", "pause") || onlyVerbs("raise", "cancel")(args) && args != ""
	}, screen: isBoard, model: ruleTeamwork},
	"remote-control": {atOnce: anyArgs, asks: anyArgs, screen: func(args string) bool { return args == "" }, model: byVerb(map[string]Ruling{
		"": {WithYes, "Whoever signs in on that page acts as you on this computer. It shows a code for your phone."}, "off": {WithYes, "The page closes, also for somebody who is on it from another device."},
	})},
	"bg":   {leaves: true, screen: anyArgs, model: anyWay(Ruling{WithYes, "The session goes on without this terminal."})},
	"stop": {leaves: true, screen: anyArgs, model: anyWay(Ruling{WithYes, "This session in the background ends; opening it starts it again."})},
	"quit": {leaves: true, screen: anyArgs, model: anyWay(Ruling{WithYes, "kode ends; the conversation stays saved."})},
	// These change the conversation or begin work in it.
	ui.GoalCommand: {atOnce: func(args string) bool { return args == "" }, afar: true, model: func(_ context.Context, _ *Router, args string) Ruling {
		switch args {
		case "":
			return shows
		case "stop":
			return free
		case "resume":
			return Ruling{WithYes, "kode goes on with the goal by itself, turn after turn."}
		}
		return beginsWork(args)
	}},
	"study": {afar: true, model: func(_ context.Context, _ *Router, args string) Ruling {
		switch args {
		case "":
			return shows
		case "stop":
			return free
		}
		return beginsWork(args)
	}},
	"compact": {afar: true, model: anyWay(free)}, "init": {afar: true, model: anyWay(Ruling{OtherTool, "write AGENTS.md yourself"})},
	"challenge": {afar: true, model: anyWay(Ruling{OtherTool, "begin it with the tool start_mode"})},
	"loop": {atOnce: func(args string) bool { return args == "" || args == "stop" }, afar: true, model: func(_ context.Context, _ *Router, args string) Ruling {
		switch args {
		case "":
			return shows
		case "stop":
			return free
		case "resume":
			return Ruling{WithYes, "kode goes on with the loop by itself, run after run."}
		}
		return beginsWork(args)
	}},
	"clear":  {afar: true, model: anyWay(Ruling{OnlyUser, "it ends the conversation that you are in"})},
	"rewind": {model: anyWay(Ruling{OnlyUser, "it takes back files and parts of the conversation"})},
	"resume": {model: ruleResume}, "fork": {model: anyWay(free)}, "worktrees": {model: ruleWorktrees},
}

var free, shows = Ruling{Grant: Free}, Ruling{Grant: Shows}

const (
	mayDo         = "what kode may do is theirs to decide"
	keysAreTheirs = "keys and sign-ins are theirs alone"
)

func isBoard(args string) bool { return args == "board" }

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
	w, args := wayOf(line)
	return w.apart != nil && w.apart(args)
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
