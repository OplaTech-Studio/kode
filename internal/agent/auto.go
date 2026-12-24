package agent

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// notNamed ends the reason auto mode gives a model for refusing, without a
// question to the user, what the model can do another way.
const notNamed = "; auto mode does not ask about a place the user has not named. " +
	"Stay in the workspace and put temporary files in $TMPDIR. If the task needs this, say so in your answer"

// maxUserWords bounds the text userNamed searches; the newest is kept.
const maxUserWords = 64 << 10

// UserSaid notes text that the user typed. Auto mode asks before a command
// leaves the workspace only for a place that the user has named, and refuses
// the others, so that a model on a wrong track does not interrupt the user.
// Pass only what a person typed, never what a file or a tool said.
func (a *Authorizer) UserSaid(text string) {
	if a == nil {
		return
	}
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	a.session.said = textutil.TailUTF8(a.session.said+"\n"+strings.ToLower(text), maxUserWords)
}

// AutoRead judges a file outside the workspace that a file tool wants to read:
// allow when auto mode reads it unasked, a reason when it refuses to, and
// neither when a person has to decide.
func (a *Authorizer) AutoRead(path string) (allow bool, refusal string) {
	if a.Mode() != ModeAuto {
		return false, ""
	}
	if newPathChecker(a).systemReadOK(path, useRead, false) {
		return true, ""
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	if userNamed(a.session.said, path, a.userHome) {
		return false, ""
	}
	return false, path + " is outside the workspace" + notNamed
}

// userNamed reports whether said, in lower case, names path or a directory on
// the way to it as a word of its own. The home directory, which every path
// below it shares, does not count.
func userNamed(said, path, home string) bool {
	if rel, ok := pathguard.LexicalRel(home, filepath.Clean(path)); ok && filepath.IsAbs(path) {
		path = rel
	}
	return slices.ContainsFunc(strings.Split(strings.ToLower(path), "/"), func(name string) bool {
		return len(name) > 2 && hasWord(said, name)
	})
}

func hasWord(text, word string) bool {
	inWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	for {
		i := strings.Index(text, word)
		if i < 0 {
			return false
		}
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after, _ := utf8.DecodeRuneInString(text[i+len(word):])
		if !inWord(before) && !inWord(after) {
			return true
		}
		text = text[i+len(word):]
	}
}

// packageTrees hold the downloaded source of dependencies, below the home
// directory.
var packageTrees = []string{"go/pkg/mod", ".cargo/registry"}

func (c *pathChecker) inPackages(s string) bool {
	at, err := c.guard.Locate(s) // a relative s starts in the workspace
	if err != nil {
		return false
	}
	return slices.ContainsFunc(packageTrees, func(tree string) bool {
		g, err := pathguard.New(filepath.Join(c.home, tree), "")
		if err != nil {
			return false
		}
		loc, err := g.Locate(at.Abs)
		return err == nil && loc.InWorktree
	})
}

// autoPlan decides about a command that the sandbox contains. plan is nil when
// a person has to: why says what for, and network whether it needs that.
func (e *evaluation) autoPlan(prog *syntax.File, nearDeny string, direct []string) (plan *ShellPlan, why string, network bool) {
	e.created = false // review reads the command from the start again
	why, network = e.review(prog, 0)
	switch {
	case nearDeny != "":
	case why == "":
		return &ShellPlan{Decision: DecisionAllow, DirectArgv: direct}, "", false
	case e.refuse:
		return &ShellPlan{Decision: DecisionDeny, Reason: why + notNamed}, why, false
	}
	return nil, why, network
}

// hasRules reports whether the user or the project set rules, which a command
// that starts others could get around. Without any, the sandbox contains what
// find and xargs run, as it does for a script. What still asks is a deletion
// of whatever they find, and a shell or an interpreter, whose code the path
// checks do not see there.
func (e *evaluation) hasRules() bool { return e.hasDeny() || len(e.ask) > 0 }

var deleters = map[string]bool{"rm": true, "rmdir": true, "unlink": true, "shred": true, "srm": true, "trash": true}

func startsRisk(name string) bool { return deleters[normCmd(name)] || interpreters[normCmd(name)] }

func findRisks(argv []string) bool {
	for i, a := range argv[1:] {
		if a == "-delete" || strings.HasPrefix(argv[i], "-exec") && startsRisk(a) {
			return true
		}
	}
	return false
}

// xargsCommand returns the command that xargs runs, "echo" when none is given.
func xargsCommand(argv []string) ([]string, bool) {
	if normCmd(argv[0]) != "xargs" {
		return nil, false
	}
	n, ok := wrappers["xargs"].opts.leading(argv[1:])
	if !ok {
		return nil, false
	}
	if n+1 == len(argv) {
		return []string{"echo"}, true
	}
	return argv[n+1:], true
}

// patternCmd is a command whose first operand is a pattern or a program and
// not a file, unless an option gave it.
type patternCmd struct {
	pattern, file string // options that give it in the next word, and in a file
	valued        string // other options whose value is no file
	onlyFiles     bool   // no operand is a pattern
}

var patternCmds = map[string]patternCmd{
	"grep": {pattern: "-e --regexp", file: "-f --file", valued: "-A -B -C -m -d -D"}, "egrep": {pattern: "-e --regexp", file: "-f --file", valued: "-A -B -C -m"}, "fgrep": {pattern: "-e --regexp", file: "-f --file", valued: "-A -B -C -m"},
	"rg":  {pattern: "-e --regexp", file: "-f --file", valued: "-A -B -C -m -g -t -T -r -j -d --glob --type --type-not --max-count --max-depth --replace --sort"},
	"sed": {pattern: "-e --expression", file: "-f --file"},
	"awk": {file: "-f --file", valued: "-F -v"}, "gawk": {file: "-f --file", valued: "-F -v"}, "mawk": {file: "-f", valued: "-F -v"},
	"cut": {valued: "-d", onlyFiles: true}, "sort": {valued: "-t -k", onlyFiles: true},
}

// textCmds work on their operands as text and open none.
var textCmds = map[string]bool{"tr": true, "basename": true, "dirname": true}

// skipPattern marks the pattern of a search command as no path: "/api/v1" and
// "/start/,/end/p" are not files.
func skipPattern(call *syntax.CallExpr, skip map[*syntax.Word]bool) {
	args := call.Args
	name, _ := literalText(args[0])
	if normCmd(name) == "git" && len(args) > 1 && args[1].Lit() == "grep" {
		name, args = "grep", args[1:]
	}
	if normCmd(name) == "go" && len(args) > 1 && args[1].Lit() == "test" {
		skipValues(args[2:], skip, "-run -skip -bench -fuzz")
		return
	}
	if textCmds[normCmd(name)] {
		for _, w := range args[1:] {
			skip[w] = true
		}
		return
	}
	cmd, ok := patternCmds[normCmd(name)]
	if !ok {
		return
	}
	given, options := cmd.onlyFiles, true
	for i := 1; i < len(args); i++ {
		text, ok := literalText(args[i])
		switch {
		case !ok:
			return
		case options && text == "--":
			options = false
		case options && len(text) > 1 && text[0] == '-':
			option := text
			if text[1] != '-' {
				option = "-" + text[len(text)-1:] // "-rnf x" is "-r -n -f x"
			}
			switch {
			case text[1] != '-' && isOption(cmd.pattern+" "+cmd.valued, text[:2]) && len(text) > 2:
				skip[args[i]] = true // the value is in the same word
				given = given || isOption(cmd.pattern, text[:2])
			case isOption(cmd.pattern, option):
				given = true
				if i++; i < len(args) {
					skip[args[i]] = true
				}
			case isOption(cmd.file, option):
				given = true
				i++
			case isOption(cmd.valued, option):
				if i++; i < len(args) {
					skip[args[i]] = true
				}
			}
		case !given:
			skip[args[i]] = true
			return
		default:
			return
		}
	}
}

func skipValues(args []*syntax.Word, skip map[*syntax.Word]bool, options string) {
	for i, w := range args {
		name, _, attached := strings.Cut(w.Lit(), "=")
		if name == "" { // quoted: the option is the first part
			text, _ := literalText(w)
			name, _, attached = strings.Cut(text, "=")
		}
		switch {
		case !isOption(options, name):
		case attached:
			skip[w] = true
		case i+1 < len(args):
			skip[args[i+1]] = true
		}
	}
}

func isOption(options, text string) bool {
	return slices.Contains(strings.Fields(options), text)
}
