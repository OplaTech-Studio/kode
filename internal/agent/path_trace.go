package agent

import (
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
	c    *pathChecker
	at   map[syntax.Node]string
	made map[string]bool // directories that the command makes
}

// place is where a command goes on: a directory, "" for nobody knows. It is only
// sure when no cd on the way can have failed.
type place struct {
	dir  string
	sure bool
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
	t.stmts(prog.Stmts, place{dir, true})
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
	out := t.stmts(list, place{in.dir, true})
	out.sure = out.sure && in.sure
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
	out := t.command(st, in)
	switch {
	case st.Background || st.Coprocess: // it went there by itself
		return in
	case out != in && (st.Negated || !safeRedirs(st)):
		return place{}
	}
	return out
}

func (t *tracer) command(st *syntax.Stmt, in place) place {
	switch cmd := st.Cmd.(type) {
	case nil:
		return in
	case *syntax.CallExpr:
		t.note(cmd, in)
		return t.call(cmd, in)
	case *syntax.Block:
		return t.within(cmd.Stmts, in)
	case *syntax.Subshell:
		t.within(cmd.Stmts, in)
		return in
	case *syntax.BinaryCmd:
		return t.binary(cmd, in)
	}
	if movesInside(st.Cmd) {
		return place{}
	}
	t.note(st.Cmd, in) // a loop or a condition
	return in
}

func (t *tracer) binary(cmd *syntax.BinaryCmd, in place) place {
	switch cmd.Op {
	case syntax.AndStmt:
		return t.stmt(cmd.Y, t.stmt(cmd.X, in)) // which does not run when a cd before it failed
	case syntax.OrStmt:
		out := t.stmt(cmd.X, in)
		if _, plain := cmd.X.Cmd.(*syntax.CallExpr); !out.sure || plain && out != in || t.stmt(cmd.Y, out) != out {
			if plain && out.sure && !movesInside(cmd.Y) {
				return out // "cd x || exit": what stands behind it does not run
			}
			return place{}
		}
		return out
	}
	t.stmt(cmd.X, in)
	if t.stmt(cmd.Y, in) != in {
		return place{} // zsh runs the last command of a pipe itself
	}
	return in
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
		}
		return true
	})
}

// call returns where the command after call runs.
func (t *tracer) call(call *syntax.CallExpr, in place) place {
	if below, ok := cdsBelow(call, "TMPDIR"); ok {
		return t.enter(t.c.tmpDir+below, in)
	}
	if below, ok := cdsBelow(call, "PWD"); ok {
		return t.enter(in.dir+below, in)
	}
	if cdsToTop(call) {
		return place{t.c.worktree, in.sure}
	}
	words := readCall(call.Args)
	if words.nameHidden() {
		if runsAFile(call.Args) {
			return in
		}
		return place{}
	}
	for _, view := range ruleViews(words.known) {
		switch name := normCmd(view[0]); {
		case name == "popd":
			return place{}
		case name == "mkdir" && !words.inexact():
			for _, dir := range view[1:] {
				for p := t.join(in.dir, dir); !strings.HasPrefix(dir, "-") && len(p) > 1 && !t.made[p]; p = filepath.Dir(p) {
					t.made[p] = true // and those above it, which are there or are made
				}
			}
		case chdirCmds[name]:
			target, ok := cdTarget(view)
			if !ok || words.inexact() || len(call.Assigns) > 0 {
				return place{}
			}
			return t.enter(t.join(in.dir, target), in)
		}
	}
	return in
}

func (t *tracer) join(dir, p string) string {
	if p = t.c.expandTilde(p); filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(dir, p) // cd goes up by name, also out of a link
}

func (t *tracer) enter(dir string, in place) place {
	if t.made[dir] {
		return place{dir, in.sure}
	}
	open, err := os.Open(dir + "/.") // fails for one that is not there and for one nobody may enter
	if err == nil {
		_ = open.Close()
	}
	return place{dir, in.sure && err == nil}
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
				return chdirCmds[name] || name == "popd" || name == "eval" || name == "source" || name == "."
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
