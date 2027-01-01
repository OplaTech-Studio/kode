package agent

import (
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

func compilePrefixRules(raw []string) [][]string {
	var out [][]string
	for _, r := range raw {
		tokens := strings.Fields(r)
		if len(tokens) > 0 {
			out = append(out, tokens)
		}
	}
	return out
}

// foldName is the command name used for policy lookups. macOS volumes are
// case-insensitive by default, so "RM" runs /bin/rm there.
func foldName(s string) string {
	if runtime.GOOS == "darwin" {
		return strings.ToLower(s)
	}
	return s
}

// foldPath is the form read rules compare paths in. A composed and a
// decomposed accented name look the same and, on macOS, open the same file.
func foldPath(s string) string {
	// Nearly every path is ASCII, which the Unicode tables leave as foldName
	// does, many times more slowly; a search folds paths for every file.
	if !strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return foldName(s)
	}
	return norm.NFC.String(foldVolumeName(s))
}

// normCmd is the command name deny and ask rules compare: basename, folded.
func normCmd(s string) string {
	if s == "" {
		return ""
	}
	return foldName(filepath.Base(s))
}

// matchesAllowRule compares argv with allow rules token by token. Allow rules
// stay literal: argv[0] must equal the rule's command exactly.
func matchesAllowRule(argv []string, rules [][]string) bool {
	for _, rule := range rules {
		if len(argv) >= len(rule) && slices.Equal(argv[:len(rule)], rule) {
			return true
		}
	}
	return false
}

// argShape is a command line with flags reduced to a set, so that -rf, -fr and
// -r -f compare equal.
type argShape struct {
	flags map[string]bool
	pos   []string
}

func shapeOf(call []string) argShape {
	s := argShape{flags: map[string]bool{}}
	args, synonyms := call[1:], flagSynonyms[normCmd(call[0])]
	goFlags := goFlagTools[normCmd(call[0])]
	set := func(name string) {
		for long, short := range synonyms {
			if name == long || len(name) > 2 && strings.HasPrefix(long, name) {
				for _, c := range short {
					s.flags["-"+string(c)] = true
				}
				return
			}
		}
		s.flags[name] = true
	}
	for i, a := range args {
		switch {
		case a == "--":
			s.pos = append(s.pos, args[i+1:]...)
			return s
		case strings.HasPrefix(a, "--") || goFlags && len(a) > 2 && a[0] == '-':
			name, _, _ := strings.Cut(a, "=")
			set(name)
		case len(a) > 1 && a[0] == '-':
			for _, c := range a[1:] {
				set("-" + string(c))
			}
		default:
			s.pos = append(s.pos, a)
		}
	}
	return s
}

// goFlagTools spell their long options with one dash, so such a word is one
// option there and not a cluster of letters.
var goFlagTools = map[string]bool{
	"go": true, "terraform": true, "tofu": true, "packer": true, "nomad": true, "consul": true, "vault": true,
}

// matchShape compares argv with a deny or ask rule after normalising both.
// exact needs the rule's operands to be argv's first operands; near accepts
// them anywhere, in order ("rm -rf /tmp /" nearly matches "rm -rf /").
func matchShape(argv, rule []string) (exact, near bool) {
	if len(argv) == 0 || normCmd(argv[0]) != normCmd(rule[0]) {
		return false, false
	}
	want, got := shapeOf(rule), shapeOf(respellDashes(argv, rule))
	exact = true
	for f := range want.flags {
		if !got.flags[f] {
			if !resembles(f, got.flags) {
				return false, false
			}
			exact = false
		}
	}
	if len(got.pos) >= len(want.pos) && slices.Equal(got.pos[:len(want.pos)], want.pos) {
		return exact, true
	}
	rest := got.pos
	for _, w := range want.pos {
		i := slices.Index(rest, w)
		if i < 0 {
			return false, false
		}
		rest = rest[i+1:]
	}
	return false, true
}

// The long options that flagSynonyms and subcommandTools spell, as the
// commands take them.
const (
	flagForce     = "--force"
	flagRecursive = "--recursive"
	flagQuiet     = "--quiet"
	flagVerbose   = "--verbose"
)

// flagSynonyms spells options as the short ones they equal, abbreviated long
// options included, for the commands deny rules are most often written for.
// Everything else is caught by resembles.
var flagSynonyms = map[string]map[string]string{
	"rm":    {"-R": "r", flagRecursive: "r", flagForce: "f"},
	"cp":    {"-R": "r", "-a": "r", flagRecursive: "r", "--archive": "r", flagForce: "f"},
	"chmod": {flagRecursive: "R"},
	"chown": {flagRecursive: "R"},
	"chgrp": {flagRecursive: "R"},
	"git":   {"-D": "df", "--delete": "d", flagForce: "f"},
}

// respellDashes writes each option of argv that rule spells with the other
// number of dashes as rule does: Go's flag package, and terraform with it,
// read "-auto-approve" and "--auto-approve" alike.
func respellDashes(argv, rule []string) []string {
	out := slices.Clone(argv)
	for i := 1; i < len(out) && out[i] != "--"; i++ {
		name, _, _ := strings.Cut(out[i], "=")
		bare := strings.TrimLeft(name, "-")
		if len(bare) < 2 || bare == name {
			continue
		}
		for _, r := range rule[1:] {
			if spelt, _, _ := strings.Cut(r, "="); spelt != bare && strings.TrimLeft(spelt, "-") == bare {
				out[i] = spelt + out[i][len(name):]
			}
		}
	}
	return out
}

// noShortForm are long options whose first letter is another option of the
// program: "docker run -p" publishes a port and "git commit -a" adds files.
var noShortForm = map[string]bool{"amend": true, "privileged": true}

// resembles reports whether one of got could be flag f in another spelling: a
// short option and a long one with the same first letter, an abbreviated or
// extended long option, or the other case. Such a call asks.
func resembles(f string, got map[string]bool) bool {
	long := strings.HasPrefix(f, "--")
	f = strings.TrimLeft(f, "-")
	for g := range got {
		short, other := f, strings.TrimLeft(g, "-")
		if long && !strings.HasPrefix(g, "--") && noShortForm[f] {
			continue
		}
		if len(short) > len(other) {
			short, other = other, short
		}
		if short != "" && strings.EqualFold(other[:len(short)], short) {
			return true
		}
	}
	return false
}

// ruleViews returns argv followed by the command each wrapper runs, so that
// "sudo timeout 5 rm -rf /" is also seen as "timeout 5 rm -rf /" and "rm -rf /".
func ruleViews(argv []string) [][]string {
	if len(argv) == 0 {
		return nil
	}
	views := [][]string{argv}
	for v := argv; ; {
		inner, ok := unwrapLiberal(v)
		if !ok {
			return views
		}
		views = append(views, inner)
		v = inner
	}
}

// matchRules reports whether argv, or a command it wraps, exactly matches a
// rule; near is set when a rule matches loosely or its command appears later in
// argv, as in "foo rm -rf /".
func matchRules(argv []string, rules [][]string) (exact, near bool) {
	views := ruleViews(argv)
	for _, rule := range rules {
		for _, v := range views {
			e, n := matchShape(v, rule)
			if e {
				return true, true
			}
			near = near || n
		}
		for j := 1; j < len(argv) && !near; j++ {
			_, near = matchShape(argv[j:], rule)
		}
	}
	return false, near
}

// maxShellDepth bounds how many shell strings nested in one another
// ("sh -c 'bash -c ...'") are parsed and checked; deeper nesting asks.
const maxShellDepth = 3

// scanDeny checks every call in the AST, including those inside substitutions,
// subshells, loops and shell strings (sh -c, eval, a here-document fed to a
// shell), against the deny rules, and every word against deny_paths. near
// explains why the command must ask: a call nearly matches a rule, a word kode
// cannot read may complete one, a word names a denied path, or a shell string
// cannot be read, parsed, or is nested deeper than maxShellDepth.
func (e *evaluation) scanDeny(prog *syntax.File, depth int) (reason, near string) {
	if !e.hasDeny() && !e.forbids && len(e.ask) == 0 {
		return "", ""
	}
	data := map[*syntax.Word]bool{} // here-document bodies, patterns and names of commands, not operands
	e.created = e.created || reorders(prog)
	syntax.Walk(prog, func(node syntax.Node) bool {
		if reason != "" {
			return false // Walk still visits siblings
		}
		markPatterns(node, data)
		why := ""
		switch n := node.(type) {
		case *syntax.Stmt:
			reason, why = e.scanShellString(n, depth)
			why = graver(why, e.unnamedInput(n))
		case *syntax.CallExpr:
			reason, why = e.denyCall(n)
			e.moved = e.moved || changesDir(n)
			if len(n.Args) > 0 { // without a slash it comes from PATH, not from the directory
				name := n.Args[0].Lit()
				data[n.Args[0]] = name != "" && !strings.Contains(name, "/")
			}
		case *syntax.Redirect:
			if n.Hdoc != nil {
				data[n.Hdoc] = true
			}
		case *syntax.Word:
			if !data[n] {
				why = graver(e.deniedWord(n, pathCandidates))
				switch {
				case !hidesSubscriptCode(n):
				case e.hasRules():
					why = graver(why, hiddenSubscript)
				default:
					why = graver(why, subscriptRuns)
				}
			}
		}
		near = graver(near, why)
		e.created = e.created || makesFiles(node)
		return reason == ""
	})
	if e.paths.rereads() && e.guardsReads() {
		near = graver(near, rereadsPatterns)
	}
	return reason, near
}

// The reasons why kode cannot tell whether a command reads what deny_paths
// forbids. None says that it names such a path.
const (
	rereadsPatterns = changedPatterns + ", so its paths cannot be checked against deny_paths"
	subscriptRuns   = "holds a subscript that may run a command kode cannot check against deny_paths"
	hiddenString    = "runs a shell string kode cannot check against deny_paths"
	awkOpens        = "an awk program opens files kode cannot check"
	readsUnnamed    = "reads a path kode cannot check against deny_paths"
	tooManyPaths    = "expands to too many paths to check against deny_paths"
	matchesUnlisted = "matches files kode cannot list to check against deny_paths"
)

var pathsUnclear = map[string]bool{
	rereadsPatterns: true, hiddenString: true, subscriptRuns: true, awkOpens: true, readsUnnamed: true, tooManyPaths: true, matchesUnlisted: true,
}

// The reasons to ask only because a word of the command is not there to read, as
// in rm "$f". The model can write it down instead, so auto mode has it do that.
const (
	mayCompleteDeny = "contains a word kode cannot read that may complete a deny rule"
	mayCompleteAsk  = "contains a word kode cannot read that may complete an ask rule"
	unreadString    = "runs a shell string kode cannot check against deny rules"
)

var unreadable = map[string]bool{mayCompleteDeny: true, mayCompleteAsk: true, unreadString: true}

// graver returns the first reason to ask that is there, but one of pathsUnclear
// only when the other is none too: hiding files does not answer the others.
func graver(a, b string) string {
	if a == "" || pathsUnclear[a] && b != "" {
		return b
	}
	return a
}

// scanRules is scanDeny of a whole command. What it cannot follow need not ask
// for the sake of forbidden paths alone: the sandbox hides those.
func (e *evaluation) scanRules(prog *syntax.File) (reason, near string) {
	reason, near = e.scanDeny(prog, 0)
	if !e.hasDeny() && !strings.Contains(near, OutOfBounds) {
		near = ""
	}
	return reason, near
}

func (e *evaluation) hasDeny() bool {
	return len(e.deny) > 0 || len(e.denyPaths) > 0
}

// guardsReads reports whether any rule can deny the read of a path.
func (e *evaluation) guardsReads() bool {
	return e.forbids || len(e.denyPaths) > 0 || slices.ContainsFunc(e.deny, func(rule []string) bool {
		_, _, paren := cutParenRule(rule[0])
		return paren || readDenyCommands[normCmd(rule[0])]
	})
}

func (e *evaluation) scanShellString(st *syntax.Stmt, depth int) (reason, near string) {
	script, _, found, readable := shellString(st)
	if !found {
		return "", ""
	}
	sub, err := parseShell(script)
	if !readable || depth >= maxShellDepth || err != nil {
		if len(e.deny) == 0 {
			return "", hiddenString
		}
		return "", unreadString
	}
	reason, near = e.scanDeny(sub, depth+1)
	if !namesShell(st) {
		return "", graver(near, reason) // the launcher may not run it
	}
	return reason, near
}

func matchesAsk(argv []string) string {
	return fmt.Sprintf("%q matches ask rule", strings.Join(argv, " "))
}

// denyCall checks one call: its words against the deny rules, and the paths it
// is given against deny_paths. A command that prints files is refused what
// read_file is refused; any other that names such a path asks.
func (e *evaluation) denyCall(call *syntax.CallExpr) (reason, near string) {
	words := readCall(e.listed(call.Args))
	if len(words.known) == 0 {
		return "", ""
	}
	switch asks, nearly := matchRules(words.known, e.ask); {
	case asks && e.asked == "":
		e.asked = matchesAsk(words.known)
	case nearly:
		e.nearAsk = true
	}
	exact, nr := matchRules(words.known, e.deny)
	switch {
	case exact:
		return fmt.Sprintf("command %q is blocked by a deny rule (/permissions lists them)", strings.Join(words.known, " ")), ""
	case nr:
		near = "command nearly matches a deny rule"
	case words.mayHide(e.deny):
		near = mayCompleteDeny
	}
	for _, view := range ruleViews(words.known) {
		switch cmd := normCmd(view[0]); {
		case cmd == "git":
			denial, unsure := e.firstDenied(call.Args[1:], gitPaths)
			near = graver(near, graver(denial, unsure))
			if slices.Contains(view, "mv") {
				near = graver(near, e.movesDenied(call.Args[1:]))
			}
		case cmd == "mv":
			near = graver(near, e.movesDenied(call.Args[1:]))
		case e.guardsReads() && awkOpensFiles(cmd, view[1:]):
			near = graver(near, awkOpens)
		case readDenyCommands[cmd]:
			denial, unsure := e.firstDenied(call.Args[1:], pathCandidates)
			if denial != "" {
				return denial, ""
			}
			near = graver(near, unsure)
			if words.vars && len(e.denyPaths) > 0 && mayNameFile(cmd, call.Args) {
				near = graver(near, readsUnnamed)
			}
		}
	}
	return "", near
}

// movesDenied returns why a move asks: one of words is a directory with something below it
// that a rule names, and that would have another name then. Where a sandbox holds the
// command, that keeps what it hides at its place.
func (e *evaluation) movesDenied(words []*syntax.Word) string {
	if e.paths == nil || e.held && e.mode != ModeBypass {
		return ""
	}
	closed := e.closed()
	for _, w := range words {
		texts, _ := pathTexts(w)
		for _, text := range texts {
			for _, p := range e.paths.from(e.paths.named(text)) {
				dir := e.paths.landsAt(p)
				for _, named := range closed {
					if _, below := pathguard.LexicalRel(dir, named); below && dir != named && isDir(dir) {
						return fmt.Sprintf("it moves %s, which deny_paths forbids, to another name", named)
					}
				}
			}
		}
	}
	return ""
}

// mayNameFile reports whether a word kode cannot read may be a file that cmd,
// a command that prints files, opens. A quoted word is one argument: before
// "--" it is no file when it starts with "-" or is the count head or tail take.
func mayNameFile(cmd string, args []*syntax.Word) bool {
	counts := cmd == "head" || cmd == "tail"
	options := true
	for i, w := range args {
		if text, ok := literalText(w); ok {
			if expands, _ := zshExpands(w); !expands {
				options = options && text != "--"
				continue
			}
		}
		start, one := strings.CutSuffix(heldWord(w), oneWord)
		if !one || !options || !strings.HasPrefix(start, "-") && (!counts || i == 0 || !takesCount(args[i-1].Lit())) {
			return true
		}
	}
	return false
}

// takesCount reports whether head or tail take the word after flag as a count:
// "-n", "-c", a cluster ending in one of them, or their long spellings.
func takesCount(flag string) bool {
	if flag == "--lines" || flag == "--bytes" {
		return true
	}
	return len(flag) > 1 && flag[0] == '-' && flag[1] != '-' && strings.IndexByte("nc", flag[len(flag)-1]) >= 0
}

// unnamedInput returns why st must ask: it feeds a command that prints its
// input from a file kode cannot name, as in "cat < $f", "{ cat; } < $f" or
// zsh's bare "< $f".
func (e *evaluation) unnamedInput(st *syntax.Stmt) string {
	unnamed := func(r *syntax.Redirect) bool {
		if r.Op != syntax.RdrIn && r.Op != syntax.RdrInOut {
			return false
		}
		_, ok := literalText(r.Word)
		expands, _ := zshExpands(r.Word)
		return !ok || expands
	}
	if len(e.denyPaths) == 0 || !slices.ContainsFunc(st.Redirs, unnamed) || st.Cmd != nil && !printsInput(st.Cmd) {
		return ""
	}
	return readsUnnamed
}

// printsInput reports whether cmd holds a command that read_file's deny rules
// cover.
func printsInput(cmd syntax.Command) bool {
	found := false
	syntax.Walk(cmd, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok {
			found = found || slices.ContainsFunc(ruleViews(readCall(call.Args).known), func(view []string) bool {
				return readDenyCommands[normCmd(view[0])]
			})
		}
		return !found
	})
	return found
}

func (e *evaluation) firstDenied(words []*syntax.Word, candidates func(string) []string) (denial, unsure string) {
	for _, w := range words {
		why, open := e.deniedWord(w, candidates)
		if why != "" {
			return why, ""
		}
		unsure = graver(unsure, open)
	}
	return "", unsure
}

// procCwd is the directory of the program that is given the path, as Linux names it.
var procCwd = textutil.Lazily(`^/proc/(self|thread-self)/cwd/+`)

// deniedWord judges the paths w may name against deny_paths and the read
// rules; candidates picks the parts of the text that may be paths. denial is
// why one must not be read, unsure why the check could not follow them all.
func (e *evaluation) deniedWord(w *syntax.Word, candidates func(string) []string) (denial, unsure string) {
	if !e.guardsReads() {
		return "", ""
	}
	texts, ok := pathTexts(w)
	if !ok {
		unsure = tooManyPaths
	}
	_, pattern := zshExpands(w)
	for _, text := range texts {
		for _, p := range candidates(procCwd.Get().ReplaceAllString(e.paths.named(text), "./")) {
			for i, at := range e.paths.from(p) {
				why, all := e.deniedAt(at, pattern)
				switch {
				case why != "" && i == 0 && e.mayRunElsewhere(at):
					unsure = why // another directory may be the one it reads in
				case why != "":
					return why, ""
				case !all:
					unsure = graver(unsure, matchesUnlisted)
				}
			}
			places, sure := e.paths.elsewhere(w, p)
			for _, at := range places {
				if why, _ := e.deniedAt(at, pattern); why != "" && sure {
					return why, ""
				} else if why != "" {
					unsure = why
				}
			}
		}
	}
	// "$d/.env" names the file whatever $d is, so it asks. The directory is
	// unknown, so nothing is matched against the files of this one.
	tails, _ := braceTexts(w, tailText)
	for _, tail := range tails {
		for _, p := range candidates(e.paths.named(tail)) {
			unsure = graver(unsure, e.covered(p))
			if e.paths != nil && p != "" && (e.mode == ModeBypass || !e.held) { // nothing else hides it
				unsure = graver(unsure, e.covered(filepath.Join(e.paths.home, p)))
			}
		}
	}
	return "", unsure
}

// mayRunElsewhere reports whether p, relative to the worktree root, may be
// read from another directory: a cd came before it and leads somewhere.
func (e *evaluation) mayRunElsewhere(p string) bool {
	return e.moved && !filepath.IsAbs(p) && e.paths != nil && (e.paths.lost || len(e.paths.dirs) > 0)
}

// changesDir reports whether call is a cd, behind wrappers or not.
func changesDir(call *syntax.CallExpr) bool {
	return slices.ContainsFunc(ruleViews(readCall(call.Args).known), func(view []string) bool {
		return chdirCmds[normCmd(view[0])]
	})
}

// deniedAt checks p, relative to the worktree, as written and where it lands
// after symlinks; a pattern is checked by its matches too, and all is false
// when not every one of them was.
func (e *evaluation) deniedAt(p string, pattern bool) (denial string, all bool) {
	if p == "" {
		return "", true
	}
	if why := e.covered(p); why != "" || !pattern {
		return why, true
	}
	matches, all := e.paths.glob(p)
	for _, name := range matches {
		if why := e.covered(name); why != "" {
			if classBracket.MatchString(p) {
				return "", false // a match zsh may not make
			}
			return why, all
		}
	}
	return "", all
}

// covered returns why name must not be read, as written or where it lands.
func (e *evaluation) covered(name string) string {
	if why := e.readDenial(name); why != "" {
		return why
	}
	lands := e.paths.landsAt(name)
	if rel, ok := pathguard.LexicalRel(e.paths.landsAt("."), lands); ok {
		lands = rel
	}
	return e.readDenial(lands)
}

// gitPaths returns what may be the path in a git operand: "HEAD:.env", ":0:.env" and the
// pathspecs ":/.env" and ":(top).env" all name .env. A colon can be part of a name too.
func gitPaths(text string) []string {
	var paths []string
	for i, r := range text {
		if r != ':' {
			continue
		}
		p := text[i+1:]
		if strings.HasPrefix(p, "(") {
			var magic string
			if magic, p, _ = strings.Cut(p, ")"); strings.Contains(magic, "exclude") {
				continue // it is left out
			}
		}
		paths = append(paths, strings.TrimLeft(p, "/"))
	}
	return paths
}

// mayHide reports whether the words kode cannot read could complete one of
// rules. Deny and ask rules share it, so deny is never the weaker of the two.
func (c callWords) mayHide(rules [][]string) bool {
	return slices.ContainsFunc(rules, func(rule []string) bool {
		calls := c.callsOf(rule)
		if len(calls) > 0 && c.patternFits(rule) {
			return true
		}
		return c.gaps && slices.ContainsFunc(calls, func(words []string) bool { return completes(words, rule) })
	})
}

// completes reports whether the words kode cannot read could supply what rule
// still needs; words are those of a call from the name of rule's command on. A
// flag needs a word that may start with "-" and stands before "--", an operand
// a word whose plain start the operand shares.
func completes(words, rule []string) bool {
	var readable, starts []string
	options, anyFlag := true, false
	values := subcommandTools[normCmd(words[0])]
	for i, w := range words {
		if !unreadableWord(w) {
			options = options && w != "--"
			readable = append(readable, w)
			continue
		}
		if w != anyWords && values[words[i-1]] {
			continue // one word, taken by the option in front of it
		}
		start, one := strings.CutSuffix(w, oneWord)
		if !one {
			start = ""
		}
		starts = append(starts, start)
		switch name, _, attached := strings.Cut(start, "="); {
		case !options:
		case attached && strings.HasPrefix(name, "-"):
			readable = append(readable, name) // that option and no other
		default:
			anyFlag = anyFlag || start == "" || start[0] == '-'
		}
	}
	want, have := shapeOf(rule), shapeOf(readable)
	for flag := range want.flags {
		if !have.flags[flag] && !anyFlag {
			return false
		}
	}
	return !slices.ContainsFunc(want.pos, func(operand string) bool {
		return !slices.Contains(have.pos, operand) &&
			!slices.ContainsFunc(starts, func(start string) bool { return strings.HasPrefix(operand, start) })
	})
}

// patternFits reports whether a readable pattern could expand to an operand of
// rule ("git pus?" may be "git push", "internal/*.o" is never "-rf").
func (c callWords) patternFits(rule []string) bool {
	return slices.ContainsFunc(shapeOf(rule).pos, func(operand string) bool {
		return slices.ContainsFunc(c.patterns, func(prefix string) bool { return strings.HasPrefix(operand, prefix) })
	})
}

// callsOf returns the call from each readable word that names the command of
// rule where it may run: not as an argument of a program that only reads its
// arguments, and for a tool whose first word picks the subcommand, not with a
// readable subcommand other than the rule's ("git commit -m $MSG" is never a
// push).
func (c callWords) callsOf(rule []string) (calls [][]string) {
	views := ruleViews(c.held)
	if len(views) == 0 {
		return nil
	}
	words := c.held
	if program := len(words) - len(views[len(views)-1]); onlyReadsArguments(normCmd(words[program])) {
		words = words[:program+1]
	}
	for j, word := range words {
		if normCmd(word) == normCmd(rule[0]) && !otherSubcommand(c.held[j:], rule) {
			calls = append(calls, c.held[j:])
		}
	}
	return calls
}

// onlyReadsArguments reports whether cmd runs none of its arguments.
func onlyReadsArguments(cmd string) bool {
	switch cmd {
	case "grep", "which", "whereis", "type", "echo", "printf":
		return true
	}
	_, readOnly := readOnlyCmds[cmd]
	return readOnly
}

// subcommandTools take the subcommand as their first word, after these global
// options; true means the option takes the next word as its value. gradle
// runs every task it is given, so only its option values are known.
var subcommandTools = map[string]map[string]bool{
	"go": {"-C": true},
	"git": {
		"-C": true, "-P": false, "--no-pager": false, "--no-optional-locks": false, "--literal-pathspecs": false,
		"--glob-pathspecs": false, "--noglob-pathspecs": false, "--icase-pathspecs": false,
		"--no-replace-objects": false, "--no-advice": false,
	},
	"cargo":   {},
	"npm":     {"--prefix": true, "-w": true, "--workspace": true, "--silent": false},
	"pnpm":    {"-C": true, "--dir": true, "-F": true, "--filter": true},
	"yarn":    {"--cwd": true},
	"bun":     {"--cwd": true},
	"docker":  {"-H": true, "--host": true, "--context": true},
	"kubectl": {"-n": true, "--namespace": true, "--context": true, "--cluster": true, "--kubeconfig": true},
	"gh":      {"-R": true, "--repo": true},
	"uv": {
		"--directory": true, "--project": true, "-q": false, flagQuiet: false, "-v": false, flagVerbose: false,
		"--offline": false, "--no-cache": false,
	},
	"poetry": {
		"-C": true, "--directory": true, "-P": true, "--project": true, "-q": false, flagQuiet: false, "-v": false,
		flagVerbose: false, "-n": false, "--no-interaction": false, "--no-ansi": false,
	},
	"brew":      {"-v": false, flagVerbose: false, "-q": false, flagQuiet: false, "-d": false, "--debug": false},
	"terraform": {"-chdir": false},
	"gradle":    {"--tests": true, "-p": true, "--project-dir": true},
}

// nestedSubcommand reports whether tool's subcommand sub is followed by a
// subcommand of its own, as in "gh pr merge" and "docker compose down".
func nestedSubcommand(tool, sub string) bool {
	switch tool {
	case "gh":
		return true
	case "docker":
		return slices.Contains([]string{"compose", "container", "image", "network", "system", "volume"}, sub)
	}
	return false
}

// afterGlobals is the index of the first word that is none of the global options
// in front of a subcommand; words start at the tool's name.
func afterGlobals(globals map[string]bool, words []string) int {
	i := 1
	for ; i < len(words); i++ {
		name, _, attached := strings.Cut(words[i], "=")
		takesNext, global := globals[name]
		if !global {
			break
		}
		if takesNext && !attached {
			i++
		}
	}
	return i
}

// otherSubcommand reports whether words, which start at a tool's name, hold a
// readable subcommand other than the one rule names.
func otherSubcommand(words, rule []string) bool {
	tool := normCmd(words[0])
	globals, ok := subcommandTools[tool]
	if !ok || tool == "gradle" {
		return false
	}
	i := afterGlobals(globals, words)
	if slices.Contains(words[1:min(i, len(words))], anyWords) {
		return false
	}
	for _, want := range rule[1:] {
		if i >= len(words) || strings.HasPrefix(want, "-") {
			break
		}
		sub := words[i]
		if sub == "" || strings.HasPrefix(sub, "-") || strings.ContainsAny(sub, "*?[{"+oneWord+anyWords) {
			break
		}
		if sub != want {
			return true
		}
		if !nestedSubcommand(tool, sub) {
			break
		}
		i++
	}
	return false
}

func suggestCommandPrefix(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	if len(argv) >= 2 && !strings.HasPrefix(argv[1], "-") {
		if _, ok := subcommandTools[argv[0]]; ok || argv[0] == "make" {
			return argv[0] + " " + argv[1]
		}
	}
	return argv[0]
}

func addPersistCandidate(dst *[]string, candidate string) {
	if candidate != "" && !slices.Contains(*dst, candidate) {
		*dst = append(*dst, candidate)
	}
}

// persistable rejects a [p] prefix that would allow any command: a wrapper or
// an interpreter.
func persistable(tokens []string) bool {
	name := foldName(tokens[0])
	_, wrapper := wrappers[name]
	return !wrapper && !interpreters[name]
}

// erasers are the programs, beside deleters, whose every use may destroy what nobody gets back.
var erasers = map[string]bool{
	"truncate": true, "dd": true, "wipefs": true, "fdisk": true, "parted": true, "diskutil": true, "dropdb": true, "crontab": true,
}

// deletions are the uses of a program that delete for good, or throw away work that is saved nowhere.
var deletions = map[string][]string{
	"git":       {"clean", "reset", "restore", "checkout", "rm", "stash", "branch", "worktree", "reflog", "prune", "gc"},
	"docker":    {"rm", "rmi", "system prune", "volume rm", "volume prune", "container rm", "container prune", "image rm", "image prune", "network rm"},
	"podman":    {"rm", "rmi", "system prune", "volume rm"},
	"kubectl":   {"delete"},
	"helm":      {"uninstall", "delete"},
	"terraform": {"destroy"},
	"gh":        {"repo delete", "release delete", "run delete", "issue delete", "gist delete", "secret delete"},
	"npm":       {"unpublish"},
	"aws":       {"s3 rm", "s3 rb"},
	"gcloud":    {"delete"},
	"az":        {"delete"},
	"redis-cli": {"flushall", "flushdb"},
	"apt":       {"remove", "purge"},
	"apt-get":   {"remove", "purge"},
}

// coversDeletion reports whether a rule that allows prefix would let something be deleted without a
// question from then on. Each such command is asked about, so the yes to one is for that one.
func coversDeletion(prefix string) bool {
	name, sub, _ := strings.Cut(prefix, " ")
	name = normCmd(name)
	return deleters[name] || erasers[name] || strings.HasPrefix(name, "mkfs") ||
		slices.ContainsFunc(deletions[name], func(use string) bool { return sub == "" || use == sub || strings.HasPrefix(use, sub+" ") })
}

var readDenyCommands = map[string]bool{
	"read_file": true,
	"read":      true,
	"cat":       true,
	"head":      true,
	"tail":      true,
	"less":      true,
	"more":      true,
}

func matchReadDenyCommandRules(rel string, rules [][]string, covers func(pat string) bool) string {
	for _, rule := range rules {
		if len(rule) == 0 {
			continue
		}
		if len(rule) == 1 {
			if fn, arg, ok := cutParenRule(rule[0]); ok &&
				(strings.EqualFold(fn, "read") || strings.EqualFold(fn, "read_file")) {
				if arg == "" || covers(arg) {
					return fmt.Sprintf("reading %q is blocked by deny rule %q", rel, rule[0])
				}
				continue
			}
		}
		cmd := normCmd(rule[0])
		if !readDenyCommands[cmd] {
			continue
		}
		ops := shapeOf(rule).pos
		if len(ops) == 0 && (cmd == "read_file" || cmd == "read") {
			return fmt.Sprintf("reading %q is blocked by deny rule %q", rel, strings.Join(rule, " "))
		}
		for _, op := range ops {
			if covers(op) {
				return fmt.Sprintf("reading %q is blocked by deny rule %q", rel, strings.Join(rule, " "))
			}
		}
	}
	return ""
}

func cutParenRule(tok string) (fn, arg string, ok bool) {
	open := strings.IndexByte(tok, '(')
	if open <= 0 || !strings.HasSuffix(tok, ")") {
		return "", "", false
	}
	return tok[:open], strings.Trim(strings.TrimSpace(tok[open+1:len(tok)-1]), `"'`), true
}

// matchesReadPathRule reports whether rawPat covers rel or a directory above
// it: as in .gitignore, a rule that matches a directory covers its contents,
// and a rule that is a single name or glob covers it in every directory. Only a
// plain name written "./name" stays at the root.
// The directories above a file outside the workspace are not looked at, so that
// a rule such as ".*" does not refuse kode's own logs under ~/.kode; a rule
// that names an absolute path still is.
func matchesReadPathRule(rel, rawPat string) bool {
	p := path.Clean(rel)
	if matchesReadPath(p, rawPat) {
		return true
	}
	if !filepath.IsLocal(p) && !path.IsAbs(strings.Trim(strings.TrimSpace(rawPat), `"'`)) {
		return false
	}
	for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if matchesReadPath(dir, rawPat) {
			return true
		}
	}
	return false
}

func matchesReadPath(rel, rawPat string) bool {
	return slices.ContainsFunc(readPatterns(rawPat), func(p string) bool { return matchesReadPattern(rel, p) })
}

func matchesReadPattern(rel, rawPat string) bool {
	pat := filepath.ToSlash(strings.Trim(strings.TrimSpace(rawPat), `"'`))
	rootOnly := strings.HasPrefix(pat, "./") && !strings.ContainsAny(pat, "*?[")
	for strings.HasPrefix(pat, "./") {
		pat = strings.TrimPrefix(pat, "./")
	}
	pat = strings.TrimRight(pat, "/")
	if pat == "" {
		return false
	}

	relCmp := foldPath(path.Clean(rel))
	patCmp := foldPath(pat)

	if strings.HasSuffix(patCmp, "/**") {
		base := strings.TrimSuffix(patCmp, "/**")
		if relCmp == base || strings.HasPrefix(relCmp, base+"/") {
			return true
		}
	}
	if !rootOnly && !strings.Contains(patCmp, "/") {
		base := path.Base(relCmp)
		ok, err := path.Match(patCmp, base)
		return base == patCmp || (err == nil && ok)
	}
	if relCmp == patCmp || strings.HasPrefix(relCmp, patCmp+"/") {
		return true
	}
	return matchRuleSegments(textutil.PathSegments(patCmp), textutil.PathSegments(relCmp))
}

func matchRuleSegments(pat, cand []string) bool {
	return textutil.MatchSegments(pat, cand, func(pat, name string) bool {
		ok, err := path.Match(pat, name)
		return pat == name || err == nil && ok
	})
}
