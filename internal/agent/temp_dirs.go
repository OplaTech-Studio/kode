package agent

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// keepVars are programs that a command runs between making a temporary directory and
// going into it. They run in processes of their own or set no variable.
var keepVars = map[string]bool{
	"cat": true, "chmod": true, "cp": true, "echo": true, "git": true, "go": true, "ln": true, "ls": true, "mkdir": true,
	"mv": true, "rm": true, "tar": true, "touch": true, "trap": true, "unzip": true,
}

// cdsToNewDir returns the calls in prog that go to a directory which mktemp has just made
// below $TMPDIR, the place of the sandbox for such files:
//
//	d=$(mktemp -d "$TMPDIR/try.XXXX") && cd "$d"
//	cd "$(mktemp -d)"
//
// The variable has to hold that directory for sure. Where mktemp fails it is empty, and
// cd "" stays.
func cdsToNewDir(prog *syntax.File) map[*syntax.CallExpr]bool {
	n := newDirs{calls: map[*syntax.CallExpr]bool{}}
	if !redefines(prog) {
		n.run(prog.Stmts, map[string]bool{})
	}
	return n.calls
}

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

type newDirs struct{ calls map[*syntax.CallExpr]bool }

// run goes through statements in their order. fresh has the variables that hold a new
// directory.
func (n newDirs) run(stmts []*syntax.Stmt, fresh map[string]bool) {
	for _, st := range stmts {
		if st.Background || st.Coprocess {
			clear(fresh)
			continue
		}
		n.stmt(st, fresh)
	}
}

func (n newDirs) stmt(st *syntax.Stmt, fresh map[string]bool) {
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
			n.run([]*syntax.Stmt{cmd.X, cmd.Y}, fresh)
		case cmd.Op == syntax.OrStmt && end != nil && len(end.Args) > 0 && slices.Contains([]string{"exit", "return"}, end.Args[0].Lit()):
			n.stmt(cmd.X, fresh)
		default:
			clear(fresh)
		}
	default:
		clear(fresh)
	}
}

// call reports whether the variables in fresh still hold what they did after call, which
// it adds to and takes from as call assigns.
func (n newDirs) call(call *syntax.CallExpr, fresh map[string]bool) bool {
	if len(call.Args) == 0 {
		for _, as := range call.Assigns {
			delete(fresh, as.Name.Value)
			if !as.Append && as.Index == nil && as.Array == nil && as.Value != nil && makesTempDir(as.Value) {
				fresh[as.Name.Value] = true
			}
		}
		return true
	}
	name := call.Args[0].Lit()
	if name == "cd" && len(call.Args) == 2 && len(call.Assigns) == 0 {
		// Without quotes an empty variable is no word at all, and cd alone goes home.
		q, quoted := call.Args[1].Parts[0].(*syntax.DblQuoted)
		if !quoted || len(call.Args[1].Parts) != 1 {
			return true
		}
		v := plainVar(q.Parts)
		n.calls[call] = v != "" && fresh[v] || makesTempDir(call.Args[1])
		return true
	}
	return keepVars[name] && len(call.Assigns) == 0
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
