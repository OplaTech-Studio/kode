package agent

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// tracer follows the cd calls of a command in their order and notes where each
// word and statement of it runs. "mkdir x && cd x && go test; cd .. && rm -r x"
// never leaves the workspace, although its last cd would from the root. Where that
// cannot be told, as after a cd in a branch, it notes nothing, and pathChecker.from
// answers with every directory that is possible.
type tracer struct {
	c      *pathChecker
	at     map[syntax.Node]string
	made   map[string]bool // directories that the command makes
	gone   []string        // what it takes away
	lost   bool            // it takes away what kode cannot tell
	pushed bool            // it has used pushd, so popd leads somewhere
}

// place is where a command goes on: a directory, "" for nobody knows. It is only
// sure when no cd on the way can have failed or been left out. fine says that what
// led there cannot fail, so what stands behind "&&" runs.
type place struct {
	dir        string
	sure, fine bool
}

// trace notes the directories for prog, which begins in dir.
func (c *pathChecker) trace(prog *syntax.File, dir string) {
	if c == nil || c.searched || c.pwdSet {
		return
	}
	if c.at == nil {
		c.at = map[syntax.Node]string{}
	}
	t := tracer{c: c, at: c.at, made: map[string]bool{}}
	t.stmts(prog.Stmts, place{dir: dir, sure: true})
}

func (t *tracer) stmts(list []*syntax.Stmt, in place) place {
	for _, st := range list {
		if !in.sure {
			return place{} // the one before may have failed, and this one runs all the same
		}
		in = t.stmt(st, in)
	}
	return in
}

// within is stmts for a list that only runs when everything before it did.
func (t *tracer) within(list []*syntax.Stmt, in place) place {
	out := t.stmts(list, place{dir: in.dir, sure: true})
	out.sure, out.fine = out.sure && in.sure, false
	return out
}

func (t *tracer) stmt(st *syntax.Stmt, in place) place {
	if in.dir == "" {
		return in
	}
	t.at[st] = in.dir
	for _, r := range st.Redirs {
		t.note(r, in)
	}
	forget := t.mark()
	out := t.command(st, in)
	plain := !st.Negated && safeRedirs(st)
	if !plain || st.Background || st.Coprocess {
		forget()
	}
	switch {
	case st.Background || st.Coprocess: // it went there by itself
		return place{dir: in.dir, sure: in.sure}
	case out.dir != in.dir && !plain:
		return place{}
	}
	out.fine = out.fine && plain
	return out
}

func (t *tracer) command(st *syntax.Stmt, in place) place {
	switch cmd := st.Cmd.(type) {
	case nil:
		return place{dir: in.dir, sure: in.sure}
	case *syntax.CallExpr:
		t.note(cmd, in)
		return t.call(cmd, in)
	case *syntax.Block:
		return t.within(cmd.Stmts, in)
	case *syntax.Subshell:
		t.within(cmd.Stmts, in)
		return place{dir: in.dir, sure: in.sure}
	case *syntax.BinaryCmd:
		return t.binary(cmd, in)
	}
	if movesInside(st.Cmd) {
		return place{}
	}
	t.note(st.Cmd, in) // a loop or a condition
	return place{dir: in.dir, sure: in.sure}
}

func (t *tracer) binary(cmd *syntax.BinaryCmd, in place) place {
	switch cmd.Op {
	case syntax.AndStmt:
		left := t.stmt(cmd.X, in)
		forget := t.mark()
		out := t.stmt(cmd.Y, left)
		if !left.fine { // what stands before it may fail, and this is left out
			out.sure = out.sure && out.dir == left.dir
			forget()
		}
		out.fine = out.fine && left.fine
		return out
	case syntax.OrStmt:
		out := t.stmt(cmd.X, in)
		if _, plain := cmd.X.Cmd.(*syntax.CallExpr); plain && out.dir != in.dir {
			if out.sure && !movesInside(cmd.Y) {
				return out // "cd x || exit": what stands behind it does not run
			}
			return place{}
		}
		defer t.mark()()
		if !out.sure || t.stmt(cmd.Y, out).dir != out.dir {
			return place{}
		}
		return place{dir: out.dir, sure: true}
	}
	t.stmt(cmd.X, in)
	if t.stmt(cmd.Y, in).dir != in.dir {
		return place{} // zsh runs the last command of a pipe itself
	}
	return place{dir: in.dir, sure: in.sure}
}

// note writes down that node runs in the directory of in, and follows what it
// starts to read the output of.
func (t *tracer) note(node syntax.Node, in place) {
	syntax.Walk(node, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.CmdSubst:
			t.within(n.Stmts, in)
			return false
		case *syntax.ProcSubst:
			t.within(n.Stmts, in)
			return false
		case *syntax.Word, *syntax.Stmt:
			t.at[n] = in.dir
		case *syntax.CallExpr:
			words := readCall(n.Args)
			for _, view := range ruleViews(words.known) {
				t.remove(in.dir, view, words.inexact())
			}
		}
		return true
	})
}

// changesTree are the git commands that may take a directory away. A stash seldom
// does, and is often put around a look at the files as they were.
var changesTree = []string{
	"rm", "mv", "clean", "checkout", "switch", "reset", "restore", "merge", "pull", "rebase", "revert", "cherry-pick", "bisect",
	"am", "apply", "read-tree", "sparse-checkout", "worktree", "submodule",
}

// remove notes what a command takes away.
func (t *tracer) remove(dir string, view []string, inexact bool) {
	args := view[1:]
	names := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return strings.HasPrefix(a, "-") })
	switch name := normCmd(view[0]); name {
	case "rm":
		if !slices.ContainsFunc(args, func(a string) bool {
			return a == "--recursive" || a == "--dir" || strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "rRd")
		}) {
			return // it leaves directories alone
		}
	case "mv", "rmdir", "srm", "trash":
	case "find":
		inexact, names = findRisks(view), nil
	case "git":
		i, ok := gitSubcommand(args)
		inexact, names = ok && slices.Contains(changesTree, args[i]), nil
	default:
		return
	}
	t.lost = t.lost || inexact || names != nil && len(names) == 0 // xargs reads them
	for _, a := range names {
		t.gone = append(t.gone, t.join(dir, a))
	}
	maps.DeleteFunc(t.made, func(made string, _ bool) bool { return t.isGone(made) })
}

// isGone reports whether the command may have taken dir away, or one above it.
func (t *tracer) isGone(dir string) bool {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return t.lost || slices.ContainsFunc(t.gone, func(gone string) bool {
		if info, err := os.Stat(gone); err == nil {
			return upwards(dir, sameAs(info))
		}
		return upwards(dir, func(p string) bool { return p == gone })
	})
}

// mark returns a function for a part that may not have run: it forgets the
// directories that were made since.
func (t *tracer) mark() (forget func()) {
	before := maps.Clone(t.made)
	return func() { maps.DeleteFunc(t.made, func(dir string, _ bool) bool { return !before[dir] }) }
}

// sureCommands cannot fail and stay where they are.
var sureCommands = map[string]bool{"true": true, ":": true, "echo": true}

// call returns where the command after call runs.
func (t *tracer) call(call *syntax.CallExpr, in place) place {
	stays := place{dir: in.dir, sure: in.sure}
	if t.c.newDirs.unnamed[call] {
		return place{} // it has a name that nobody knows yet
	}
	if below, ok := t.c.cdsToTmp(call); ok {
		return t.enter(t.c.tmpDir+below, in)
	}
	if below, ok := cdsBelow(call, "PWD"); ok && !t.c.throughLink(below) {
		return t.enter(in.dir+below, in)
	}
	if cdsToTop(call) {
		return place{dir: t.c.worktree, sure: in.sure}
	}
	words := readCall(call.Args)
	if words.nameHidden() {
		if runsAFile(call.Args) {
			return stays
		}
		return place{}
	}
	if blockCd(words.known) {
		return place{}
	}
	for _, view := range ruleViews(words.known) {
		switch name := normCmd(view[0]); {
		case runsHere[name], name == "popd" && t.pushed:
			return place{}
		case name == "mkdir":
			stays.fine = !words.inexact() && t.make(in.dir, view[1:])
		case chdirCmds[name]:
			t.pushed = t.pushed || name == "pushd"
			if before := words.known[:len(words.known)-len(view)]; slices.ContainsFunc(before, func(w string) bool { return w != "builtin" && w != "noglob" && w != "nocorrect" }) {
				return place{} // "command cd" and "env cd" start a program, which moves only itself
			}
			target, ok := cdTarget(view)
			if !ok || words.inexact() || len(call.Assigns) > 0 || t.c.throughLink(target) {
				return place{}
			}
			return t.enter(t.join(in.dir, target), in)
		default:
			stays.fine = sureCommands[name] && !words.inexact()
		}
	}
	return stays
}

// blockCd reports whether words are "{cd ..", where zsh takes the brace for the beginning
// of a block.
func blockCd(words []string) bool {
	return len(words) > 0 && strings.HasPrefix(words[0], "{") && chdirCmds[words[0][1:]]
}

// runsHere are the commands that run a text as if it stood in their place.
var runsHere = map[string]bool{"eval": true, "source": true, ".": true}

// make notes the directories that are there after a mkdir with args, and reports
// whether it cannot fail.
func (t *tracer) make(dir string, args []string) (fine bool) {
	var made []string
	parents := false
	fine = true
	for _, a := range args {
		if a == "--parents" || strings.HasPrefix(a, "-") && strings.Trim(a, "-pv") == "" {
			parents = parents || strings.Contains(a, "p")
			continue
		}
		if strings.HasPrefix(a, "-") {
			return false // such as a mode that lets nobody in
		}
		p := t.join(dir, a)
		if there := t.made[p] || isDir(p); there {
			fine = fine && parents
		} else if !t.canMake(p, parents) {
			fine = false
			continue
		}
		made = append(made, p)
	}
	for _, p := range made {
		if !isDir(p) || t.isGone(p) {
			t.made[p] = true
		}
	}
	return fine
}

// canMake reports whether mkdir makes dir, which is not there yet.
func (t *tracer) canMake(dir string, parents bool) bool {
	if _, err := os.Lstat(dir); err == nil {
		return false // a file
	}
	above := filepath.Dir(dir)
	return t.there(above) || parents && (isDir(above) || t.canMake(above, true))
}

func (t *tracer) join(dir, p string) string {
	if p = t.c.expandTilde(p); filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(dir, p) // cd goes up by name, also out of a link
}

func (t *tracer) enter(dir string, in place) place {
	there := in.sure && dir == in.dir || t.there(dir)
	return place{dir: dir, sure: in.sure && there, fine: there}
}

// there reports whether a cd to dir works.
func (t *tracer) there(dir string) bool {
	if t.made[dir] || t.isGone(dir) {
		return t.made[dir]
	}
	open, err := os.Open(dir + "/.") // fails for one that is not there and for one nobody may enter
	if err == nil {
		_ = open.Close()
	}
	return err == nil
}

// movesInside reports whether node may change the directory of what comes after
// it, by a cd or in a function.
func movesInside(node syntax.Node) (moves bool) {
	syntax.Walk(node, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.FuncDecl:
			moves = true
		case *syntax.CallExpr:
			words := readCall(n.Args)
			moves = moves || words.nameHidden() && !runsAFile(n.Args) || slices.ContainsFunc(ruleViews(words.known), func(view []string) bool {
				name := normCmd(view[0])
				return chdirCmds[name] || name == "popd" || runsHere[name]
			})
		}
		return !moves
	})
	return moves
}

// seenBy returns p as the command sees it that word w belongs to, or as from does
// when nobody knows where that runs.
func (c *pathChecker) seenBy(w *syntax.Word, p string) []string {
	if c == nil {
		return c.from(p)
	}
	dir, ok := c.at[w]
	switch {
	case !ok:
		return c.from(p)
	case dir == c.worktree && !c.lost:
		return c.from(p)[:1]
	}
	if p == "~+" || strings.HasPrefix(p, "~+/") {
		p = "." + p[2:]
	}
	if p = c.expandTilde(p); p == "" || filepath.IsAbs(p) {
		return []string{p}
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real // where ".." of a file leads
	}
	return []string{dir + "/" + p}
}
