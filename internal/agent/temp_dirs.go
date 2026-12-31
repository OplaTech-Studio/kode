package agent

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// newDirs are the calls in a command that go to a directory below $TMPDIR, the place of
// the sandbox for such files, by a variable or by mktemp:
//
//	d=$(mktemp -d "$TMPDIR/try.XXXX") && cd "$d"
//	cd "$(mktemp -d)"
//	d="$TMPDIR/try"; mkdir -p "$d"; cd "$d/sub"
type newDirs struct {
	unnamed map[*syntax.CallExpr]bool   // to one that mktemp has just made
	below   map[*syntax.CallExpr]string // to one whose path below $TMPDIR is known
}

// findNewDirs finds the calls in prog whose variable holds such a directory for sure.
// Where mktemp fails it is empty, and cd "" stays.
func findNewDirs(prog *syntax.File) newDirs {
	n := tempWalk{newDirs: newDirs{unnamed: map[*syntax.CallExpr]bool{}, below: map[*syntax.CallExpr]string{}}}
	if !redefines(prog) {
		n.never, n.apart = spoiled(prog), slices.Contains(assignedIn(prog, nil), "IFS")
		n.run(prog.Stmts, map[string]tempDir{})
	}
	return n.newDirs
}

// cdsToTmp reports whether call goes to $TMPDIR or to a known directory below it.
func (c *pathChecker) cdsToTmp(call *syntax.CallExpr) (below string, ok bool) {
	if c != nil && c.tmpSet {
		return "", false
	}
	if below, ok = cdsBelow(call, "TMPDIR"); !ok && c != nil {
		below, ok = c.newDirs.below[call]
	}
	return below, ok && (c == nil || !c.throughLink(below))
}

// tmpArgv is the argv of a command that names $TMPDIR, which kode sets, with the directory
// in its place. named is false when none of its words does, or one cannot be read.
func (c *pathChecker) tmpArgv(words []*syntax.Word) (argv []string, named bool) {
	if c == nil || c.tmpSet || c.tmpDir == "" {
		return nil, false
	}
	for i, w := range words {
		text, ok := safeArgvWord(w)
		if !ok {
			if text, named = c.tmpPath(w); !named || i == 0 {
				return nil, false
			}
		}
		argv = append(argv, text)
	}
	return argv, named
}

// inTmpDir reports whether p, as it is written, is $TMPDIR or lies below it.
func (c *pathChecker) inTmpDir(p string) bool {
	_, in := pathguard.LexicalRel(c.tmpDir, p)
	return in && c.tmpDir != "" && filepath.IsAbs(p)
}

// tmpPath is the path that w names by $TMPDIR, the directory that kode sets.
func (c *pathChecker) tmpPath(w *syntax.Word) (path string, ok bool) {
	if c == nil || c.tmpSet || c.tmpDir == "" || w == nil || len(w.Parts) == 0 {
		return "", false
	}
	below, inTmp := belowVar(w, "TMPDIR")
	if !inTmp || strings.Contains(below, somePID) || c.throughLink(below) || strings.ContainsAny(c.tmpDir, " \t") {
		return "", false
	}
	return c.tmpDir + below, true
}

// tempDir is what a variable holds: a path below $TMPDIR, or, with none, a directory
// that mktemp has made.
type tempDir struct{ below string }

// redefines reports whether prog may give mktemp, cd or TMPDIR another meaning.
func redefines(prog *syntax.File) (found bool) {
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.FuncDecl:
			found = true
		case *syntax.CallExpr:
			found = found || len(n.Args) > 0 && slices.Contains([]string{"alias", "hash", "eval", "source", "."}, n.Args[0].Lit())
		}
		found = found || slices.ContainsFunc(namesSet(node), func(name string) bool { return meanings[name] })
		return !found
	})
	return found
}

// meanings are the variables behind the place, mktemp and cd.
var meanings = words("TMPDIR PATH path functions aliases galiases commands builtins options")

// tempWalk follows a command in the order in which it runs.
type tempWalk struct {
	newDirs
	// lost is set at the first thing that may give a variable a value at any later moment.
	lost  bool
	never []string // see spoiled
	apart bool     // IFS may take a value without quotes apart anywhere
}

// spoiled are the variables that a declaration makes something else than text, or that a
// trap gives a value at any time.
func spoiled(prog *syntax.File) (names []string) {
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.DeclClause:
			for _, as := range n.Args {
				if as.Name != nil && n.Variant.Value != "export" {
					names = append(names, as.Name.Value)
				}
			}
		case *syntax.CallExpr:
			if len(n.Args) > 1 && n.Args[0].Lit() == "trap" {
				text, _ := literalText(n.Args[1])
				if sub, err := parseShell(text); err == nil {
					names = append(names, assignedIn(sub, nil)...)
				}
			}
		}
		return true
	})
	return names
}

// run goes through statements in their order. fresh has the variables that hold a
// directory below $TMPDIR.
func (n *tempWalk) run(stmts []*syntax.Stmt, fresh map[string]tempDir) {
	for _, st := range stmts {
		if st.Background || st.Coprocess {
			continue // in a process of its own
		}
		n.stmt(st, fresh)
		// Behind this statement nobody knows how far it came.
		drop(fresh, assignedIn(st, surely(st)))
	}
}

// surely is the part of st that ran in any case: "a=1" of "a=1 && b=2".
func surely(st *syntax.Stmt) syntax.Node {
	for {
		b, chain := st.Cmd.(*syntax.BinaryCmd)
		if !chain || b.Op == syntax.Pipe || b.Op == syntax.PipeAll {
			break
		}
		st = b.X
	}
	if _, compound := st.Cmd.(*syntax.CallExpr); len(st.Redirs) > 0 || !compound {
		if _, export := st.Cmd.(*syntax.DeclClause); len(st.Redirs) > 0 || !export {
			return nil // a file that cannot be opened stops it too
		}
	}
	return st.Cmd
}

func drop(fresh map[string]tempDir, names []string) {
	for _, name := range names {
		delete(fresh, name)
	}
}

func (n *tempWalk) stmt(st *syntax.Stmt, fresh map[string]tempDir) {
	for _, r := range st.Redirs {
		n.note(effectOf(r), fresh)
		drop(fresh, assignedIn(r, nil))
	}
	switch cmd := st.Cmd.(type) {
	case nil:
	case *syntax.CallExpr:
		n.call(cmd, fresh)
	case *syntax.DeclClause:
		if n.note(effectOf(cmd), fresh) == quiet {
			assign(cmd.Args, fresh)
		}
	case *syntax.Subshell:
		inside := *n // what is set there stays there
		inside.run(cmd.Stmts, maps.Clone(fresh))
	case *syntax.BinaryCmd:
		n.binary(cmd, fresh)
	default:
		n.note(effectOf(cmd), fresh)
		drop(fresh, assignedIn(cmd, nil))
	}
	if drop(fresh, n.never); n.lost {
		clear(fresh)
	}
}

func (n *tempWalk) binary(cmd *syntax.BinaryCmd, fresh map[string]tempDir) {
	switch end, _ := cmd.Y.Cmd.(*syntax.CallExpr); {
	case cmd.Op == syntax.AndStmt:
		n.stmt(cmd.X, fresh)
		n.stmt(cmd.Y, fresh)
	case cmd.Op == syntax.OrStmt && end != nil && len(end.Args) > 0 && slices.Contains([]string{"exit", "return"}, end.Args[0].Lit()):
		n.stmt(cmd.X, fresh)
	case cmd.Op == syntax.OrStmt:
		n.note(effectOf(cmd), fresh)
		drop(fresh, assignedIn(cmd, nil))
	default: // both sides begin at the same time, and zsh runs the last one itself
		x, y := maps.Clone(fresh), maps.Clone(fresh)
		n.stmt(cmd.X, x)
		n.stmt(cmd.Y, y)
		n.note(effectOf(cmd.Y), fresh)
		drop(fresh, assignedIn(cmd.Y, nil))
	}
}

// note takes the value of all variables for unknown when a command may have set any.
func (n *tempWalk) note(e effect, fresh map[string]tempDir) effect {
	if e != quiet {
		clear(fresh)
	}
	n.lost = n.lost || e == later
	return e
}

// call notes where a cd goes, and what call assigns to the variables in fresh.
func (n *tempWalk) call(call *syntax.CallExpr, fresh map[string]tempDir) {
	if n.note(effectOf(call), fresh) != quiet {
		return
	}
	drop(fresh, assignedIn(call, nil))
	if len(call.Args) == 0 {
		assign(call.Assigns, fresh)
		return
	}
	if call.Args[0].Lit() != "cd" || len(call.Args) != 2 {
		return
	}
	q, quoted := call.Args[1].Parts[0].(*syntax.DblQuoted)
	quoted = quoted && len(call.Args[1].Parts) == 1
	for v, d := range fresh {
		if sub, ok := belowVar(call.Args[1], v); ok && d.below != "" {
			// sh takes a value without quotes apart at its blanks.
			if quoted || !n.apart && !strings.ContainsAny(d.below+sub, " \t\n*?[") {
				n.below[call] = d.below + sub
			}
			return
		}
	}
	if !quoted { // an empty variable is no word at all, and cd alone goes home
		return
	}
	_, held := fresh[plainVar(q.Parts)]
	n.unnamed[call] = held || makesTempDir(call.Args[1])
}

func assign(assigns []*syntax.Assign, fresh map[string]tempDir) {
	for _, as := range assigns {
		if as.Name == nil || as.Naked {
			continue
		}
		delete(fresh, as.Name.Value)
		if as.Append || as.Array != nil || as.Value == nil || ownVars[as.Name.Value] {
			continue
		}
		if below, ok := belowVar(as.Value, "TMPDIR"); ok && below != "" || makesTempDir(as.Value) {
			fresh[as.Name.Value] = tempDir{below}
		}
		drop(fresh, assignedIn(as.Value, nil)) // "D=x n=$((D=1))"
	}
}

// plainVar is the variable that parts stand for and nothing else, or "".
func plainVar(parts []syntax.WordPart) string {
	if len(parts) != 1 {
		return ""
	}
	v, ok := parts[0].(*syntax.ParamExp)
	if !ok || !isPlain(v) {
		return ""
	}
	return v.Param.Value
}

// makesTempDir reports whether w is $(mktemp -d), with or without a name for it, that
// makes the directory below $TMPDIR.
func makesTempDir(w *syntax.Word) bool {
	parts := w.Parts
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
	call, ok := sub.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) > 0 || len(call.Args) < 2 || call.Args[0].Lit() != "mktemp" {
		return false
	}
	dir, named := false, false
	for i, arg := range call.Args[1:] {
		below, inTmp := belowVar(arg, "TMPDIR")
		switch lit := arg.Lit(); {
		case lit == "-d" || lit == "-qd" || lit == "-dq":
			dir = true
		case lit == "-q":
		case inTmp && below != "" && !named:
			named = true
		case !named && call.Args[i].Lit() == "-t" && isFileName(lit):
			named = true
		case lit == "-t" && i+2 < len(call.Args):
		default:
			return false
		}
	}
	return dir
}

// isFileName reports whether s is the name of a file, and no option or path.
func isFileName(s string) bool {
	return filepath.IsLocal(s) && !strings.ContainsAny(s, `/*?[{\`) && s[0] != '-' && s != "."
}
