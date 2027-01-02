package agent

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// pathChecker answers where shell operands land, by file identity through
// pathguard. A nil checker (no worktree) rejects every path.
type pathChecker struct {
	guard         *pathguard.Guard
	added         []*pathguard.Guard // of the directories added to the worktree
	changes       []string           // the homePlaces that the command was found to write to, by name
	roots         []os.FileInfo      // the worktree and the added directories
	worktree      string
	home          string
	homeKodeDir   string
	allowReadDirs []string
	skillDirOf    func(p string) string
	packageDirs   []string
	tmp           []*pathguard.Guard // the two tmp dirs of the project, once they exist
	tmpDir        string             // what $TMPDIR is for a command
	places        []homePlace        // what homePlaces found, nil before it looked
	tmpGuard      *pathguard.Guard   // its place in tmp, which a command may also write to; nil until it exists
	// dirs are the other directories a cd in the command may lead to, and lost
	// is set when one of them is unknown: relative paths are then unknown too.
	dirs []string
	lost bool
	// strayed are the directories outside of all that, which a cd may lead to. Only the rules
	// against reading ask for them: what is out there is asked about anyway, or allowed.
	strayed []string
	// aside are the directories that a program is told to work in, as "tar -C" is, by the
	// words of its call.
	aside map[syntax.Node][]string
	// at is where each word and statement runs, as far as trace can tell.
	at      map[syntax.Node]string
	newDirs newDirs // the calls that go below tmpDir by a variable
	// pwdSet is set when the command gives PWD, HOME or TMPDIR a value of its own.
	pwdSet bool
	// tmpSet is set when the command may give TMPDIR another value or none.
	tmpSet bool
	links  []string // what linksOf found
	// searched is set when the command may set CDPATH, which zsh searches for
	// a cd target before it takes it for a directory here.
	searched bool
	// dots is set when the command may set GLOB_DOTS, which makes "*" and "?"
	// match dot files.
	dots bool
	// reread is set when the command may set an option that changes what a
	// pattern matches in any other way: nothing it names can then be checked.
	reread bool
}

// maxDirs caps how many directories of one command are tracked.
const maxDirs = 64

// chdirCmds change the directory the rest of the command runs in.
var chdirCmds = map[string]bool{"cd": true, "chdir": true, "pushd": true}

// follow records every directory the cd calls of prog may lead to. Order,
// loops, failed cds, functions and subshells are not modelled: a relative path
// has to be fine from each of them, the worktree root included.
func (c *pathChecker) follow(prog *syntax.File, depth int) {
	if c == nil || depth > maxShellDepth {
		return
	}
	c.searched = c.searched || setsCdpath(prog)
	if depth == 0 {
		c.newDirs = findNewDirs(prog)
	}
	c.links = append(c.links, linksOf(prog)...)
	for range 2 { // a function body may run after a later cd
		syntax.Walk(prog, func(node syntax.Node) bool {
			for _, name := range namesSet(node) {
				c.assigned(name)
			}
			switch n := node.(type) {
			case *syntax.DeclClause:
				c.declared(n)
			case *syntax.ExtGlob:
				// The D qualifier of "*(D)" matches dot files too.
				c.dots = c.dots || n.Pattern != nil && strings.Contains(n.Pattern.Value, "D")
			case *syntax.Stmt:
				if script, _, found, readable := shellString(n); found && readable {
					if sub, err := parseShell(script); err == nil {
						c.follow(sub, depth+1)
					}
				}
			case *syntax.CallExpr:
				c.namedBy(n)
				c.followCall(n)
			}
			return true
		})
	}
}

// declared notes what "export "$x"" and "local PWD" may do to the places.
func (c *pathChecker) declared(decl *syntax.DeclClause) {
	for _, as := range decl.Args {
		switch {
		case as.Name != nil && decl.Variant.Value != "export":
			c.assigned(as.Name.Value)
		case as.Name == nil && as.Value != nil:
			text, ok := literalText(as.Value)
			if name, _, given := strings.Cut(text, "="); given {
				c.assigned(name)
			}
			if !ok {
				c.pwdSet, c.tmpSet = true, true
			}
		}
	}
}

// namedBy notes what "printf -v TMPDIR", "builtin unset TMPDIR" and "read $n" may do to
// the places.
func (c *pathChecker) namedBy(call *syntax.CallExpr) {
	if len(call.Args) > 0 && callEffect(call) != quiet {
		for _, w := range call.Args[1:] {
			text, _ := literalText(w)
			name, _, _ := strings.Cut(text, "=")
			c.assigned(name)
		}
	}
	if setsByName(call) {
		c.pwdSet, c.tmpSet = true, true
	}
}

// setsByName reports whether call gives a variable a value whose name cannot be read, as
// in "read $n".
func setsByName(call *syntax.CallExpr) bool {
	if len(call.Args) == 0 {
		return false
	}
	name, _ := literalText(call.Args[0])
	return namingBuiltins[name] && slices.ContainsFunc(call.Args[1:], func(w *syntax.Word) bool { _, ok := literalText(w); return !ok })
}

// linksOf are the names that the command gives to symbolic links. A cd through one goes
// somewhere else than its path says.
func linksOf(prog *syntax.File) (names []string) {
	// The first round finds the links, the second what mv and cp then call them.
	for _, programs := range [][]string{{"ln"}, {"mv", "cp"}} {
		syntax.Walk(prog, func(node syntax.Node) bool {
			call, ok := node.(*syntax.CallExpr)
			if !ok || len(call.Args) < 3 || !slices.Contains(programs, path.Base(call.Args[0].Lit())) {
				return true
			}
			last := len(call.Args) - 1
			from := make([]string, 0, last)
			for _, w := range call.Args[1:last] {
				from = append(from, lastName(w))
			}
			if programs[0] == "mv" && !slices.ContainsFunc(from, func(f string) bool { return slices.Contains(names, f) }) {
				return true
			}
			if name := lastName(call.Args[last]); name != "." && name != "/" {
				names = append(names, name)
			} else { // each is named like what it leads to
				names = append(names, from...)
			}
			return true
		})
	}
	return names
}

// lastName is what stands behind the last slash of w, or "" when that cannot be read.
func lastName(w *syntax.Word) string {
	if text, ok := literalText(w); ok {
		return filepath.Base(text)
	}
	parts := w.Parts
	if q, quoted := parts[len(parts)-1].(*syntax.DblQuoted); quoted && len(q.Parts) > 0 {
		parts = q.Parts
	}
	if lit, ok := parts[len(parts)-1].(*syntax.Lit); ok && strings.Contains(lit.Value, "/") {
		return filepath.Base(lit.Value)
	}
	return ""
}

// throughLink reports whether target may lead through a link that the command makes.
func (c *pathChecker) throughLink(target string) bool {
	return slices.ContainsFunc(c.links, func(link string) bool {
		return link == "" || slices.Contains(strings.Split(target, "/"), link)
	})
}

// assigned notes that the command gives the variable name a value.
func (c *pathChecker) assigned(name string) {
	c.pwdSet = c.pwdSet || slices.Contains([]string{"PWD", "HOME", "TMPDIR"}, name)
	c.tmpSet = c.tmpSet || name == "TMPDIR"
	c.dots = c.dots || name == "options"
	// zsh's options array, and bash's list that also matches dot files.
	c.reread = c.reread || name == "options" || name == "GLOBIGNORE"
}

func (c *pathChecker) followCall(call *syntax.CallExpr) {
	if c.newDirs.unnamed[call] {
		c.enter(c.tmpDir) // it is empty, and less can be reached from it than from here
		return
	}
	if below, ok := c.cdsToTmp(call); ok {
		c.enter(c.tmpDir + below)
		return
	}
	if below, ok := cdsBelow(call, "PWD"); ok && !c.pwdSet && !c.throughLink(below) {
		if below != "" {
			c.enter("." + below)
		}
		return
	}
	if cdsToTop(call) {
		return // to the worktree root, where the command begins
	}
	words := readCall(call.Args)
	c.dots = c.dots || setsGlobDots(words)
	c.reread = c.reread || changesPatterns(words)
	if words.nameHidden() {
		if runsAFile(call.Args) {
			return
		}
		// "x=cd; $x sub": any directory it names may be where it goes.
		c.lost = c.lost || c.searched || mayGoAnywhere(call.Args)
		for _, word := range words.known {
			if c.inside(word) {
				c.enter(word)
			}
		}
		return
	}
	c.lost = c.lost || blockCd(words.known)
	for _, view := range ruleViews(words.known) {
		if chdirCmds[normCmd(view[0])] {
			target, ok := cdTarget(view)
			c.lost = c.lost || c.searched || !ok || words.inexact() || c.throughLink(target)
			c.enter(target)
			if last := view[len(view)-1]; words.inexact() || !ok && (len(view) == 1 || isCdOption(last)) {
				c.stray(c.home) // "cd" alone goes there, and "cd $D" may
			}
		}
	}
	c.worksIn(call, words.known)
}

// worksIn notes the directories that the options of a call have its program work in.
func (c *pathChecker) worksIn(call *syntax.CallExpr, argv []string) {
	for i, a := range argv {
		dir, given := "", false
		for _, option := range []string{"--directory=", "--chdir=", "-C"} {
			if rest, ok := strings.CutPrefix(a, option); ok && rest != "" {
				dir, given = rest, true
			}
		}
		if slices.Contains([]string{"-C", "--directory", "--chdir"}, a) && i+1 < len(argv) {
			dir, given = argv[i+1], true
		}
		if !given {
			continue
		}
		for _, p := range slices.Concat(c.from(dir), c.outsideFrom(dir)) {
			if place := c.landsAt(p); isDir(place) {
				if c.aside == nil {
					c.aside = map[syntax.Node][]string{}
				}
				for _, w := range call.Args {
					c.aside[w] = append(c.aside[w], place)
				}
			}
		}
	}
}

// runsAFile reports whether the first word of args that cannot be read is a path
// in quotes, such as "$TMPDIR/run.sh": whatever the variable holds, a name with a
// slash in it is no cd.
func runsAFile(args []*syntax.Word) bool {
	i := slices.IndexFunc(args, func(w *syntax.Word) bool { _, ok := literalText(w); return !ok })
	if i < 0 || len(args[i].Parts) != 1 {
		return false
	}
	quoted, ok := args[i].Parts[0].(*syntax.DblQuoted)
	return ok && !quoted.Dollar && slices.ContainsFunc(quoted.Parts, func(p syntax.WordPart) bool {
		lit, ok := p.(*syntax.Lit)
		return ok && strings.Contains(lit.Value, "/")
	})
}

// mayGoAnywhere reports whether args, whose program cannot be read, is a cd to a
// place that cannot be told if that program is cd: home, for one without a
// target, or a target that cannot be read either.
func mayGoAnywhere(args []*syntax.Word) bool {
	i := slices.IndexFunc(args, func(w *syntax.Word) bool { _, ok := literalText(w); return !ok })
	for _, w := range args[:max(i, 0)] {
		if text, _ := literalText(w); text != "builtin" && text != "command" && text != "noglob" && text != "nocorrect" && !strings.HasPrefix(text, "-") {
			return false // it runs in a process of its own
		}
	}
	rest := slices.DeleteFunc(slices.Clone(args[i+1:]), func(w *syntax.Word) bool {
		text, ok := literalText(w)
		return ok && strings.HasPrefix(text, "-") && text != "-"
	})
	return len(rest) == 0 || len(rest) == 1 && !isLiteral(rest[0])
}

func isLiteral(w *syntax.Word) bool {
	text, ok := literalText(w)
	return ok && text != "-" // cd - goes back to where it was
}

func (c *pathChecker) enter(target string) {
	c.stray(c.outsideFrom(target)...)
	places := c.from(target)
	for i, p := range places {
		if len(c.dirs) > maxDirs || !c.inside(p) {
			c.stray(places[i:]...)
			c.lost = true
			return
		}
		if dir := c.landsAt(p); isDir(dir) && !slices.Contains(c.dirs, dir) {
			c.dirs = append(c.dirs, dir)
		}
	}
}

func (c *pathChecker) stray(places ...string) {
	for _, p := range places {
		if dir := c.landsAt(p); len(c.strayed) < maxDirs && isDir(dir) && !slices.Contains(c.strayed, dir) {
			c.strayed = append(c.strayed, dir)
		}
	}
}

// outsideFrom is what p, which is no absolute path, names from each directory in strayed.
func (c *pathChecker) outsideFrom(p string) (out []string) {
	if c == nil || p == "" || filepath.IsAbs(c.expandTilde(p)) {
		return nil
	}
	for _, d := range c.strayed {
		out = append(out, d+"/"+p)
	}
	return out
}

// elsewhere is what p, a path in the word w, names outside the directories that from knows.
// sure says that it is this file and no other: kode knows where the word stands, or there is
// no file of that name here.
func (c *pathChecker) elsewhere(w *syntax.Word, p string) (places []string, sure bool) {
	if c == nil || p == "" || filepath.IsAbs(c.expandTilde(p)) {
		return nil, false
	}
	for _, d := range c.aside[w] {
		places = append(places, d+"/"+p)
	}
	if dir := c.at[w]; dir != "" {
		return append(places, dir+"/"+p), true
	}
	here := func(q string) bool { _, err := os.Lstat(c.landsAt(q)); return err == nil }
	return append(places, c.outsideFrom(p)...), !slices.ContainsFunc(c.from(p), here)
}

// setsCdpath reports whether prog may give cd other directories to search:
// it names CDPATH or the cdpath array anywhere but where it unsets or empties
// it.
func setsCdpath(prog *syntax.File) bool {
	found := false
	mentions := func(s string) { found = found || strings.Contains(strings.ToLower(s), "cdpath") }
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CallExpr:
			return len(n.Args) == 0 || n.Args[0].Lit() != "unset"
		case *syntax.Assign:
			if n.Value != nil {
				value, ok := literalText(n.Value)
				if ok && value == "" {
					return false
				}
			} else if n.Array == nil {
				return false
			}
			if n.Name != nil {
				mentions(n.Name.Value)
			}
		case *syntax.WordIter:
			mentions(n.Name.Value)
		case *syntax.ParamExp:
			if n.Param != nil {
				mentions(n.Param.Value)
			}
		case *syntax.Word:
			text, _ := literalText(n)
			mentions(text)
		}
		return !found
	})
	return found
}

// setsGlobDots reports whether a call may set GLOB_DOTS: setopt and its kin
// naming it, by name or as -4, or given words kode cannot read.
func setsGlobDots(words callWords) bool {
	for _, view := range ruleViews(words.known) {
		switch normCmd(view[0]) {
		case "setopt", "unsetopt", "set", "emulate":
			return words.inexact() || slices.ContainsFunc(view[1:], func(arg string) bool {
				name := strings.ToLower(strings.ReplaceAll(arg, "_", ""))
				return strings.Contains(name, "globdots") || strings.Contains(name, "dotglob") ||
					len(arg) > 1 && (arg[0] == '-' || arg[0] == '+') && strings.ContainsRune(arg, '4')
			})
		}
	}
	return false
}

// patternSafeOptions are the shell options that leave the matching of file
// names alone, written without "_", "-" and the "no" that negates one.
var patternSafeOptions = map[string]bool{
	"allexport": true, "badpattern": true, "clobber": true, "errexit": true, "errreturn": true, "errtrace": true,
	"expandaliases": true, "failglob": true, "functrace": true, "glob": true, "help": true, "inheriterrexit": true,
	"lastpipe": true, "localoptions": true, "localtraps": true, "login": true, "match": true, "monitor": true,
	"nomatch": true, "notify": true, "nounset": true, "nullglob": true, "pipefail": true, "posix": true,
	"profile": true, "rc": true, "rcfile": true, "rcs": true, "unset": true, "verbose": true, "version": true,
	"xtrace": true,
}

// patternSafeLetters are the same, as letters of set or of a shell's flags.
const patternSafeLetters = "abcefhilmnsuvxBCEFGHT3"

func keepsPatterns(option string) bool {
	name := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(option))
	return patternSafeOptions[name] || patternSafeOptions[strings.TrimPrefix(name, "no")]
}

// changesPatterns reports whether a call may set an option that changes what
// a pattern matches: setopt, shopt and emulate by name, set and a shell by
// their flags.
func changesPatterns(words callWords) bool {
	// held keeps the words kode cannot read, which may name any option.
	for _, view := range ruleViews(words.held) {
		switch cmd := normCmd(view[0]); {
		case cmd == "emulate":
			return true
		case cmd == "setopt" || cmd == "unsetopt":
			return slices.ContainsFunc(view[1:], func(a string) bool {
				if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+") {
					return flagsChangePatterns([]string{a}, true)
				}
				return !keepsPatterns(a)
			})
		case cmd == "shopt":
			return slices.ContainsFunc(view[1:], func(a string) bool { return !strings.HasPrefix(a, "-") && !keepsPatterns(a) })
		case cmd == "set":
			return flagsChangePatterns(view[1:], true)
		case shells[cmd]:
			return flagsChangePatterns(view[1:], false)
		}
	}
	return false
}

// flagsChangePatterns reads the leading flags of set or of a shell, up to its
// first operand. unreadIsFlag counts an operand kode cannot read as a flag, as
// it may be to set; to a shell it is the script.
func flagsChangePatterns(args []string, unreadIsFlag bool) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-" {
			return false
		}
		if len(a) < 2 || a[0] != '-' && a[0] != '+' {
			return unreadIsFlag && unreadableWord(a)
		}
		if a[1] == '-' {
			if !keepsPatterns(a[2:]) {
				return true
			}
			continue
		}
		for _, letter := range a[1:] {
			switch {
			case letter == 'o' || letter == 'O':
				if i+1 < len(args) {
					if i++; !keepsPatterns(args[i]) {
						return true
					}
				}
			case letter == 'A': // set -A name values
				return false
			case !strings.ContainsRune(patternSafeLetters, letter):
				return true
			}
		}
	}
	return false
}

// rereads reports whether the command may change what its patterns match.
func (c *pathChecker) rereads() bool {
	return c != nil && c.reread
}

// hiddenMatch reports whether Go matched a dot file that zsh leaves out: a
// wildcard component matches one only when it spells the leading dot. The two
// are aligned from the end, since Go cleans the directory part of a match.
func hiddenMatch(pattern, match string) bool {
	want, got := strings.Split(filepath.Clean(pattern), "/"), strings.Split(match, "/")
	for i := 1; i <= min(len(want), len(got)); i++ {
		part := want[len(want)-i]
		if strings.ContainsAny(part, "*?[") && !strings.HasPrefix(part, ".") && strings.HasPrefix(got[len(got)-i], ".") {
			return true
		}
	}
	return false
}

// newPathChecker is built per evaluation so that ~/.kode, .git or the project
// tmp dir created during the session is still recognised by identity.
func newPathChecker(a *Authorizer) *pathChecker {
	a.session.mu.RLock()
	readDirs := a.session.allowReadDirs
	a.session.mu.RUnlock()
	c := &pathChecker{
		worktree:      a.worktreeRoot,
		home:          a.userHome,
		homeKodeDir:   a.homeKodeDir,
		allowReadDirs: readDirs,
		skillDirOf:    a.SkillDirOf,
		packageDirs:   a.packageDirs,
	}
	if c.guard = c.addRoot(a.worktreeRoot, a.homeKodeDir); c.guard == nil {
		return nil
	}
	for _, dir := range a.addedDirs {
		if g := c.addRoot(dir, a.homeKodeDir); g != nil { // one that is gone is outside
			c.added = append(c.added, g)
		}
	}
	c.tmpDir = a.sandboxTmp
	for _, dir := range []string{a.projectTmp, a.sandboxTmp} {
		if t, err := pathguard.New(dir, ""); dir != "" && err == nil {
			c.tmp = append(c.tmp, t)
			if dir == a.sandboxTmp {
				c.tmpGuard = t
				if info, err := os.Stat(dir); err == nil {
					c.roots = append(c.roots, info) // not to be deleted as a whole
				}
			}
		}
	}
	return c
}

func (c *pathChecker) addRoot(dir, kodeHome string) *pathguard.Guard {
	if dir == "" {
		return nil
	}
	g, err := pathguard.New(dir, kodeHome)
	if err != nil {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil
	}
	c.roots = append(c.roots, info)
	return g
}

// deviceFiles hold no data, so naming them never reads outside the worktree.
var deviceFiles = map[string]bool{
	"/dev/null": true, "/dev/zero": true, "/dev/random": true, "/dev/urandom": true,
	"/dev/stdin": true, "/dev/stdout": true, "/dev/stderr": true, "/dev/tty": true,
}

// outside reports whether s, as returned by from, names a path outside the
// worktree, the added directories and the project tmp dir. s counts as a path when it is absolute, starts with "~",
// contains "/", or names an existing entry of the worktree (such as "..").
// Without a worktree every such path is outside.
func (c *pathChecker) outside(s string) bool {
	if c == nil {
		return s != "" && (filepath.IsAbs(s) || strings.HasPrefix(s, "~") || strings.Contains(s, "/"))
	}
	switch {
	case s == "" || namesNothing(s):
		return false
	case c.lost && !filepath.IsAbs(s):
		return true
	case filepath.IsAbs(s):
		if deviceFiles[filepath.Clean(s)] {
			return false
		}
	case !strings.Contains(s, "/"):
		if _, err := os.Lstat(filepath.Join(c.worktree, s)); err != nil {
			return false
		}
	}
	return !c.inside(s)
}

// namesNothing reports whether a part of p is longer than the name of a file can
// be, such as the code that "python -c" gets.
func namesNothing(p string) bool {
	const maxName = 255
	return len(p) > maxName && slices.ContainsFunc(strings.Split(p, "/"), func(part string) bool { return utf8.RuneCountInString(part) > maxName })
}

// inside reports whether p resolves into the worktree or an added directory
// (but not ~/.kode, nor to the secrets of a home), or into the project tmp dir.
func (c *pathChecker) inside(p string) bool {
	if c.passes(p, (*pathguard.Guard).CheckRead) {
		return !c.homeSecret(p)
	}
	return slices.ContainsFunc(c.tmp, func(tmp *pathguard.Guard) bool { return c.lands(p, tmp) })
}

// lands reports whether p resolves into the directory of g.
func (c *pathChecker) lands(p string, g *pathguard.Guard) bool {
	loc, err := c.guard.Locate(p)
	if err != nil {
		return false
	}
	in, err := g.Locate(loc.Abs)
	return err == nil && in.InWorktree
}

// passes reports whether check lets p through for the worktree or, when it
// only finds p outside of that, for an added directory.
func (c *pathChecker) passes(p string, check func(*pathguard.Guard, string) error) bool {
	err := check(c.guard, p)
	if !errors.Is(err, pathguard.ErrOutsideWorktree) {
		return err == nil
	}
	abs := c.landsAt(p)
	return slices.ContainsFunc(c.added, func(g *pathguard.Guard) bool { return check(g, abs) == nil })
}

// expandTilde replaces a leading "~" the way the shell does. "~user" and "~-"
// are taken as siblings of the home directory, which is outside the worktree
// either way; from has already replaced "~+".
func (c *pathChecker) expandTilde(s string) string {
	if !strings.HasPrefix(s, "~") {
		return s
	}
	head, tail, _ := strings.Cut(s[1:], "/")
	dir := filepath.Join(filepath.Dir(c.home), head)
	if head == "" {
		dir = c.home
	}
	if tail == "" {
		return dir
	}
	return dir + "/" + tail
}

// named writes out the directory names that pathText leaves as placeholders.
func (c *pathChecker) named(s string) string {
	if c == nil {
		return s
	}
	return strings.NewReplacer(pwdName, filepath.Base(c.worktree), homeName, filepath.Base(c.home)).Replace(s)
}

// from returns p as seen from every directory the command may be in, with a
// leading "~" expanded.
func (c *pathChecker) from(p string) []string {
	if c == nil {
		return []string{p}
	}
	if p == "~+" || strings.HasPrefix(p, "~+/") {
		p = "." + p[2:] // the directory the command is in
	}
	p = c.expandTilde(p)
	out := []string{p}
	if p == "" || filepath.IsAbs(p) {
		return out
	}
	for _, d := range c.dirs {
		out = append(out, d+"/"+p)
	}
	return out
}

// everywhere reports whether ok holds for p from every directory the command
// may be in.
func (c *pathChecker) everywhere(p string, ok func(string) bool) bool {
	return c != nil && !c.lost && !slices.ContainsFunc(c.from(p), func(q string) bool { return !ok(q) })
}

// there reports whether p names something that exists, from any directory the command may be
// in, and with plain whether that is no directory.
func (c *pathChecker) there(p string, plain bool) bool {
	return slices.ContainsFunc(c.from(p), func(q string) bool {
		if c != nil && !filepath.IsAbs(q) {
			q = filepath.Join(c.worktree, q)
		}
		if info, err := os.Stat(q); err == nil {
			return !plain || !info.IsDir()
		}
		return pathExists(q)
	})
}

// begun reports whether p is the beginning of a name that is there.
func (c *pathChecker) begun(p string) bool {
	return slices.ContainsFunc(c.from(p), func(q string) bool {
		if c != nil && !filepath.IsAbs(q) {
			q = filepath.Join(c.worktree, q)
		}
		names, err := filepath.Glob(globEscape.Replace(q) + "*")
		return err == nil && len(names) > 0
	})
}

// landsAt is the absolute path p resolves to, or p when it does not resolve.
func (c *pathChecker) landsAt(p string) string {
	if c == nil {
		return p
	}
	loc, err := c.guard.Locate(p)
	if err != nil {
		return p
	}
	return loc.Abs
}

// globEscape keeps the worktree's own name from being read as a pattern.
var globEscape = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// maxListed bounds the names one pattern is checked by. A glob with more of
// them is not fully checked, and counts as leading out of the workspace.
const maxListed = 4096

// glob returns the files pattern matches. all is false when not every one of
// them was found: there are too many, or zsh follows links all the way down
// ("***").
func (c *pathChecker) glob(pattern string) (matches []string, all bool) {
	matches, err := c.expand(pattern)
	switch {
	case err != nil || len(matches) > maxListed || strings.Contains(pattern, "***"):
		return nil, false
	case !strings.Contains(pattern, "**"):
		return matches, true
	}
	// Go reads "**" as "*", which still finds what lies behind a link.
	deeper, all := c.descend(pattern)
	return append(matches, deeper...), all
}

// descend matches pattern, which holds "**", against the tree it starts in, as
// zsh does: "**/" stands for any number of directories, none of them a link,
// and a wildcard matches no name that starts with a dot. all is false when the
// tree holds more than maxListed names.
func (c *pathChecker) descend(pattern string) (matches []string, all bool) {
	root, segments, hidden, ok := c.deepPattern(pattern)
	if !ok {
		return nil, false
	}
	seen := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return fs.SkipDir // zsh cannot read it either
		case p == root:
			return nil
		case hidden(d.Name()) && d.IsDir():
			return fs.SkipDir
		case hidden(d.Name()):
			return nil
		}
		if seen++; seen > maxListed {
			return fs.SkipAll
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
		if matchRuleSegments(segments, strings.Split(rel, "/")) {
			matches = append(matches, p)
		}
		return nil
	})
	return matches, err == nil && seen <= maxListed
}

// deepPattern parts pattern into the directory that it starts in and what it says of the names
// below that. hidden reports whether it passes over a name. ok is false when there is no telling.
func (c *pathChecker) deepPattern(pattern string) (root string, segments []string, hidden func(name string) bool, ok bool) {
	if c == nil {
		return "", nil, nil, false
	}
	literal, rest := c.literalDir(pattern)
	root = cmp.Or(literal, "/")
	segments = textutil.PathSegments(classBracket.ReplaceAllString(rest, "?"))
	for len(segments) > 0 && !strings.ContainsAny(segments[0], `*?[\`) {
		root, segments = filepath.Join(root, segments[0]), segments[1:]
	}
	if len(segments) == 0 || slices.Contains(segments, "..") {
		return "", nil, nil, false
	}
	if last := len(segments) - 1; segments[last] == "**" {
		segments[last] = "*" // "**/" alone recurses
	}
	return root, segments, func(name string) bool {
		return !c.dots && strings.HasPrefix(name, ".") && !slices.ContainsFunc(segments, func(s string) bool {
			ok, err := path.Match(s, name)
			return strings.HasPrefix(s, ".") && err == nil && ok
		})
	}, true
}

// literalDir splits pattern, made absolute, into the directory the command is
// in, which is a name and not a pattern, and the rest. dir is empty when the
// pattern starts in none of them.
func (c *pathChecker) literalDir(pattern string) (dir, rest string) {
	if !filepath.IsAbs(pattern) {
		pattern = c.worktree + "/" + pattern
	}
	for _, d := range slices.Concat(c.dirs, []string{c.worktree}) {
		if len(d) > len(dir) && strings.HasPrefix(pattern, d+"/") {
			dir = d
		}
	}
	return dir, pattern[len(dir):]
}

// linksOut reports whether zsh's expansion of pattern, a path inside the
// workspace as written, may leave it through a link for somewhere this use may
// not reach unasked: by a match, or by a directory a wildcard passes through.
// link names the match that leaves, when there is one.
func (c *pathChecker) linksOut(pattern string, use wordUse, partial bool) (link string, out bool) {
	if c == nil {
		return "", false
	}
	if link, out = c.linksNear(pattern, use, partial); out || !strings.Contains(pattern, "**") {
		return link, out
	}
	return c.deepLinkOut(pattern, use, partial)
}

// linksNear is linksOut where "**/" stands for one directory or for none, as Go has it.
func (c *pathChecker) linksNear(pattern string, use wordUse, partial bool) (link string, out bool) {
	// "**/" stands for no directory as well as for any number of them.
	if before, after, found := strings.Cut(pattern, "**/"); found && !strings.HasSuffix(before, "*") {
		if c.outside(before + after) {
			return "", true
		}
		if link, out = c.linksNear(before+after, use, partial); out {
			return link, true
		}
	}
	for i := 1; i <= len(pattern); i++ {
		prefix := pattern[:i]
		if i < len(pattern) && pattern[i] != '/' || !strings.ContainsAny(prefix, "*?[") {
			continue
		}
		if strings.Contains(prefix, "***") {
			return "", true // zsh follows links all the way down
		}
		if prefix == "**" || strings.HasSuffix(prefix, "/**") {
			continue // "**/" alone follows none
		}
		matches, err := c.expand(prefix)
		matches = slices.DeleteFunc(matches, func(m string) bool { return linkedRecursion(prefix, m) })
		if err != nil || len(matches) > maxListed {
			return "", true
		}
		// A link may lead to software or documentation, which reads by name.
		i := slices.IndexFunc(matches, func(m string) bool {
			return !c.inside(m) && !c.systemReadOK(c.landsAt(m), use, partial)
		})
		if i >= 0 {
			return strings.TrimPrefix(matches[i], c.worktree+"/"), true
		}
	}
	return "", false
}

// linkedRecursion reports whether match passes a link where pattern has "**",
// which zsh does not follow. The two are aligned from the end.
func linkedRecursion(pattern, match string) bool {
	want, got := strings.Split(filepath.Clean(pattern), "/"), strings.Split(match, "/")
	for i, part := range want {
		n := len(got) - len(want) + i + 1
		if part != "**" || n <= 0 {
			continue
		}
		if info, err := os.Lstat(strings.Join(got[:n], "/")); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// classBracket is a bracket expression holding a named class such as
// "[[:alpha:]]", which Go's matcher reads as plain characters.
var classBracket = regexp.MustCompile(`\[[^\[\]/]*\[:[A-Za-z]+:\](?:\[:[A-Za-z]+:\]|[^\[\]/])*\]`)

// expand returns the files zsh matches for pattern, read by Go's rules, with
// each classBracket widened to "?": Go may then match more than zsh does.
func (c *pathChecker) expand(pattern string) ([]string, error) {
	if c != nil {
		literal, rest := c.literalDir(pattern)
		pattern = globEscape.Replace(literal) + classBracket.ReplaceAllString(rest, "?")
	}
	matches, err := filepath.Glob(pattern)
	if c != nil && !c.dots {
		matches = slices.DeleteFunc(matches, func(m string) bool { return hiddenMatch(pattern, m) })
	}
	return matches, err
}

// list returns what pattern, which starts with a wildcard, expands to from
// every directory the command may be in, as the program gets it. ok is false
// when there are too many to list.
func (c *pathChecker) list(pattern string) (names []string, ok bool) {
	for _, dir := range append([]string{c.worktree}, c.dirs...) {
		matches, err := c.expand(dir + "/" + pattern)
		if err != nil || len(names)+len(matches) > maxListed {
			return nil, false
		}
		for _, m := range matches {
			names = append(names, strings.TrimPrefix(m, dir+"/"))
		}
	}
	return names, true
}

// readable reports whether p lies inside the worktree or an added directory
// and outside ~/.kode, or in the temporary directory of the project.
func (c *pathChecker) readable(p string) bool { return c.everywhere(p, c.inside) }

// writable is readable without the logs of kode, and also keeps p out of git metadata. Besides identity,
// any component spelled ".git" in any case counts, which covers a .git that
// does not exist yet.
func (c *pathChecker) writable(p string) bool {
	return c.writableBut(p, func(q string) bool { return c.placeOf(q) != nil })
}

// copyable is writable for what stays as it is, such as the source of a copy: config.HomePrograms
// and the files of skills may be read.
func (c *pathChecker) copyable(p string) bool { return c.writableBut(p, c.homeSecret) }

func (c *pathChecker) writableBut(p string, closed func(string) bool) bool {
	if !c.everywhere(p, func(q string) bool {
		return c.passes(q, (*pathguard.Guard).CheckWrite) && !closed(q) || c.tmpGuard != nil && c.lands(q, c.tmpGuard)
	}) {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// isRoot reports whether p resolves to the worktree root itself, or to an
// added directory.
func (c *pathChecker) isRoot(p string) bool {
	return !c.everywhere(p, func(q string) bool {
		info, err := os.Stat(c.landsAt(q))
		return err != nil || !slices.ContainsFunc(c.roots, func(r os.FileInfo) bool { return os.SameFile(info, r) })
	})
}

func (c *pathChecker) allReadable(paths []string) bool {
	for _, p := range paths {
		if !c.readable(p) {
			return false
		}
	}
	return true
}
