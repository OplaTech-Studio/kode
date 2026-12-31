package agent

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// notNamed ends the reason auto mode gives a model for refusing, without a
// question to the user, what the model can do another way.
func notNamed(workspace string) string {
	return "; auto mode does not ask about a place the user has not named. Stay in the workspace, " + workspace +
		", and put temporary files in $TMPDIR. If the task needs this, say so in your answer"
}

// writeItPlainly ends the reason for refusing what kode cannot check.
const writeItPlainly = "; auto mode does not ask about that. Write the command another way, with plain words and paths"

// cdsBelow reports whether call is cd "$name" or to a directory below that: TMPDIR,
// which kode sets to a place of the sandbox and tells the model to use, or PWD.
func cdsBelow(call *syntax.CallExpr, name string) (below string, ok bool) {
	if len(call.Args) != 2 || call.Args[0].Lit() != "cd" {
		return "", false
	}
	return belowVar(call.Args[1], name)
}

// isPlain reports whether v is "$name" or "${name}", without anything done to it.
func isPlain(v *syntax.ParamExp) bool {
	return v.Param != nil && !v.Excl && !v.Length && v.Index == nil && v.Slice == nil && v.Repl == nil && v.Exp == nil
}

// somePID stands for "$$" in a path. A file with it in its name is there only when somebody
// has made one for each process id, so it is used where the sandbox holds the command.
var somePID = "$$-" + rand.Text()

// belowVar reports whether w is "$name" or a path below it.
func belowVar(w *syntax.Word, name string) (below string, ok bool) {
	parts := w.Parts
	if q, quoted := parts[0].(*syntax.DblQuoted); quoted && len(parts) == 1 {
		parts = q.Parts
	}
	if len(parts) == 0 {
		return "", false
	}
	v, ok := parts[0].(*syntax.ParamExp)
	if !ok || !isPlain(v) || v.Param.Value != name {
		return "", false
	}
	for _, p := range parts[1:] {
		if pid, ok := p.(*syntax.ParamExp); ok && isPlain(pid) && pid.Param.Value == "$" {
			below += somePID
			continue
		}
		lit, ok := p.(*syntax.Lit)
		if !ok || strings.ContainsAny(lit.Value, "*?[{\\") {
			return "", false
		}
		below += lit.Value
	}
	return below, below == "" || below[0] == '/' && filepath.IsLocal(below[1:])
}

// cdsToTop reports whether call is cd "$(git rev-parse --show-toplevel)", with
// which models begin a command that is to work from anywhere.
func cdsToTop(call *syntax.CallExpr) bool {
	if len(call.Args) != 2 || call.Args[0].Lit() != "cd" {
		return false
	}
	parts := call.Args[1].Parts
	if q, quoted := parts[0].(*syntax.DblQuoted); quoted && len(parts) == 1 {
		parts = q.Parts
	}
	if len(parts) != 1 {
		return false
	}
	sub, ok := parts[0].(*syntax.CmdSubst)
	if !ok || len(sub.Stmts) != 1 || len(sub.Stmts[0].Redirs) > 0 {
		return false
	}
	git, ok := sub.Stmts[0].Cmd.(*syntax.CallExpr)
	return ok && len(git.Assigns) == 0 && slices.Equal(readCall(git.Args).known, []string{"git", "rev-parse", "--show-toplevel"}) && len(git.Args) == 3
}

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

// Said is what the user typed in this session, in lower case, the newest at the
// end. Nothing that a file, a tool or a model wrote is in it.
func (a *Authorizer) Said() string {
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return strings.TrimSpace(a.session.said + "\n" + strings.ToLower(a.bounds.Approved))
}

// AutoRead judges a file outside the workspace that a file tool wants to read:
// allow when auto mode reads it unasked, a reason when it refuses to, and
// neither when a person has to decide.
func (a *Authorizer) AutoRead(path string) (allow bool, refusal string) {
	if !a.Unattended() {
		return false, ""
	}
	paths := newPathChecker(a)
	if a.Bypasses() || paths.systemReadOK(path, useRead, false) {
		return true, ""
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	if userNamed(a.session.said, path, a.userHome) {
		return false, ""
	}
	return false, path + " is outside the workspace" + notNamed(paths.worktree)
}

// userNamed reports whether said, in lower case, names path or a directory on
// the way to it as a word of its own. The home directory, which every path
// below it shares, does not count. Who wants to "download" a file names Downloads.
func userNamed(said, path, home string) bool {
	said, home, path = norm.NFC.String(said), norm.NFC.String(home), norm.NFC.String(path) // an accent is one letter or two
	if rel, ok := pathguard.LexicalRel(home, filepath.Clean(path)); ok && filepath.IsAbs(path) {
		path = rel
	}
	return slices.ContainsFunc(strings.Split(strings.ToLower(path), "/"), func(name string) bool {
		return len(name) > 2 && hasWord(said, name) || name == "downloads" && hasWord(said, "download")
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

func (c *pathChecker) inPackages(s string) bool {
	at, err := c.guard.Locate(s) // a relative s starts in the workspace
	if err != nil {
		return false
	}
	return slices.ContainsFunc(c.packageDirs, func(tree string) bool {
		g, err := pathguard.New(tree, "")
		if err != nil {
			return false
		}
		loc, err := g.Locate(at.Abs)
		return err == nil && loc.InWorktree
	})
}

// AllowReadDir grants read-only access to dir outside the workspace for the
// rest of this session (never persisted to disk). It refuses read-only
// sub-agents, filesystem roots, the home root itself, ~/.kode, hidden dot
// directories, and sensitive system directories.
func (a *Authorizer) AllowReadDir(dir string) error {
	if a == nil || a.readOnly {
		return ErrSubagentCannotWidenPolicy
	}
	canon, ok := newPathChecker(a).grantableReadDir(dir)
	if !ok {
		return fmt.Errorf("directory %q cannot be granted for session-wide reading", dir)
	}
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	if !slices.Contains(a.session.allowReadDirs, canon) {
		a.session.allowReadDirs = append(slices.Clip(a.session.allowReadDirs), canon)
	}
	return nil
}

func (c *pathChecker) inAllowedReadDir(s string) bool {
	if c == nil || len(c.allowReadDirs) == 0 {
		return false
	}
	at, err := c.guard.Locate(s)
	if err != nil {
		return false
	}
	for _, dir := range c.allowReadDirs {
		g, err := pathguard.New(dir, c.homeKodeDir)
		if err != nil {
			continue
		}
		loc, err := g.Locate(at.Abs)
		if err == nil && loc.InWorktree && !loc.InKodeHome && !hasHiddenSubpath(dir, loc.Abs) {
			return true
		}
	}
	return false
}

// grantableReadDir returns the canonical directory for a non-secret external
// read path p (using p's parent when p is a file), or ("", false) when p is
// a root, the home directory itself, ~/.kode, a hidden dot path, or a system
// tree that must not be granted wholesale.
func (c *pathChecker) grantableReadDir(p string) (string, bool) {
	if c == nil || c.guard == nil || strings.TrimSpace(p) == "" {
		return "", false
	}
	at, err := c.guard.Locate(p)
	if err != nil || at.InKodeHome {
		return "", false
	}
	dir := at.Abs
	if info, statErr := os.Stat(dir); statErr == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	} else if statErr != nil {
		dir = filepath.Dir(dir)
	}
	canon, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	if !isDir(canon) || filepath.Dir(canon) == canon {
		return "", false
	}
	if c.home != "" {
		if homeCanon, err := filepath.EvalSymlinks(c.home); err == nil && canon == homeCanon {
			return "", false
		}
	}
	if c.homeKodeDir != "" {
		if g, err := pathguard.New(c.homeKodeDir, ""); err == nil {
			if loc, err := g.Locate(canon); err == nil && loc.InWorktree {
				return "", false
			}
		}
	}
	unp := unprivate(canon)
	for _, blocked := range []string{"/etc", "/proc", "/sys", "/dev", "/var/root", "/root", "/Users", "/home"} {
		if unp == blocked || (blocked != "/Users" && blocked != "/home" && within(unp, blocked)) {
			return "", false
		}
	}
	if HiddenFrom(c.home, canon) || c.touchesSecrets(canon) {
		return "", false
	}
	return canon, true
}

// touchesSecrets reports whether dir holds, or lies in, a place under the home
// directory that the sandbox hides. read_file runs outside the sandbox, so a
// grant of such a directory would open it.
func (c *pathChecker) touchesSecrets(dir string) bool {
	within := func(outer, p string) bool {
		g, err := pathguard.New(outer, "")
		if err != nil {
			return false // not there
		}
		loc, err := g.Locate(p)
		return err != nil || loc.InWorktree
	}
	return slices.ContainsFunc(config.HomeSecrets, func(rel string) bool {
		secret := filepath.Join(c.home, filepath.FromSlash(rel))
		return within(secret, dir) || within(dir, secret)
	})
}

// HiddenFrom reports whether dir, a real path, lies in a directory whose name begins with a
// dot. For one in the home of the user only what is below the home counts: where the home
// itself lies, as in a sandbox, hides nothing in it from the user.
func HiddenFrom(home, dir string) bool {
	if canon, err := filepath.EvalSymlinks(home); err == nil {
		if rel, ok := pathguard.LexicalRel(canon, dir); ok {
			dir = rel
		}
	}
	return hasHiddenSegment(dir)
}

func hasHiddenSubpath(root, abs string) bool {
	rel, ok := pathguard.LexicalRel(root, abs)
	if !ok {
		return true
	}
	return hasHiddenSegment(filepath.ToSlash(rel))
}

func hasHiddenSegment(p string) bool {
	for seg := range strings.SplitSeq(filepath.ToSlash(p), "/") {
		if len(seg) > 1 && seg[0] == '.' && (len(seg) > 2 || seg[1] != '.') {
			return true
		}
	}
	return false
}

// autoPlan decides about a command that the sandbox contains. plan is nil when
// a person has to: why says what for, allowReadDir names a grantable external
// directory when asking solely for a user-named read, and network whether it
// needs that.
func (e *evaluation) autoPlan(prog *syntax.File, nearDeny string, direct []string) (plan *ShellPlan, why, allowReadDir string, network bool) {
	e.created = false // review reads the command from the start again
	e.readDir, e.rewrite = "", false
	why, network = e.review(prog, 0)
	switch {
	case nearDeny != "":
	case why == "":
		return &ShellPlan{Decision: DecisionAllow, DirectArgv: direct}, "", "", false
	case e.refuse:
		return &ShellPlan{Decision: DecisionDeny, Reason: why + notNamed(e.paths.worktree)}, why, "", false
	case e.rewrite && !network && !e.hasRules():
		return &ShellPlan{Decision: DecisionDeny, Reason: why + writeItPlainly}, why, "", false
	}
	if nearDeny == "" && !network {
		allowReadDir = e.readDir
	}
	return nil, why, allowReadDir, network
}

// hasRules reports whether the user or the project set rules for commands, which
// a command that starts others could get around. Without any, the sandbox contains
// what find and xargs run, as it does for a script, and hides from it what
// deny_paths forbids. What still asks is a deletion of whatever they find, and a
// shell or an interpreter, whose code the path checks do not see there.
func (e *evaluation) hasRules() bool { return len(e.deny) > 0 || len(e.ask) > 0 }

var deleters = map[string]bool{"rm": true, "rmdir": true, "unlink": true, "shred": true, "srm": true, "trash": true}

func startsRisk(name string) bool { return deleters[normCmd(name)] || interpreters[normCmd(name)] }

func findRisks(argv []string) bool {
	for i, a := range argv[1:] {
		if a == "-delete" || (strings.HasPrefix(argv[i], "-exec") || strings.HasPrefix(argv[i], "-ok")) && startsRisk(a) {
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

// The options that give a patternCmd its pattern or program in the next word,
// and the file that holds one.
const (
	patternOpts     = "-e --regexp"
	patternFileOpts = "-f --file"
)

var patternCmds = map[string]patternCmd{
	"grep": {pattern: patternOpts, file: patternFileOpts, valued: "-A -B -C -m -d -D"}, "egrep": {pattern: patternOpts, file: patternFileOpts, valued: "-A -B -C -m"}, "fgrep": {pattern: patternOpts, file: patternFileOpts, valued: "-A -B -C -m"},
	"rg":  {pattern: patternOpts, file: patternFileOpts, valued: "-A -B -C -m -g -t -T -r -j -d --glob --type --type-not --max-count --max-depth --replace --sort"},
	"sed": {pattern: "-e --expression", file: patternFileOpts},
	"awk": {file: patternFileOpts, valued: "-F -v"}, "gawk": {file: patternFileOpts, valued: "-F -v"}, "mawk": {file: "-f", valued: "-F -v"},
	"cut": {valued: "-d", onlyFiles: true}, "sort": {valued: "-t -k", onlyFiles: true},
}

// textCmds work on their operands as text and open none.
var textCmds = map[string]bool{"tr": true, "basename": true, "dirname": true}

// textFilters print what they read, and take it for no file name.
var textFilters = map[string]bool{
	"cat": true, "head": true, "tail": true, "wc": true, "tr": true, "uniq": true, "cut": true, "grep": true,
}

// skipPrinted marks what echo and printf only show, such as "$HOME": a text and no
// file. Not where another command gets it, as in "echo /etc/x | xargs cat", nor a
// pattern, which lists files. shown gets the statements whose output is only shown.
func skipPrinted(prog *syntax.File, skip map[*syntax.Word]bool, shown map[*syntax.Stmt]bool) {
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			return false
		case *syntax.Stmt:
			shown[n] = true
		case *syntax.BinaryCmd:
			if n.Op == syntax.AndStmt || n.Op == syntax.OrStmt {
				return true
			}
			filter, ok := n.Y.Cmd.(*syntax.CallExpr)
			return ok && len(filter.Args) > 0 && textFilters[filter.Args[0].Lit()]
		case *syntax.CallExpr:
			if len(n.Args) == 0 || n.Args[0].Lit() != "echo" && n.Args[0].Lit() != "printf" {
				return true
			}
			for _, w := range n.Args[1:] {
				_, pattern := zshExpands(w)
				skip[w] = skip[w] || !pattern
			}
		}
		return true
	})
}

// skipPattern marks the pattern of a search command as no path: "/api/v1" and
// "/start/,/end/p" are not files.
func skipPattern(call *syntax.CallExpr, skip map[*syntax.Word]bool) {
	args := call.Args
	name, _ := literalText(args[0])
	if handled, nextName, nextArgs := skipSpecialPattern(normCmd(name), args, skip); handled {
		return
	} else if nextArgs != nil {
		name, args = nextName, nextArgs
	}
	cmd, ok := patternCmds[normCmd(name)]
	if !ok {
		return
	}
	given, options := cmd.onlyFiles || slices.ContainsFunc(args, func(w *syntax.Word) bool { return w.Lit() == "--files" }), true
	for i := 1; i < len(args); i++ {
		text, ok := literalText(args[i])
		switch {
		case !ok:
			return
		case text == "" && normCmd(name) == "sed" && runtime.GOOS != "linux" && strings.HasSuffix(args[i-1].Lit(), "i"):
			// The empty suffix of BSD sed -i. GNU sed takes it for the script and
			// the next word for a file.
			if script, ok := literalText(args[min(i+1, len(args)-1)]); !ok || pathExists(script) {
				return
			}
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

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func skipSpecialPattern(cmd string, args []*syntax.Word, skip map[*syntax.Word]bool) (handled bool, nextName string, nextArgs []*syntax.Word) {
	switch {
	case cmd == "git" && len(args) > 1:
		if args = afterGitOptions(args); len(args) < 2 {
			return false, "", nil
		}
		switch args[1].Lit() {
		case "grep":
			return false, "grep", args[1:]
		case "log", "show", "rev-list":
			skipValues(args[2:], skip, "--grep -S -G")
			return true, "", nil
		case "commit", "tag", "merge", "stash", "notes":
			skipValues(args[2:], skip, "-m -am --message")
			return true, "", nil
		}
	case cmd == "hg", cmd == "npm", cmd == "docker", cmd == "podman":
		skipValues(args[1:], skip, "-m --message")
		return true, "", nil
	case cmd == "gh":
		skipValues(args[1:], skip, "-t --title -b --body")
		return true, "", nil
	case cmd == "go" && len(args) > 1 && args[1].Lit() == "test":
		skipValues(args[2:], skip, "-run -skip -bench -fuzz")
		return true, "", nil
	case textCmds[cmd]:
		for _, w := range args[1:] {
			skip[w] = true
		}
		return true, "", nil
	case cmd == "find":
		skipValues(args[1:], skip, "-name -iname -path -ipath -wholename -iwholename -regex -iregex -printf")
		return true, "", nil
	}
	return false, "", nil
}

// afterGitOptions is args without what stands between git and its command.
func afterGitOptions(args []*syntax.Word) []*syntax.Word {
	i := 1
	for i < len(args) && strings.HasPrefix(args[i].Lit(), "-") {
		if isOption("-C -c --git-dir --work-tree", args[i].Lit()) {
			i++
		}
		i++
	}
	return append(args[:1:1], args[min(i, len(args)):]...)
}

func skipValues(args []*syntax.Word, skip map[*syntax.Word]bool, options string) {
	for i, w := range args {
		text := w.Lit()
		if text == "" { // quoted: the option is the first part
			text, _ = literalText(w)
		}
		name, _, attached := strings.Cut(text, "=")
		switch {
		case !attached && len(text) > 2 && text[0] == '-' && text[1] != '-' && isOption(options, text[:2]):
			skip[w] = true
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
