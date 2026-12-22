package agent

import (
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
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

func shapeOf(args []string) argShape {
	s := argShape{flags: map[string]bool{}}
	for i, a := range args {
		switch {
		case a == "--":
			s.pos = append(s.pos, args[i+1:]...)
			return s
		case strings.HasPrefix(a, "--"):
			name, _, _ := strings.Cut(a, "=")
			s.flags[name] = true
		case len(a) > 1 && a[0] == '-':
			for _, c := range a[1:] {
				s.flags["-"+string(c)] = true
			}
		default:
			s.pos = append(s.pos, a)
		}
	}
	return s
}

// matchShape compares argv with a deny or ask rule after normalising both.
// exact needs the rule's operands to be argv's first operands; near accepts
// them anywhere, in order ("rm -rf /tmp /" nearly matches "rm -rf /").
func matchShape(argv, rule []string) (exact, near bool) {
	if len(argv) == 0 || normCmd(argv[0]) != normCmd(rule[0]) {
		return false, false
	}
	want, got := shapeOf(rule[1:]), shapeOf(argv[1:])
	for f := range want.flags {
		if !got.flags[f] {
			return false, false
		}
	}
	if len(got.pos) >= len(want.pos) && slices.Equal(got.pos[:len(want.pos)], want.pos) {
		return true, true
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
// shell), against the deny rules. near explains why the command must ask: a
// call nearly matches a rule, or a shell string cannot be read, parsed, or is
// nested deeper than maxShellDepth.
func scanDeny(prog *syntax.File, rules [][]string) (reason, near string) {
	if len(rules) == 0 {
		return "", ""
	}
	return scanDenyDepth(prog, rules, 0)
}

func scanDenyDepth(prog *syntax.File, rules [][]string, depth int) (reason, near string) {
	nearBy := func(why string) {
		if near == "" {
			near = why
		}
	}
	syntax.Walk(prog, func(node syntax.Node) bool {
		if reason != "" {
			return false // Walk still visits siblings
		}
		switch n := node.(type) {
		case *syntax.Stmt:
			script, _, found, readable := shellString(n)
			if !found {
				break
			}
			if !readable || depth >= maxShellDepth {
				nearBy("runs a shell string kode cannot check against deny rules")
				break
			}
			sub, err := parseShell(script)
			if err != nil {
				nearBy("runs a shell string kode cannot check against deny rules")
				break
			}
			r, nr := scanDenyDepth(sub, rules, depth+1)
			reason = r
			nearBy(nr)
		case *syntax.CallExpr:
			r, nr := denyCall(n, rules)
			reason = r
			nearBy(nr)
		}
		return reason == ""
	})
	return reason, near
}

// denyCall checks the readable words of one call against the deny rules.
func denyCall(call *syntax.CallExpr, rules [][]string) (reason, near string) {
	words := readCall(call.Args)
	if len(words.known) == 0 {
		return "", ""
	}
	exact, nr := matchRules(words.known, rules)
	switch {
	case exact:
		return fmt.Sprintf("command %q is blocked by deny_commands", strings.Join(words.known, " ")), ""
	case nr:
		return "", "command nearly matches a deny rule"
	case words.mayHide(rules):
		return "", "contains a word kode cannot read that may complete a deny rule"
	}
	return "", ""
}

// mayHide reports whether the words kode cannot read could complete one of
// rules. Deny and ask rules share it, so deny is never the weaker of the two.
func (c callWords) mayHide(rules [][]string) bool {
	return slices.ContainsFunc(rules, func(rule []string) bool {
		return (c.gaps || c.patternFits(rule)) && c.namesCommandOf(rule)
	})
}

// patternFits reports whether a readable pattern could expand to an operand of
// rule ("git pus?" may be "git push", "internal/*.o" is never "-rf").
func (c callWords) patternFits(rule []string) bool {
	return slices.ContainsFunc(shapeOf(rule[1:]).pos, func(operand string) bool {
		return slices.ContainsFunc(c.patterns, func(prefix string) bool { return strings.HasPrefix(operand, prefix) })
	})
}

// namesCommandOf reports whether a readable word names the command of rule.
// For a tool whose first word picks the subcommand, a readable subcommand
// other than the rule's settles it ("git commit -m $MSG" is never a push).
func (c callWords) namesCommandOf(rule []string) bool {
	for j, word := range c.known {
		if normCmd(word) != normCmd(rule[0]) {
			continue
		}
		otherSubcommand := subcommandTools[normCmd(word)] && len(rule) > 1 && j+1 < c.lead &&
			!strings.HasPrefix(rule[1], "-") && !strings.HasPrefix(c.known[j+1], "-") && c.known[j+1] != rule[1] &&
			!strings.ContainsAny(c.known[j+1], "*?[{")
		if !otherSubcommand {
			return true
		}
	}
	return false
}

// subcommandTools take the subcommand as their first word.
var subcommandTools = map[string]bool{
	"go": true, "git": true, "cargo": true, "npm": true, "pnpm": true, "yarn": true, "bun": true,
	"docker": true, "kubectl": true,
}

func suggestCommandPrefix(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	if len(argv) >= 2 && !strings.HasPrefix(argv[1], "-") {
		if subcommandTools[argv[0]] || argv[0] == "make" {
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

var readDenyCommands = map[string]bool{
	"read_file": true,
	"read":      true,
	"cat":       true,
	"head":      true,
	"tail":      true,
	"less":      true,
	"more":      true,
}

func matchReadDenyCommandRules(rel string, rules [][]string) string {
	for _, rule := range rules {
		if len(rule) == 0 {
			continue
		}
		if len(rule) == 1 {
			if fn, arg, ok := cutParenRule(rule[0]); ok &&
				(strings.EqualFold(fn, "read") || strings.EqualFold(fn, "read_file")) {
				if arg == "" || matchesReadPathRule(rel, arg) {
					return fmt.Sprintf("reading %q is blocked by deny rule %q", rel, rule[0])
				}
				continue
			}
		}
		cmd := normCmd(rule[0])
		if !readDenyCommands[cmd] {
			continue
		}
		ops := shapeOf(rule[1:]).pos
		if len(ops) == 0 && (cmd == "read_file" || cmd == "read") {
			return fmt.Sprintf("reading %q is blocked by deny rule %q", rel, strings.Join(rule, " "))
		}
		for _, op := range ops {
			if matchesReadPathRule(rel, op) {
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

func matchesReadPathRule(rel, rawPat string) bool {
	pat := filepath.ToSlash(strings.Trim(strings.TrimSpace(rawPat), `"'`))
	for strings.HasPrefix(pat, "./") {
		pat = strings.TrimPrefix(pat, "./")
	}
	dirPrefix := strings.HasSuffix(pat, "/")
	pat = strings.TrimRight(pat, "/")
	if pat == "" {
		return false
	}

	relCmp := foldName(path.Clean(rel))
	patCmp := foldName(pat)

	if strings.HasSuffix(patCmp, "/**") {
		base := strings.TrimSuffix(patCmp, "/**")
		if relCmp == base || strings.HasPrefix(relCmp, base+"/") {
			return true
		}
	}
	if dirPrefix {
		if relCmp == patCmp || strings.HasPrefix(relCmp, patCmp+"/") {
			return true
		}
	}
	if !strings.Contains(patCmp, "/") {
		if strings.ContainsAny(patCmp, "*?[") {
			if ok, err := path.Match(patCmp, path.Base(relCmp)); err == nil && ok {
				return true
			}
			ok, err := path.Match(patCmp, relCmp)
			return err == nil && ok
		}
		return relCmp == patCmp || strings.HasPrefix(relCmp, patCmp+"/")
	}
	if relCmp == patCmp || strings.HasPrefix(relCmp, patCmp+"/") {
		return true
	}
	return matchRuleSegments(splitRuleSegments(patCmp), splitRuleSegments(relCmp))
}

func splitRuleSegments(p string) []string {
	if p == "" || p == "." {
		return nil
	}
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" && part != "." {
			out = append(out, part)
		}
	}
	return out
}

func matchRuleSegments(pat, cand []string) bool {
	memo := make([]int8, (len(pat)+1)*(len(cand)+1))
	var dp func(i, j int) bool
	dp = func(i, j int) bool {
		idx := i*(len(cand)+1) + j
		if memo[idx] != 0 {
			return memo[idx] > 0
		}
		var ok bool
		switch {
		case i == len(pat):
			ok = j == len(cand)
		case pat[i] == "**":
			for k := j; k <= len(cand) && !ok; k++ {
				ok = dp(i+1, k)
			}
		case j < len(cand):
			m, err := path.Match(pat[i], cand[j])
			ok = err == nil && m && dp(i+1, j+1)
		}
		if ok {
			memo[idx] = 1
		} else {
			memo[idx] = -1
		}
		return ok
	}
	return dp(0, 0)
}
