package agent

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// keepVars are programs that a command runs between naming a temporary directory and
// going into it. They run in processes of their own or set no variable.
var keepVars = func() map[string]bool {
	names := map[string]bool{}
	for name := range strings.FieldsSeq("[ awk cargo cat cc chmod cmp cp curl cut date diff du echo false ffmpeg ffprobe file find gcc git go grep " +
		"head jq ln ls make mkdir mv node npm npx pwd python python3 rg rm sed sleep sort sqlite3 stat tail tar tee test touch tr trap true uniq unzip wc") {
		names[name] = true
	}
	return names
}()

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
	n := newDirs{unnamed: map[*syntax.CallExpr]bool{}, below: map[*syntax.CallExpr]string{}}
	if !redefines(prog) {
		n.run(prog.Stmts, map[string]tempDir{})
	}
	return n
}

// cdsToTmp reports whether call goes to $TMPDIR or to a known directory below it.
func (c *pathChecker) cdsToTmp(call *syntax.CallExpr) (below string, ok bool) {
	if below, ok = cdsBelow(call, "TMPDIR"); !ok && c != nil {
		below, ok = c.newDirs.below[call]
	}
	return below, ok
}

// tempDir is what a variable holds: a path below $TMPDIR, or, with none, a directory
// that mktemp has made.
type tempDir struct{ below string }

// redefines reports whether prog may give mktemp, cd, TMPDIR or a variable that is empty
// another meaning.
func redefines(prog *syntax.File) (found bool) {
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.FuncDecl:
			found = true
		case *syntax.Assign:
			found = found || n.Name != nil && slices.Contains([]string{"TMPDIR", "PATH", "path"}, n.Name.Value)
		case *syntax.ParamExp:
			found = found || n.Exp != nil && (n.Exp.Op == syntax.AssignUnset || n.Exp.Op == syntax.AssignUnsetOrNull)
		case *syntax.CallExpr:
			found = found || len(n.Args) > 0 && slices.Contains([]string{"alias", "hash", "eval", "source", "."}, n.Args[0].Lit())
		}
		return !found
	})
	return found
}

// run goes through statements in their order. fresh has the variables that hold a
// directory below $TMPDIR.
func (n newDirs) run(stmts []*syntax.Stmt, fresh map[string]tempDir) {
	for _, st := range stmts {
		if st.Background || st.Coprocess {
			clear(fresh)
			continue
		}
		before := maps.Clone(fresh)
		n.stmt(st, fresh)
		// Behind this statement nobody knows whether it came to a path in the middle of it.
		always := firstAssigns(st)
		maps.DeleteFunc(fresh, func(v string, d tempDir) bool { return d.below != "" && d != before[v] && !always[v] })
	}
}

// firstAssigns are the variables that st gives a value in any case: "a=1 && b=2" only a.
func firstAssigns(st *syntax.Stmt) map[string]bool {
	names := map[string]bool{}
	for {
		switch cmd := st.Cmd.(type) {
		case *syntax.BinaryCmd:
			st = cmd.X
			continue
		case *syntax.CallExpr:
			for _, as := range cmd.Assigns {
				names[as.Name.Value] = true
			}
		}
		return names
	}
}

func (n newDirs) stmt(st *syntax.Stmt, fresh map[string]tempDir) {
	switch cmd := st.Cmd.(type) {
	case *syntax.CallExpr:
		if !n.call(cmd, fresh) {
			clear(fresh)
		}
	case *syntax.Subshell:
		n.run(cmd.Stmts, maps.Clone(fresh))
	case *syntax.BinaryCmd:
		switch end, _ := cmd.Y.Cmd.(*syntax.CallExpr); {
		case cmd.Op == syntax.AndStmt:
			n.stmt(cmd.X, fresh)
			n.stmt(cmd.Y, fresh)
		case cmd.Op == syntax.OrStmt && end != nil && len(end.Args) > 0 && slices.Contains([]string{"exit", "return"}, end.Args[0].Lit()):
			n.stmt(cmd.X, fresh)
		case cmd.Op == syntax.Pipe:
			after := maps.Clone(fresh)
			n.run([]*syntax.Stmt{cmd.X, cmd.Y}, after)
			if !maps.Equal(after, fresh) {
				clear(fresh)
			}
		default:
			clear(fresh)
		}
	default:
		clear(fresh)
	}
}

// call reports whether the variables in fresh still hold what they did after call, which
// it adds to and takes from as call assigns.
func (n newDirs) call(call *syntax.CallExpr, fresh map[string]tempDir) bool {
	if len(call.Args) == 0 {
		for _, as := range call.Assigns {
			delete(fresh, as.Name.Value)
			if as.Append || as.Index != nil || as.Array != nil || as.Value == nil {
				continue
			}
			if below, ok := belowVar(as.Value, "TMPDIR"); ok && below != "" || makesTempDir(as.Value) {
				fresh[as.Name.Value] = tempDir{below}
			}
		}
		return true
	}
	name := call.Args[0].Lit()
	if name == "cd" && len(call.Args) == 2 && len(call.Assigns) == 0 {
		for v, d := range fresh {
			if sub, ok := belowVar(call.Args[1], v); ok && d.below != "" {
				n.below[call] = d.below + sub
				return true
			}
		}
		// Without quotes an empty variable is no word at all, and cd alone goes home.
		q, quoted := call.Args[1].Parts[0].(*syntax.DblQuoted)
		if !quoted || len(call.Args[1].Parts) != 1 {
			return true
		}
		v := plainVar(q.Parts)
		_, held := fresh[v]
		n.unnamed[call] = held || makesTempDir(call.Args[1])
		return true
	}
	if name == "trap" && slices.ContainsFunc(call.Args, func(w *syntax.Word) bool { return runsAmidst[w.Lit()] }) {
		return false
	}
	return keepVars[name] && len(call.Assigns) == 0
}

// runsAmidst are the traps whose text runs between the commands.
var runsAmidst = map[string]bool{"DEBUG": true, "ERR": true, "ZERR": true, "RETURN": true}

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
