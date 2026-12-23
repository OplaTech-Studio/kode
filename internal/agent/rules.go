package agent

import (
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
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

// foldPath is the form read rules compare paths in. A composed and a
// decomposed accented name look the same and, on macOS, open the same file.
// A macOS volume also equates names by full Unicode case folding ("\u017f" opens
// "s", "ss" opens "\u00df"), which lowercasing alone does not.
func foldPath(s string) string {
	// Nearly every path is ASCII, which the Unicode tables leave as foldName
	// does, many times more slowly; a search folds paths for every file.
	if !strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return foldName(s)
	}
	if runtime.GOOS == "darwin" {
		// Lowercased too: cases.Fold leaves the two cases of Cherokee apart.
		s = foldName(cases.Fold().String(norm.NFD.String(s)))
	}
	return norm.NFC.String(s)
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
			argv := bestEffortArgv(n.Args)
			if len(argv) == 0 {
				break
			}
			exact, nr := matchRules(argv, rules)
			if exact {
				reason = fmt.Sprintf("command %q is blocked by deny_commands", strings.Join(argv, " "))
			} else if nr {
				nearBy("command nearly matches a deny rule")
			}
		}
		return reason == ""
	})
	return reason, near
}

func suggestCommandPrefix(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	if len(argv) >= 2 && !strings.HasPrefix(argv[1], "-") {
		switch argv[0] {
		case "go", "git", "cargo", "npm", "pnpm", "yarn", "bun", "docker", "kubectl", "make":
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
		ops := shapeOf(rule[1:]).pos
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
			ok = (pat[i] == cand[j] || (err == nil && m)) && dp(i+1, j+1)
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
