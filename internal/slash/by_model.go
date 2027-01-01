package slash

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// What a user can do with a command they can also ask for in their own words: the model then gives
// the line that they would have typed, and it goes through the same router.

// Grant says who decides that a command runs which the model gives.
type Grant int

const (
	// Unsorted is for words that the command does not have. They run for nobody.
	Unsorted Grant = iota
	// OnlyUser has to type it: it gives rights or keys away, or throws away what nobody can bring back.
	OnlyUser
	// OtherTool is for what the model has a better way to do.
	OtherTool
	// WithYes runs after the yes of a person, and of no rule and no second model.
	WithYes
	// Free changes no more than this session. It runs in a turn in which the user has written; in
	// one that began by itself, as at night, a text in a file could have asked for it.
	Free
	// Shows changes nothing.
	Shows
)

// Ruling is the Grant of a line with its reason: why only the user gives it, which way the model
// takes instead, or what a yes means.
type Ruling struct {
	Grant Grant
	Why   string
}

// maxModelLine is how long a line of the model may be, so that a question shows all of it.
const maxModelLine = 400

type byModelKey struct{}

// ByModel marks a command as one that the model gives.
func ByModel(ctx context.Context) context.Context {
	return context.WithValue(ctx, byModelKey{}, true)
}

// IsByModel reports whether the model gives the command that ctx is for.
func IsByModel(ctx context.Context) bool { return ctx.Value(byModelKey{}) != nil }

// RuleFor says how a line of the model stands, and returns it as it is then to run: one command, by
// its own name, with single blanks.
func (r *Router) RuleFor(ctx context.Context, line string) (clean string, rule Ruling) {
	odd := strings.ContainsFunc(line, func(c rune) bool { return !unicode.IsPrint(c) })
	if odd || !utf8.ValidString(line) || utf8.RuneCountInString(line) > maxModelLine {
		return "", Ruling{Why: fmt.Sprintf("a command is one line of at most %d characters, without control characters", maxModelLine)}
	}
	line = strings.Join(strings.Fields(line), " ")
	if !strings.HasPrefix(line, "/") {
		line = "/" + line
	}
	name, args, _ := ParseSlash(line)
	name = cmp.Or(canonicalName(name), "help")
	clean = strings.TrimSpace("/" + name + " " + args)
	w, ours := ways[name]
	switch {
	case ours && w.model != nil:
		rule = w.model(ctx, r, args)
	case r.opts.Skills != nil && slices.ContainsFunc(r.opts.Skills.SlashSpecs(), func(s CommandSpec) bool { return strings.EqualFold(s.Name, name) }):
		return clean, Ruling{OtherTool, "it is a skill: load it with the tool skill"}
	case r.knows(name):
		return clean, Ruling{OnlyUser, "its text would count as a message of theirs"}
	}
	if rule.Grant == Unsorted && rule.Why == "" {
		if rule.Why = r.unknownCommand(name); ours {
			rule.Why = strings.TrimSpace("/" + name + " takes " + cmp.Or(r.commands[name].spec.ArgHint, "no words"))
		}
	}
	return clean, rule
}

// RunsAfterTurn reports whether a line of the model waits until its turn has ended: the turn must
// not see what it changes, or it opens something on the screen or leaves the session.
func (r *Router) RunsAfterTurn(line string, background bool) bool {
	w, args := wayOf(line)
	return w.screen != nil && w.screen(args) || !r.NeedNotWait(line, background)
}

func anyWay(rule Ruling) func(context.Context, *Router, string) Ruling {
	return func(context.Context, *Router, string) Ruling { return rule }
}

// byVerb rules by the first word, "" for none. One that is not there is Unsorted.
func byVerb(rules map[string]Ruling) func(context.Context, *Router, string) Ruling {
	return func(_ context.Context, _ *Router, args string) Ruling {
		verb, _, _ := strings.Cut(args, " ")
		return rules[strings.ToLower(verb)]
	}
}

func beginsWork(args string) Ruling {
	if args == "" {
		return Ruling{}
	}
	return Ruling{OtherTool, "begin it with the tool start_mode"}
}

func ruleRename(_ context.Context, _ *Router, args string) Ruling {
	if args == "" {
		return Ruling{Why: "say the new name too: /rename <name>"}
	}
	return Ruling{Grant: Free}
}

func ruleExport(ctx context.Context, r *Router, args string) Ruling {
	if r.opts.Conversation.MayExport == nil {
		return Ruling{Grant: Free} // the command itself says that there is nothing to export
	}
	return r.opts.Conversation.MayExport(ctx, args)
}

// ruleModel lets the session change to a model that the user has set up and that costs no more.
// How much it thinks costs more too, but that is what was asked for, and it ends with the session.
func ruleModel(_ context.Context, r *Router, args string) Ruling {
	if args == "" || r.opts.Models == nil {
		return shows
	}
	name, _, _ := strings.Cut(args, " ")
	snap := r.opts.Models.ModelsSnapshot()
	models := r.configuredModels(snap)
	to, ok := findModel(models, name)
	if !ok {
		names := make([]string, len(models))
		for i, m := range models {
			names[i] = ui.TermSafe(m.Model)
		}
		return Ruling{OnlyUser, "a model that is not set up needs them; set up are " + strings.Join(names, ", ")}
	}
	now, then := snap.Main.Pricing, to.Pricing
	switch {
	case to.Same(snap.Main):
	case !priced(now) || !priced(then):
		return Ruling{WithYes, "The price of one of the two is not known: " + priceOf(snap.Main) + "; " + priceOf(to) + "."}
	case then.InputPer1M > now.InputPer1M, then.OutputPer1M > now.OutputPer1M, cached(then) > cached(now):
		return Ruling{WithYes, "It costs more: " + priceOf(snap.Main) + "; " + priceOf(to) + "."}
	}
	return Ruling{Grant: Free}
}

func priced(p config.ModelPricing) bool { return p.InputPer1M > 0 && p.OutputPer1M > 0 }

// cached is what input from the prompt cache costs, which is most of what an agent sends.
func cached(p config.ModelPricing) float64 { return cmp.Or(p.CachedPer1M, p.InputPer1M) }

// priceOf is the name of a model and what it costs.
func priceOf(m config.ModelSpec) string {
	return ui.TermSafe(m.Model) + " " + cmp.Or(formatPrice(m.Pricing), "without a known price")
}

func ruleLimits(_ context.Context, r *Router, args string) Ruling {
	if args == "" {
		return shows
	}
	if loosens := r.opts.Conversation.LoosensLimits; loosens != nil && loosens(args) {
		return Ruling{WithYes, "This session may use more than now."}
	}
	return Ruling{Grant: Free}
}

// ruleConfig goes by the setting: one that says nothing about it needs a yes.
func ruleConfig(_ context.Context, r *Router, args string) Ruling {
	if args == "" {
		return shows
	}
	key, value, sets := strings.Cut(args, "=")
	i := slices.IndexFunc(r.opts.Settings, func(s Setting) bool { return s.called(strings.ToLower(strings.TrimSpace(key))) })
	if i < 0 || !sets {
		return Ruling{Why: "say it as /config key=value; /config alone lists the keys"}
	}
	s := r.opts.Settings[i]
	if s.Grant != Unsorted {
		return Ruling{s.Grant, "it changes what kode may do"}
	}
	c, ok := s.choice(value)
	if !ok {
		return Ruling{Why: "usage: " + s.usage()}
	}
	return Ruling{WithYes, s.Label + ": " + c.shown() + ", " + c.Does + ". It stays in your settings."}
}

func ruleSwarm(_ context.Context, _ *Router, args string) Ruling {
	switch verb, rest, _ := strings.Cut(args, " "); {
	case verb == "", verb == "status", rest == "" && verb == "board":
		return shows
	case verb == "stop", rest == "" && verb == "pause":
		return free
	case verb == "resume":
		return Ruling{WithYes, "The team goes on, and spends money up to its limits."}
	}
	return beginsWork(args)
}

func ruleTeamwork(_ context.Context, _ *Router, args string) Ruling {
	verb, _, _ := strings.Cut(args, " ")
	switch {
	case args == "board", bareVerb(args, "", "status"):
		return shows
	case bareVerb(args, "pause"):
		return free
	case bareVerb(args, "resume"):
		return Ruling{WithYes, "The project goes on, and spends money up to its limits."}
	case slices.Contains([]string{"raise", "accept", "revise", "cancel"}, verb):
		return Ruling{WithYes, "It is your decision about the project of /teamwork."}
	}
	return beginsWork(args)
}

func ruleResume(_ context.Context, _ *Router, args string) Ruling {
	switch verb, _, _ := strings.Cut(args, " "); strings.ToLower(verb) {
	case "", "search":
		return shows
	case "delete":
		return Ruling{OnlyUser, "a deleted session is gone"}
	}
	return Ruling{WithYes, "You leave this conversation, which stays saved, for that one."}
}

func ruleWorktrees(_ context.Context, _ *Router, args string) Ruling {
	verb, name, _ := strings.Cut(args, " ")
	switch {
	case name == "":
		return shows
	case strings.EqualFold(verb, "apply"), strings.EqualFold(verb, "commits"):
		return Ruling{WithYes, "It brings the work of a task into your files."}
	case strings.EqualFold(verb, "remove"):
		return Ruling{OnlyUser, "the work in it is gone then"}
	}
	return Ruling{}
}
