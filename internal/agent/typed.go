package agent

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// Typed is what an agent has typed into a program in a terminal.
type Typed struct {
	Before string // what was typed until now, enter as a line break
	New    string // what is typed now
	// Unsure says that the program may not have what was typed as it was typed: a key moved
	// in the line, took one from a history or completed a word.
	Unsure bool
	// Hidden says that the sandbox keeps from the program all that deny_paths forbids, and
	// Open names what it does not keep from one that it was to keep it from.
	Hidden bool
	Open   string
}

// EvaluateTyped says what the rules of the user have to say about what is typed into a
// program. It may be a shell, so all that was typed is read as one script: what they forbid
// as a command is forbidden there, and what they want to be asked about is asked. Where kode
// cannot tell, it asks too (ShellPlan.Unsure), as it does for a command that it cannot read:
// a rule that holds only for what kode understands is none. Without rules there is nothing
// to hold.
//
// ponytail: what a program other than a shell does with a text that a shell could read is
// not known here. In bypass mode neither is a name that a shell puts together from a
// variable, a pattern or an alias, there as in a command.
func (a *Authorizer) EvaluateTyped(t Typed) (decided ShellPlan) {
	if a.readOnly {
		return ShellPlan{Decision: DecisionDeny, Reason: "a read-only sub-agent types into no program"}
	}
	defer a.keepInBounds(&decided)
	var looks []GitLook
	defer func() { decided.GitLooks = looks }()
	ask := func(reason string) ShellPlan { return ShellPlan{Decision: DecisionAsk, Reason: reason} }
	read := a.readTyped(t)
	if read.whole && !t.Unsure && t.Open == "" && strings.TrimSpace(t.New) == "" {
		return ShellPlan{Decision: DecisionAllow} // enter alone: what stands there had its answer
	}
	unclear := false
	if len(read.fresh) > 0 {
		e := a.newEvaluation(&syntax.File{Stmts: slices.Concat(read.dirs, read.fresh)})
		e.mode, e.moved = ModeBypass, len(read.dirs) > 0
		now := &syntax.File{Stmts: read.fresh}
		denied, near := e.scanRules(now)
		if denied != "" {
			return ShellPlan{Decision: DecisionDeny, Reason: denied}
		}
		if e.guardsReads() {
			looks, _ = e.gitLooks(now, []string{a.worktreeRoot}, 0)
		}
		if plan := e.unasked(now, near, a.userHome); plan.Decision != DecisionAllow {
			plan.NeedsNetwork = false // the program has it or not since its start
			return plan
		}
		nearly := near != "" && (!t.Hidden || !pathsUnclear[near])
		unclear = a.Mode() != ModeBypass && (nearly || e.hasRules() && hidesName(now))
	}
	rules, line := a.typedRules(t.Hidden), t.Before[lineStart(t.Before):]+t.New
	if why := cmp.Or(rules.namedIn(line), rules.namedIn(noQuotes.Replace(line))); why != "" {
		return ask(why)
	}
	if !read.whole && wipesPlace(line, a.userHome) {
		return ask("it deletes a whole place with all that is in it")
	}
	unsure := ""
	switch {
	case t.Open != "":
		unsure = "deny_paths forbids " + t.Open + ", which the sandbox does not hide from it, as that came after its start"
	case rules.none():
	case read.failed:
		unsure = "kode cannot read it as a command, so it may be what a rule of yours is about"
	case t.Unsure || takesHistory.MatchString(line):
		unsure = "kode cannot tell which line the program gets, so it may be what a rule of yours is about"
	case unclear:
		unsure = "it runs or reads something whose name kode cannot tell, so it may be what a rule of yours is about"
	}
	if unsure == "" {
		return ShellPlan{Decision: DecisionAllow}
	}
	return ShellPlan{Decision: DecisionAsk, Reason: unsure, Unsure: true}
}

// typedScript is what was typed, read as the script of a shell.
type typedScript struct {
	dirs  []*syntax.Stmt // what may have changed the directory before
	fresh []*syntax.Stmt // what ends in the line of now or after it
	// whole says that all that was typed is one script, and failed that not even the line
	// of now is.
	whole, failed bool
}

// readTyped reads all of it, and where something of it is no script, as after a visit to
// another program, each line for itself.
func (a *Authorizer) readTyped(t Typed) (read typedScript) {
	start := lineStart(t.Before)
	if prog, err := parseCommand(a.shell, t.Before+t.New); err == nil {
		at := slices.IndexFunc(prog.Stmts, func(s *syntax.Stmt) bool { return int(s.End().Offset()) > start })
		if at < 0 {
			at = len(prog.Stmts)
		}
		read = typedScript{dirs: prog.Stmts[:at:at], fresh: prog.Stmts[at:], whole: true}
	} else {
		for line := range strings.Lines(t.Before[:start]) {
			if prog, err := parseCommand(a.shell, line); err == nil {
				read.dirs = append(read.dirs, prog.Stmts...)
			}
		}
		if prog, err := parseCommand(a.shell, t.Before[start:]+t.New); err == nil {
			read.fresh = prog.Stmts
		} else {
			read.failed = true
		}
	}
	read.dirs = slices.DeleteFunc(read.dirs, func(s *syntax.Stmt) bool {
		return !anyCall(s, changesDir)
	})
	return read
}

func anyCall(n syntax.Node, is func(*syntax.CallExpr) bool) (found bool) {
	syntax.Walk(n, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		found = found || ok && len(call.Args) > 0 && is(call)
		return !found
	})
	return found
}

// hidesName reports whether a command of prog has a name that only the shell can tell.
func hidesName(prog *syntax.File) bool {
	return anyCall(prog, func(call *syntax.CallExpr) bool { return readCall(call.Args).nameHidden() })
}

// lineStart is where the line begins that text ends in, with the lines that go on in it.
func lineStart(text string) int {
	for end := len(text); ; {
		end = strings.LastIndexByte(text[:end], '\n')
		if end < 0 {
			return 0
		}
		if before := text[:end]; (end-len(strings.TrimRight(before, "\\")))%2 == 0 {
			return end + 1
		}
	}
}

var (
	// takesHistory is what a shell puts earlier words in for: !! and !$, ^old^new, and the
	// commands fc, r and history.
	takesHistory = regexp.MustCompile(`![^\s=(]|(?:^|\n)\^|(?:^|[\n;&|({])\s*(?:fc|r|history)(?:\s|$)`)
	noQuotes     = strings.NewReplacer("\\\n", "", "\\", "", "'", "", `"`, "")
	// betweenWords is what stands between the words of a line, in a shell or elsewhere.
	betweenWords = regexp.MustCompile("[\\s\"'`(){}\\[\\];|&<>=,]+")
)

// wipesPlace is wipes for a line that is no script.
func wipesPlace(line, home string) bool {
	words := betweenWords.Split(line, -1)
	at := slices.IndexFunc(words, func(w string) bool { return deleters[normCmd(w)] })
	return at >= 0 && slices.ContainsFunc(words[at+1:], func(w string) bool { return isWholePlace(w, home) })
}

// typedRules are the rules that what is typed is looked through for, word by word.
type typedRules struct {
	commands      [][]string
	paths, bounds []string
}

func (a *Authorizer) typedRules(hidden bool) (r typedRules) {
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	r.commands = slices.Concat(a.session.denyRules, a.extraDeny, a.session.askRules)
	r.bounds = a.bounds.Forbidden
	if !hidden {
		r.paths = a.session.denyPaths
	}
	return r
}

func (r typedRules) none() bool { return len(r.commands)+len(r.paths)+len(r.bounds) == 0 }

// namedIn says which rule has its words in text, or the name of its path.
func (r typedRules) namedIn(text string) string {
	words := betweenWords.Split(foldName(text), -1)
	for i, w := range words {
		words[i] = w[strings.LastIndexByte(w, '/')+1:]
	}
	for _, rule := range r.commands {
		if _, _, paren := cutParenRule(rule[0]); !paren && inOrder(words, rule) {
			return "it has the words of the rule \"" + strings.Join(rule, " ") + "\""
		}
	}
	for i, p := range slices.Concat(r.bounds, r.paths) {
		if name := ruleName(p); name != "" && strings.Contains(foldName(text), foldName(name)) {
			why := "it names " + name + ", as the rule " + p + " does"
			if i < len(r.bounds) {
				why = OutOfBounds + ": " + why
			}
			return why
		}
	}
	return ""
}

// inOrder reports whether the words of a rule stand among words, one after the other.
func inOrder(words, rule []string) bool {
	for _, want := range rule {
		want = foldName(want[strings.LastIndexByte(want, '/')+1:])
		if want == "" || want == "*" {
			continue
		}
		at := slices.Index(words, want)
		if at < 0 {
			return false
		}
		words = words[at+1:]
	}
	return true
}

// ruleName is the last part of a path rule that is no pattern.
func ruleName(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for _, part := range slices.Backward(parts) {
		if part != "" && part != "~" && !strings.ContainsAny(part, "*?[{") {
			return part
		}
		if name := strings.Trim(part, "*?"); len(name) > 2 && !strings.ContainsAny(name, "*?[{") {
			return name // such as .pem of *.pem
		}
	}
	return ""
}

// bareShell is a shell that a person would type into: no script and no command with it.
var bareShell = regexp.MustCompile(`^(?:exec\s+)?(?:/\S*/)?(?:zsh|bash|sh|dash|ksh|fish)(?:\s+-[abd-zA-Z]+)*$`)

// EvaluateInTerminal is EvaluateShell for a program that gets a terminal. As a command, a
// shell without a script reads one that nobody sees, which auto mode refuses. In a terminal
// it gets what is typed, and that is held to the rules line by line, see EvaluateTyped.
func (a *Authorizer) EvaluateInTerminal(cmd string) ShellPlan {
	plan := a.EvaluateShell(cmd)
	if plan.Decision != DecisionDeny || a.Mode() != ModeAuto || !bareShell.MatchString(strings.TrimSpace(cmd)) {
		return plan
	}
	if rules := a.EvaluateTyped(Typed{New: cmd + "\n"}); rules.Decision != DecisionAllow {
		return rules
	}
	return ShellPlan{Decision: DecisionAllow}
}
