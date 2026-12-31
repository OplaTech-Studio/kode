package agent

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// parseShell parses cmd as bash. zsh runs the command, so every word is later
// held to the safe-literal rules below, which keep the two from disagreeing.
func parseShell(cmd string) (*syntax.File, error) {
	prog, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(cmd), "")
	if err != nil {
		return nil, err
	}
	if namesTmpDir.MatchString(showsTmpDir.ReplaceAllString(cmd, "$1")) {
		return prog, nil
	}
	syntax.Walk(prog, func(node syntax.Node) bool {
		if p, ok := node.(*syntax.ParamExp); ok && defaultsToTmp(p) {
			p.Exp = nil
		}
		return true
	})
	return prog, nil
}

// namesTmpDir matches a command that has TMPDIR other than to read it, and so may
// set or unset it. A script in it reads env.TMPDIR, environ["TMPDIR"] or getenv('TMPDIR').
var namesTmpDir = regexp.MustCompile(`(?:^['"]?|[^${.'"]|[^\[(]['"])TMPDIR`)

// showsTmpDir matches TMPDIR given its own value, as in echo "TMPDIR=$TMPDIR".
var showsTmpDir = regexp.MustCompile(`TMPDIR(?:=|: ?)\$(?:TMPDIR|\{TMPDIR\})(["']?(?:[\s;&|)]|$))`)

// defaultsToTmp reports whether p is "${TMPDIR:-/tmp}", as scripts write it. Every
// command of kode has a TMPDIR, so that is "$TMPDIR".
func defaultsToTmp(p *syntax.ParamExp) bool {
	return p.Param != nil && p.Param.Value == "TMPDIR" && p.Exp != nil && p.Exp.Word != nil &&
		(p.Exp.Op == syntax.DefaultUnset || p.Exp.Op == syntax.DefaultUnsetOrNull) && p.Exp.Word.Lit() == "/tmp"
}

// parseCommand is parseShell for a command that shell will run. It fails when
// that shell may read it another way.
func parseCommand(shell, cmd string) (*syntax.File, error) {
	if posixShells[shell] && !posixReads(cmd) {
		return nil, fmt.Errorf("%s may not read this as bash does", shell)
	}
	return parseShell(cmd)
}

// posixDecls are the declarations every sh knows, which bash's parser takes
// for syntax.
var posixDecls = map[string]bool{"export": true, "readonly": true, "local": true}

// posixReads reports whether a POSIX shell reads cmd as bash does. What stands
// behind the name sh differs by system: to dash "$'a\'" is a closed quote, "[["
// a program and "&>" a background job, to busybox they are what they are to
// bash. A command that depends on it hides from the rules what it runs.
func posixReads(cmd string) bool {
	shape := func(lang syntax.LangVariant) (nodes []string) {
		prog, err := syntax.NewParser(syntax.Variant(lang)).Parse(strings.NewReader(cmd), "")
		if err != nil {
			return nil
		}
		same := map[syntax.Node]bool{} // means the same to both, though not to the parser
		syntax.Walk(prog, func(n syntax.Node) bool {
			kind := fmt.Sprintf("%T", n)
			switch n := n.(type) {
			case nil, *syntax.Word, *syntax.Lit:
				return true
			case *syntax.DeclClause:
				if posixDecls[n.Variant.Value] {
					kind = "*syntax.CallExpr"
					for _, arg := range n.Args {
						same[arg] = true
					}
				}
			}
			if !same[n] {
				nodes = append(nodes, fmt.Sprintf("%s %d-%d", kind, n.Pos().Offset(), n.End().Offset()))
			}
			return true
		})
		return nodes
	}
	nodes := shape(syntax.LangPOSIX)
	return nodes != nil && slices.Equal(nodes, shape(syntax.LangBash))
}

// LeavesRunning reports whether cmd starts something with & and does not wait for it.
func LeavesRunning(cmd string) bool {
	prog, err := parseShell(cmd)
	if err != nil {
		return false
	}
	starts, waits := false, false
	syntax.Walk(prog, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.Stmt:
			starts = starts || n.Background
		case *syntax.CallExpr:
			waits = waits || len(n.Args) > 0 && n.Args[0].Lit() == "wait"
		}
		return true
	})
	return starts && !waits
}

// flattenStmt splits top-level &&, ||, ;, |, |& and newlines into leaf
// statements. It reports false when an operator carries a redirection,
// background or negation, which the leaves alone would not show.
func flattenStmt(st *syntax.Stmt, out *[]*syntax.Stmt) bool {
	if st == nil || st.Cmd == nil {
		return false
	}
	if bin, ok := st.Cmd.(*syntax.BinaryCmd); ok {
		if st.Background || st.Negated || len(st.Redirs) > 0 {
			return false
		}
		leftOK := flattenStmt(bin.X, out)
		rightOK := flattenStmt(bin.Y, out)
		return leftOK && rightOK
	}
	*out = append(*out, st)
	return true
}

// extractSafeArgv returns the words of a command only when each one means the
// same to the parser and to zsh: quoted text without an expansion, or unquoted
// text made of [A-Za-z0-9_@%+=:,./-], plus git revision suffixes ("HEAD~1",
// "main^2"). Quoted text may not hold "$(", "${", a backtick or a line break, so
// what the user approves reads the same with or without the quotes.
func extractSafeArgv(words []*syntax.Word) ([]string, bool) {
	argv := make([]string, 0, len(words))
	for _, w := range words {
		token, ok := safeArgvWord(w)
		if !ok {
			return nil, false
		}
		argv = append(argv, token)
	}
	return argv, true
}

// safeArgvWord returns the text of w, or false when zsh could read w another
// way. A word may not start with a bare "=" (zsh replaces "=cmd" with the path of cmd,
// also after an empty quoted prefix such as ”=zsh) or with "~".
func safeArgvWord(w *syntax.Word) (string, bool) {
	if len(w.Parts) == 0 {
		return "", false
	}
	if sign, ok := signWords[w.Lit()]; ok {
		return sign, true
	}
	var sb strings.Builder
	for _, part := range w.Parts {
		if !writeSafePart(&sb, part) {
			return "", false
		}
	}
	token := sb.String()
	return token, !startsWithExpansion(token) || token[0] == '=' && beginsQuoted(w)
}

// beginsQuoted reports whether the first character of w stands in quotes, as in '=== x'.
func beginsQuoted(w *syntax.Word) bool {
	switch p := w.Parts[0].(type) {
	case *syntax.SglQuoted:
		return p.Value != ""
	case *syntax.DblQuoted:
		return len(p.Parts) > 0
	}
	return false
}

// signWords are unquoted words that find and test take, and what they get.
var signWords = map[string]string{"!": "!", "[": "[", "]": "]", `\(`: "(", `\)`: ")"}

// writeSafePart writes what part reads in the command onto sb, or reports
// false when the parser and zsh may read part differently.
func writeSafePart(sb *strings.Builder, part syntax.WordPart) bool {
	switch p := part.(type) {
	case *syntax.SglQuoted:
		if p.Dollar || !isSafeQuotedText(p.Value) {
			return false
		}
		sb.WriteString(p.Value)
		return true
	case *syntax.Lit:
		if !isSafeUnquoted(p.Value) {
			return false
		}
		sb.WriteString(p.Value)
		return true
	case *syntax.DblQuoted:
		return writeSafeDblQuoted(sb, p)
	default:
		return false
	}
}

// isSafeUnquoted reports whether an unquoted literal holds safe characters,
// git revision suffixes included, and no "=" or "~" at its start.
func isSafeUnquoted(s string) bool {
	base, ok := splitRevisionSuffix(s)
	return ok && isSafeLiteralASCII(base) && !startsWithExpansion(s)
}

// writeSafeDblQuoted writes the text of a double-quoted part, which must hold no
// expansion, onto sb.
func writeSafeDblQuoted(sb *strings.Builder, p *syntax.DblQuoted) bool {
	source := ""
	for _, inner := range p.Parts { // a "$" is a part of its own
		lit, ok := inner.(*syntax.Lit)
		if !ok {
			return false
		}
		source += lit.Value
	}
	text, ok := dblQuotedText(source)
	sb.WriteString(text)
	return ok && !p.Dollar && isSafeQuotedText(text)
}

// dblQuotedText is what s, the source between double quotes, stands for. A "$"
// must end the text or a part of a pattern, as in "foo$" and "(a$|b$)", where it
// is no variable in any shell.
func dblQuotedText(s string) (string, bool) {
	var text strings.Builder
	for i := 0; i < len(s); i++ {
		switch next := s[min(i+1, len(s)-1)]; {
		case s[i] == '$' && i+1 < len(s) && next != '|' && next != ')':
			return "", false
		case s[i] == '\\' && i+1 == len(s):
			return "", false
		case s[i] == '\\' && strings.IndexByte("$`\"\\\n", next) >= 0:
			i++
		}
		text.WriteByte(s[i])
	}
	return text.String(), true
}

// splitRevisionSuffix separates git revision suffixes such as "~1", "^" or
// "^2~3" from the end of an unquoted literal ("HEAD~1" gives "HEAD"). zsh only
// expands "~" at the start of a word, and "~"/"^" inside a word are glob
// operators solely under EXTENDED_GLOB, which matches file names but runs
// nothing, so "HEAD~1" reads the same to zsh and to git. The suffix must
// follow other text and hold only "~", "^" and digits; anything else fails.
func splitRevisionSuffix(s string) (string, bool) {
	i := strings.IndexAny(s, "~^")
	if i < 0 {
		return s, true
	}
	if i == 0 {
		return "", false
	}
	for _, c := range s[i:] {
		if c != '~' && c != '^' && (c < '0' || c > '9') {
			return "", false
		}
	}
	return s[:i], true
}

func startsWithExpansion(s string) bool {
	return strings.HasPrefix(s, "=") || strings.HasPrefix(s, "~")
}

func isSafeQuotedText(s string) bool {
	return !strings.Contains(s, "$(") && !strings.Contains(s, "${") && !strings.ContainsAny(s, "`\n\r")
}

func isSafeLiteralASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '@' || c == '%' || c == '+' ||
			c == '=' || c == ':' || c == ',' || c == '.' ||
			c == '/' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// callWords is what kode can read of a call.
type callWords struct {
	known []string // the readable words, in order
	lead  int      // how many of them come before the first unreadable word
	gaps  bool     // a word is unreadable: it may stand for any words, options included
	vars  bool     // such a word is not just a pattern, whose matches can be listed
	// held is every word in order, so the readable ones keep their places. One
	// kode cannot read is anyWords, or the plain text it starts with and
	// oneWord when zsh passes it as exactly one argument.
	held []string
	// globName is set when a glob or brace stands where the program name goes.
	globName bool
	// patterns holds the plain text in front of each readable glob or brace:
	// every word it expands to starts with that text.
	patterns []string
}

// readCall reads every word of a call as zsh will see it. A word that needs
// expansion is skipped, not a reason to stop reading: an unset variable expands
// to nothing and the words after it still count. A pattern stays readable only
// where every match is an operand: not where the program name goes, and with
// text in front of it that keeps a match from being an option.
func readCall(words []*syntax.Word) callWords {
	var c callWords
	for _, w := range words {
		text, ok := literalText(w)
		expands, pattern := zshExpands(w)
		name := pattern && !c.gaps && awaitsCommand(c.known)
		if !ok || expands || pattern && (name || strings.IndexAny(text, "-*?[{") <= 0) {
			c.globName = c.globName || name && ok && !expands
			c.gaps = true
			c.vars = c.vars || !ok || expands
			c.held = append(c.held, heldWord(w))
			continue
		}
		if pattern {
			prefix, _, _ := strings.Cut(text, "{")
			if j := strings.IndexAny(prefix, "*?["); j >= 0 {
				prefix = prefix[:j]
			}
			c.patterns = append(c.patterns, prefix)
		}
		c.known = append(c.known, text)
		c.held = append(c.held, text)
		if !c.gaps {
			c.lead++
		}
	}
	return c
}

// inexact reports whether kode sees less than zsh will: a word it cannot read
// or a pattern.
func (c callWords) inexact() bool {
	return c.gaps || len(c.patterns) > 0
}

// unreadableWord reports whether w, a word of callWords.held, stands for one
// kode cannot read.
func unreadableWord(w string) bool {
	return w == anyWords || strings.HasSuffix(w, oneWord)
}

// The marks of callWords.held: oneWord ends a word kode cannot read that zsh
// passes as exactly one argument, and anyWords stands for one that may be none
// or several.
const (
	oneWord  = "\x00"
	anyWords = "\x01"
)

// heldWord is what stands in callWords.held for w, a word kode cannot read.
func heldWord(w *syntax.Word) string {
	if expands, _ := zshExpands(w); expands {
		return anyWords // "=x" is a path and "$=x" several words
	}
	var prefix strings.Builder
	quoted, plain := false, true // plain: still in the text the word starts with
	add := func(text string) {
		if plain {
			prefix.WriteString(text)
		}
	}
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if hasActive(p.Value, "*?[{") {
				return anyWords
			}
			add(unescape(p.Value, ""))
		case *syntax.SglQuoted:
			quoted = true
			text, ok := quotedText(p)
			plain = plain && ok
			add(text)
		case *syntax.DblQuoted:
			if isList(p) {
				return anyWords
			}
			quoted = true
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if plain = plain && ok; plain {
					add(unescape(lit.Value, quotedSpecials))
				}
			}
		default:
			return anyWords // unquoted, it may vanish or become several words
		}
	}
	if !quoted {
		return anyWords
	}
	return prefix.String() + oneWord
}

// isList reports whether q may expand to several words, as "$@" and
// "${a[@]}" do.
func isList(q *syntax.DblQuoted) bool {
	found := false
	syntax.Walk(q, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.ParamExp:
			found = found || n.Param != nil && n.Param.Value == "@"
		case *syntax.Lit:
			found = found || n.Value == "@" || strings.Contains(n.Value, "[@]")
		}
		return !found
	})
	return found
}

// readings returns the word lists a call may run as. An unreadable word may
// vanish, or stand where it is as one word, as a wrapper's own value does in
// "timeout \"$T\" sudo ls". Behind a wrapper any of them may also be the last
// word before the command, when another one vanishes and leaves it as the
// value: "timeout $O \"$T\" sudo ls".
func (c callWords) readings() [][]string {
	if !c.gaps {
		return [][]string{c.known}
	}
	out := [][]string{c.known, c.held}
	if !c.nameHidden() {
		return out
	}
	for i := 1; i < len(c.held); i++ {
		if unreadableWord(c.held[i-1]) && !unreadableWord(c.held[i]) {
			out = append(out, c.held[i:])
		}
	}
	return out
}

// nameHidden reports whether the program a call runs is itself unreadable,
// alone or behind wrappers ("$X -rf b", "timeout 5 $X -rf b").
func (c callWords) nameHidden() bool {
	return c.gaps && awaitsCommand(c.known[:c.lead])
}

// awaitsCommand reports whether the word after known, the words a call starts
// with, may be the program name: there is none yet, or only wrappers.
func awaitsCommand(known []string) bool {
	if len(known) == 0 {
		return true
	}
	views := ruleViews(known)
	_, wrapper := wrappers[normCmd(views[len(views)-1][0])]
	return wrapper
}

// zshExpands reports whether zsh replaces part of w that the bash parser reads
// as plain text: "=rm" (the path of rm), "$=x" (x split into words) and
// $'\162m' (rm). pattern is set when w holds an unquoted glob or brace.
func zshExpands(w *syntax.Word) (expands, pattern bool) {
	// "[" is the test command and "=" alone is itself.
	if lit := w.Lit(); lit == "[" || lit == "=" {
		return false, false
	}
	split := *w
	pattern = syntax.SplitBraces(&split)
	if zshDollar(litRun(w.Parts)) {
		return true, false
	}
	atStart := true // only empty quotes so far, as in ''=rm
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if atStart && strings.HasPrefix(p.Value, "=") {
				return true, false
			}
			pattern = pattern || hasActive(p.Value, "*?[")
			atStart = atStart && p.Value == ""
		case *syntax.SglQuoted:
			expands = expands || p.Dollar && strings.Contains(p.Value, `\`)
			atStart = atStart && p.Value == ""
		case *syntax.DblQuoted:
			if zshDollar(litRun(p.Parts)) {
				return true, false
			}
			atStart = atStart && len(p.Parts) == 0
		case *syntax.ExtGlob:
			pattern = true
		}
	}
	return expands, pattern
}

// zshAfterDollar are the bytes that make zsh expand a "$" in front of them.
const zshAfterDollar = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_{([=~^+#*@?-!$"

// litRun joins the literal text of parts, which the parser splits after a "$"
// ("$=x" is "$" and "=x"); a space stands for every other part.
func litRun(parts []syntax.WordPart) string {
	var sb strings.Builder
	for _, part := range parts {
		if lit, ok := part.(*syntax.Lit); ok {
			sb.WriteString(lit.Value)
		} else {
			sb.WriteByte(' ')
		}
	}
	return sb.String()
}

// zshDollar reports whether an unescaped "$" in s starts an expansion; one at
// the end or before "/", ")" and the like is plain text to zsh too.
func zshDollar(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		switch {
		case s[i] == '\\':
			i++
		case s[i] == '$' && strings.IndexByte(zshAfterDollar, s[i+1]) >= 0:
			return true
		}
	}
	return false
}

// hasActive reports whether s holds a byte of set that no backslash escapes.
func hasActive(s, set string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
		} else if strings.IndexByte(set, s[i]) >= 0 {
			return true
		}
	}
	return false
}

// literalText returns the text of w after quote removal ("\rm" and r”m both
// give "rm"); ok is false when a part of it is an expansion.
func literalText(w *syntax.Word) (string, bool) {
	var sb strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			sb.WriteString(unescape(p.Value, ""))
		case *syntax.SglQuoted:
			text, ok := quotedText(p)
			if !ok {
				return "", false
			}
			sb.WriteString(text)
		case *syntax.DblQuoted:
			for _, dp := range p.Parts {
				lit, isLit := dp.(*syntax.Lit)
				if !isLit {
					return "", false
				}
				sb.WriteString(unescape(lit.Value, quotedSpecials))
			}
		default:
			return "", false
		}
	}
	return sb.String(), true
}

// ansiEscape is one escape of $'...', with the first digit of a numeric one.
var ansiEscape = regexp.MustCompile(`(?s)\\(?:[xuU][0-9a-fA-F]|.)`)

// quotedText is the text zsh reads between single quotes, decoding $'...',
// where an escape zsh does not know stands for the character after the
// backslash. ok is false for the control and meta escapes, which spell no
// path, and for a NUL, which would cut the argument short.
func quotedText(q *syntax.SglQuoted) (string, bool) {
	if !q.Dollar {
		return q.Value, true
	}
	ok := true
	known := ansiEscape.ReplaceAllStringFunc(q.Value, func(esc string) string {
		switch c := esc[1]; {
		case c == 'x' || c == 'u' || c == 'U':
			ok = ok && len(esc) > 2 // without digits it is a NUL
			return esc
		case c == 'C' || c == 'M':
			ok = false
		case strings.IndexByte(`abeEfnrtv\'01234567`, c) >= 0:
			return esc
		}
		return esc[1:]
	})
	text, _, err := expand.Format(nil, known, nil)
	return text, ok && err == nil && !strings.ContainsRune(text, 0)
}

// unescape removes the backslashes the shell would remove: before any byte when
// only is empty (unquoted text), otherwise only before bytes in only.
// quotedSpecials are the characters that a backslash still escapes inside
// double quotes: the two substitutions, the quote, the backslash itself and a
// line continuation.
const quotedSpecials = "$`\"\\\n"

func unescape(s, only string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (only == "" || strings.IndexByte(only, s[i+1]) >= 0) {
			i++
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// subscriptCode is a quoted array subscript with a substitution in it, as in
// let 'a[$(cmd)]=1': zsh and bash run it wherever they read a variable name or
// arithmetic.
var subscriptCode = regexp.MustCompile("[A-Za-z0-9_]\\[[^\\]]*(\\$\\(|`)")

func hidesSubscriptCode(w *syntax.Word) bool {
	text, _ := literalText(w)
	return subscriptCode.MatchString(text)
}

// shells take a script string with -c, or read one from a here-document, a
// here-string or standard input when given no script file.
var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ash": true, "ksh": true}

// posixShells are the names behind which a shell without the syntax of bash
// may stand.
var posixShells = map[string]bool{"sh": true, "dash": true, "ash": true}

// shellString finds the script a statement runs from a string: a shell's -c
// argument, eval's arguments, or a here-document or here-string fed to a shell
// without a script file. found is false for every other statement, a shell
// running a script file included. readable is false when the string holds an
// expansion, arrives on standard input, or may mean something else to the shell
// that runs it. word is the argument or
// here-document holding the script, when there is one.
func shellString(st *syntax.Stmt) (script string, word *syntax.Word, found, readable bool) {
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok {
		return "", nil, false, false
	}
	words := readCall(call.Args)
	argv := words.known[:words.lead]
	for _, view := range ruleViews(argv) {
		name := normCmd(view[0])
		if name == "eval" {
			script = strings.Join(view[1:], " ")
			return script, nil, true, !words.gaps && posixReads(script)
		}
		if shells[name] {
			return shellScript(st, argv, len(argv)-len(view), words.gaps)
		}
	}
	// A launcher kode has no table for may start a shell too: "flock x sh -c y".
	// Only one given -c or a here-document counts, not every word "sh".
	_, here, _ := hereText(st)
	for at := 1; at < len(argv); at++ {
		if !shells[normCmd(argv[at])] {
			continue
		}
		if i, hasC := shellOperand(argv[at+1:]); hasC && (i >= 0 || words.gaps) || i < 0 && here {
			return shellScript(st, argv, at, words.gaps)
		}
	}
	// A shell after a word kode cannot read: "env $E sh -c x".
	hidden := slices.ContainsFunc(words.known[words.lead:], func(s string) bool {
		return shells[normCmd(s)] || s == "eval"
	})
	return "", nil, hidden, false
}

// namesShell reports whether the statement itself runs a shell or eval, behind
// wrappers or not, rather than naming one to a program that may start it.
func namesShell(st *syntax.Stmt) bool {
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok {
		return false
	}
	words := readCall(call.Args)
	return slices.ContainsFunc(ruleViews(words.known[:words.lead]), func(view []string) bool {
		name := normCmd(view[0])
		return shells[name] || name == "eval"
	})
}

// shellScript is shellString for the shell named by argv[at], argv being the
// readable words the statement starts with and gaps set when more follow.
func shellScript(st *syntax.Stmt, argv []string, at int, gaps bool) (script string, word *syntax.Word, found, readable bool) {
	script, word, found, readable = shellInput(st, argv, at, gaps)
	return script, word, found, readable && (!posixShells[normCmd(argv[at])] || posixReads(script))
}

// shellInput finds the script itself, whatever shell will read it.
func shellInput(st *syntax.Stmt, argv []string, at int, gaps bool) (script string, word *syntax.Word, found, readable bool) {
	call := st.Cmd.(*syntax.CallExpr)
	i, hasC := shellOperand(argv[at+1:])
	switch {
	case hasC && i >= 0:
		return argv[at+1+i], call.Args[at+1+i], true, true
	case i >= 0:
		return "", nil, false, false
	case hasC || gaps:
		return "", nil, true, false
	}
	doc, here, alone := hereText(st)
	switch {
	case !here:
		return "", nil, true, false // standard input
	case !alone:
		return "", doc, true, false
	case doc == nil:
		return "", nil, true, true
	}
	script, readable = literalText(doc)
	return script, doc, true, readable
}

// hereText returns the here-document or here-string st feeds its command, nil
// for an empty one. With another input it is not alone: zsh joins them all, and
// bash takes the last.
func hereText(st *syntax.Stmt) (doc *syntax.Word, found, alone bool) {
	inputs := 0
	for _, r := range st.Redirs {
		switch r.Op {
		case syntax.Hdoc, syntax.DashHdoc:
			doc, found = r.Hdoc, true
		case syntax.WordHdoc:
			doc, found = r.Word, true
		case syntax.RdrIn, syntax.DplIn, syntax.RdrInOut:
		default:
			continue
		}
		inputs++
	}
	return doc, found, inputs == 1
}

// shellOperand returns the index of a shell's first operand (the script string
// after -c, otherwise a script file), -1 when there is none, and whether -c was
// given.
func shellOperand(args []string) (int, bool) {
	hasC := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "" || (a[0] != '-' && a[0] != '+'):
			return i, hasC
		case a == "--" || a == "-":
			if i+1 < len(args) {
				return i + 1, hasC
			}
			return -1, hasC
		case strings.HasPrefix(a, "--"):
			if a == "--rcfile" || a == "--init-file" {
				i++
			}
		default:
			hasC = hasC || (a[0] == '-' && strings.ContainsRune(a[1:], 'c'))
			if strings.ContainsAny(a[1:], "oO") {
				i++ // -o pipefail, -O extglob
			}
		}
	}
	return -1, hasC
}

// maxBraceWords caps how many brace expansions of one word are path-checked;
// a word that expands to more counts as reaching outside.
const maxBraceWords = 64

// pathTexts renders w for the outside-path check, one text per brace
// expansion. ok is false when w expands to more than maxBraceWords words.
func pathTexts(w *syntax.Word) (texts []string, ok bool) {
	return braceTexts(w, pathText)
}

// braceTexts is pathTexts with each brace expansion written by render.
func braceTexts(w *syntax.Word, render func([]syntax.WordPart) string) (texts []string, ok bool) {
	split := *w
	if !syntax.SplitBraces(&split) {
		return []string{render(w.Parts)}, true
	}
	for bw, err := range expand.BracesSeq(nil, &split) {
		if err != nil || len(texts) == maxBraceWords {
			return texts, false
		}
		texts = append(texts, render(bw.Parts))
	}
	return texts, true
}

// pathText removes quotes and writes $HOME as "~" and $PWD as "~+", which
// the path checker expands. Text after any other expansion is unknown, so it
// is cut back to the last "/" before it: "~/.ssh/$f" is checked as "~/.ssh"
// and "$f" not at all.
func pathText(parts []syntax.WordPart) string {
	var sb strings.Builder
	mode := pathModeOf(parts)
	complete := renderPath(&sb, parts, mode)
	s := mode.translate(sb.String())
	if complete {
		return s
	}
	i := strings.LastIndexByte(s, '/')
	if i < 0 {
		if strings.HasPrefix(s, "~") {
			return "~" // "$HOME$x" is somewhere at or next to the home directory
		}
		return ""
	}
	return s[:max(i, 1)]
}

// pathMode says how renderPath writes text. A word with an unquoted "[" is a
// glob, where what zsh takes as a plain member of a bracket must reach Go's
// matcher as one: ["^"v] is not the negation [^v], nor does [v\]] end at its
// first "]".
type pathMode uint8

const (
	plainPath      pathMode = iota // quotes and backslashes removed
	globPath                       // unquoted text of a glob
	quotedGlobPath                 // quoted text of a glob
)

// bracketMembers are the characters a bracket expression can read as more
// than themselves.
const bracketMembers = `!^-[]\`

var escapeMembers = strings.NewReplacer(`!`, `\!`, `^`, `\^`, `-`, `\-`, `[`, `\[`, `]`, `\]`, `\`, `\\`)

// zshBrackets writes unquoted brackets as Go's matcher reads them: "[!" is
// the negation "[^", and "[\^" holds a literal "^", which "[:punct:]" covers.
var zshBrackets = strings.NewReplacer("[!", "[^", `[\^`, "[[:punct:]")

func pathModeOf(parts []syntax.WordPart) pathMode {
	if hasActive(litRun(parts), "[") {
		return globPath
	}
	return plainPath
}

// lit writes a literal, quoted or not as the mode says.
func (m pathMode) lit(s string) string {
	switch m {
	case globPath:
		var sb strings.Builder
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				if strings.IndexByte(bracketMembers, s[i+1]) >= 0 {
					sb.WriteByte('\\')
				}
				i++
			}
			sb.WriteByte(s[i])
		}
		return sb.String()
	case quotedGlobPath:
		return escapeMembers.Replace(unescape(s, quotedSpecials))
	}
	return unescape(s, "")
}

// quoted writes the text of single quotes.
func (m pathMode) quoted(s string) string {
	if m == plainPath {
		return s
	}
	return escapeMembers.Replace(s)
}

// inQuotes is the mode for the parts of double quotes.
func (m pathMode) inQuotes() pathMode {
	if m == globPath {
		return quotedGlobPath
	}
	return m
}

// translate is applied to the whole text, so that empty quotes between "["
// and "!" change nothing.
func (m pathMode) translate(s string) string {
	if m == plainPath {
		return s
	}
	return zshBrackets.Replace(s)
}

// tailText is what parts hold after their last expansion kode cannot read,
// when that starts a path of its own: ".env" for "$d/.env", ":.env" for
// "$sha:.env".
func tailText(parts []syntax.WordPart) string {
	var sb strings.Builder
	mode := pathModeOf(parts)
	if !writeTail(&sb, parts, mode) {
		return ""
	}
	switch s := mode.translate(sb.String()); {
	case strings.HasPrefix(s, "/"):
		return strings.TrimPrefix(path.Clean(s), "/") // ".." cannot climb above it
	case strings.HasPrefix(s, ":"):
		return s
	}
	return ""
}

// writeTail leaves in sb what follows the last expansion of parts that cannot
// be read, and reports whether there is one.
func writeTail(sb *strings.Builder, parts []syntax.WordPart, mode pathMode) (unread bool) {
	for _, part := range parts {
		if q, ok := part.(*syntax.DblQuoted); ok {
			unread = writeTail(sb, q.Parts, mode.inQuotes()) || unread
		} else if !renderPath(sb, []syntax.WordPart{part}, mode) {
			sb.Reset()
			unread = true
		}
	}
	return unread
}

// renderPath writes parts as a path and reports whether all of it is known.
// What kode cannot follow ("${PWD:h}", "$=HOME") is written as "~", so it is
// not taken for a path inside the workspace.
func renderPath(sb *strings.Builder, parts []syntax.WordPart, mode pathMode) bool {
	for i, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if p.Value == "$" && zshDollar(litRun(parts[i:])) {
				sb.WriteString("~")
				return false
			}
			sb.WriteString(mode.lit(p.Value))
		case *syntax.SglQuoted:
			text, ok := quotedText(p)
			if !ok {
				sb.Reset() // the rest may lead anywhere, "../" included
				sb.WriteString("~")
				return false
			}
			sb.WriteString(mode.quoted(text))
		case *syntax.ExtGlob:
			// zsh reads "x*(N)" and "x?(a|b)" as globs; "*" covers what they match.
			sb.WriteString("*")
		case *syntax.DblQuoted:
			if !renderPath(sb, p.Parts, mode.inQuotes()) {
				return false
			}
		case *syntax.ParamExp:
			if p.Param == nil {
				return false
			}
			if text, ok := dirText(p); ok {
				sb.WriteString(text)
				continue
			}
			switch {
			case slashless(p):
				return false // no "/" in it, as in an unknown name
			case (p.Param.Value == "HOME" || p.Param.Value == "PWD") && modified(p):
				sb.WriteString("~")
				return false
			case p.Param.Value == "HOME":
				sb.WriteString("~")
			case p.Param.Value == "PWD":
				sb.WriteString("~+")
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}

// slashless reports whether p expands to text that holds no "/": a length, or
// what "##*/" leaves of a value.
func slashless(p *syntax.ParamExp) bool {
	return p.Length || p.Exp != nil && p.Exp.Op == syntax.RemLargePrefix && p.Exp.Word != nil && p.Exp.Word.Lit() == "*/"
}

// Placeholders for the last element of $PWD and of $HOME, which hold no "/";
// pathChecker.named writes them out.
const (
	pwdName  = "\x02"
	homeName = "\x03"
)

// dirText is what p leaves of PWD or HOME when that holds no "/": their last
// element ("${PWD##*/}", zsh's "${PWD:t}") or their length. The path goes on
// after it, so it must be written out to see where "../.." leads.
func dirText(p *syntax.ParamExp) (string, bool) {
	name, known := map[string]string{"PWD": pwdName, "HOME": homeName}[p.Param.Value]
	switch {
	case !known || p.Excl || p.Width || p.Index != nil || p.Repl != nil:
		return "", false
	case p.Length:
		return "0", true
	case p.Exp != nil:
		return name, p.Slice == nil && slashless(p)
	case p.Slice == nil || p.Slice.Length != nil:
		return "", false
	}
	modifier, ok := p.Slice.Offset.(*syntax.Word)
	return name, ok && modifier.Lit() == "t"
}

// modified reports whether an expansion changes the value of its variable.
func modified(p *syntax.ParamExp) bool {
	return p.Exp != nil || p.Slice != nil || p.Repl != nil || p.Index != nil || p.Length || p.Excl || p.Width
}

// markPatterns records in skip the words of node that are matched against
// text and never name a file: the patterns of case, the right side of a
// [[ ]] comparison, and what "${x%p}" or "${x/p/r}" takes away. Substitutions
// inside them are still walked.
func markPatterns(node syntax.Node, skip map[*syntax.Word]bool) {
	switch n := node.(type) {
	case *syntax.CaseItem:
		for _, w := range n.Patterns {
			skip[w] = true
		}
	case *syntax.BinaryTest:
		switch n.Op {
		case syntax.TsMatch, syntax.TsMatchShort, syntax.TsNoMatch, syntax.TsReMatch:
			if w, ok := n.Y.(*syntax.Word); ok {
				skip[w] = true
			}
		}
	case *syntax.ParamExp:
		if n.Repl != nil {
			skip[n.Repl.Orig] = true
		}
		if n.Exp == nil {
			return
		}
		switch n.Exp.Op {
		case syntax.RemSmallSuffix, syntax.RemLargeSuffix, syntax.RemSmallPrefix, syntax.RemLargePrefix:
			skip[n.Exp.Word] = true
		}
	}
}

// pathCandidates returns the parts of a word that may name a path: the word
// itself, or for an option the value attached to it ("-I/usr/include",
// "--file=/x"), plus the value of an assignment-like word ("if=/dev/disk0").
func pathCandidates(text string) []string {
	var out []string
	switch {
	case strings.HasPrefix(text, "--"):
	case strings.HasPrefix(text, "-"):
		if len(text) > 2 {
			out = append(out, text[2:])
		}
	default:
		out = append(out, text)
	}
	if _, v, ok := strings.Cut(text, "="); ok {
		out = append(out, v)
	}
	return out
}
