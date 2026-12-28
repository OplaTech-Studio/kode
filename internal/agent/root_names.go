package agent

import (
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// NamesInRoot returns the directories directly in root that cmd, which begins there,
// makes with mkdir -p, and the files directly in root that it writes with ">". It ends at
// the first command that may look at root or that may fail: what is made before that
// command starts must neither change what it does nor be left behind.
func NamesInRoot(cmd, root string) (dirs, files []string) {
	prog, err := parseShell(cmd)
	if err != nil {
		return nil, nil
	}
	n := rootNames{root: root}
	n.stmts(prog.Stmts)
	return n.dirs, n.files
}

type rootNames struct {
	root        string
	dirs, files []string
	made        []string // the directories below root that are there by then
	strict      bool     // set -u is on, so a variable without a value ends the command
}

// stmts reads list and reports whether what stands behind it may be read too.
func (n *rootNames) stmts(list []*syntax.Stmt) bool {
	return !slices.ContainsFunc(list, func(st *syntax.Stmt) bool { return !n.stmt(st) })
}

func (n *rootNames) stmt(st *syntax.Stmt) bool {
	call, _ := st.Cmd.(*syntax.CallExpr)
	if _, function := st.Cmd.(*syntax.FuncDecl); function || call != nil && n.readsForWords(call) || !n.redirs(st.Redirs) {
		return false
	}
	blind := !st.Background && !st.Coprocess && !st.Negated && !mayFail(st.Redirs, n.strict)
	switch cmd := st.Cmd.(type) {
	case nil:
	case *syntax.Block:
		return n.stmts(cmd.Stmts) && blind
	case *syntax.BinaryCmd:
		switch cmd.Op {
		case syntax.AndStmt:
			return n.stmt(cmd.X) && n.stmt(cmd.Y) && blind
		case syntax.Pipe, syntax.PipeAll: // both begin at the same time
			reads := false
			syntax.Walk(cmd.X, func(node syntax.Node) bool {
				switch x := node.(type) {
				case *syntax.CallExpr:
					reads = reads || n.readsForWords(x)
				case *syntax.WordIter:
					reads = reads || n.readsForWords(&syntax.CallExpr{Args: x.Items})
				}
				return !reads
			})
			if reads {
				return false
			}
			x, y := n.stmt(cmd.X), n.stmt(cmd.Y)
			return x && y && blind
		}
		n.stmt(cmd.X)
		return false
	case *syntax.CallExpr:
		return n.call(cmd) && blind
	case *syntax.DeclClause:
		return effectOf(cmd) == quiet && !mayFail(cmd.Args, n.strict) && blind
	default:
		return false
	}
	return blind
}

// redirs reads the files that the shell opens before the command begins, and reports
// whether it can open them all. Without one, neither the next nor the command comes.
func (n *rootNames) redirs(redirs []*syntax.Redirect) bool {
	for _, r := range redirs {
		switch r.Op {
		case syntax.RdrIn, syntax.RdrInOut:
			return false // it may not be there
		case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
			target := plainWord(r.Word.Parts)
			switch name, deeper := n.name(target); {
			case target == "/dev/null":
			case name == "" || deeper && !slices.Contains(n.made, filepath.Dir(filepath.Clean(target))):
				return false
			case !deeper:
				n.files = append(n.files, name)
			}
		}
	}
	return true
}

// call reports whether call neither looks at root nor can fail, and leaves the shell there.
func (n *rootNames) call(call *syntax.CallExpr) bool {
	if len(call.Args) == 0 {
		return true
	}
	switch call.Args[0].Lit() {
	case "echo", ":", "true":
		return true
	case "printf":
		return callEffect(call) == quiet // it fails for a number that is none
	case "set":
		n.strict = n.strict || slices.ContainsFunc(call.Args, func(w *syntax.Word) bool {
			return w.Lit() == "nounset" || strings.HasPrefix(w.Lit(), "-") && strings.Contains(w.Lit(), "u")
		})
		return callEffect(call) == quiet
	case "cat", "pwd":
		return len(call.Args) == 1
	case "cd":
		if len(call.Args) != 2 {
			return false
		}
		to, ok := literalText(call.Args[1])
		return ok && filepath.IsAbs(to) && filepath.Clean(to) == n.root
	case "mkdir":
		return n.mkdir(call.Args[1:])
	}
	return false
}

// readsForWords reports whether the shell reads a directory, or runs something, to know the
// words of call, or may end there because a variable has no value.
func (n *rootNames) readsForWords(call *syntax.CallExpr) bool {
	return mayFail(call.Args, n.strict) || mayFail(call.Assigns, n.strict) || slices.ContainsFunc(call.Args, func(w *syntax.Word) bool {
		return slices.ContainsFunc(w.Parts, func(p syntax.WordPart) bool {
			lit, ok := p.(*syntax.Lit)
			return ok && strings.ContainsAny(lit.Value, "*?[")
		})
	})
}

// mayFail reports whether nodes hold a command substitution or the like, "${key:?}", or
// with strict any variable.
func mayFail[N syntax.Node](nodes []N, strict bool) (found bool) {
	for _, n := range nodes {
		syntax.Walk(n, func(node syntax.Node) bool {
			switch v := node.(type) {
			case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ExtGlob:
				found = true
			case *syntax.BinaryArithm: // by zero
				found = found || slices.Contains([]syntax.BinAritOperator{syntax.Quo, syntax.Rem, syntax.QuoAssgn, syntax.RemAssgn}, v.Op)
			case *syntax.ParamExp: // only newer versions of bash know "${!a}" and "${a^^}"
				found = found || strict || v.Excl || v.Exp != nil && slices.Contains([]syntax.ParExpOperator{
					syntax.ErrorUnset, syntax.ErrorUnsetOrNull, syntax.UpperFirst, syntax.UpperAll, syntax.LowerFirst, syntax.LowerAll,
				}, v.Exp.Op)
			}
			return !found
		})
	}
	return found
}

// mkdir reports whether args are such that mkdir makes what is not there, as kode does.
func (n *rootNames) mkdir(args []*syntax.Word) bool {
	parents, sure := false, len(args) > 1
	var names []string
	for _, arg := range args {
		switch lit := arg.Lit(); {
		case slices.Contains([]string{"-p", "-pv", "-vp", "--parents"}, lit):
			parents = true
			continue
		case strings.HasPrefix(lit, "-") && lit != "-v":
			return false // a mode, which mkdir gives only to what it makes itself
		}
		if _, ours := belowVar(arg, "TMPDIR"); ours {
			continue // the place of the sandbox, where mkdir works
		}
		texts, _ := braceTexts(arg, plainWord)
		for _, p := range texts {
			name, _ := n.name(p)
			if sure = sure && name != ""; name != "" { // elsewhere it may fail
				names = append(names, name)
				for d := filepath.Clean(p); parents && d != "." && d != "/"; d = filepath.Dir(d) {
					n.made = append(n.made, d)
				}
			}
		}
	}
	if parents { // without it, mkdir fails for a directory that is there
		n.dirs = append(n.dirs, names...)
	}
	return parents && sure
}

// plainWord is the text of a word that needs no shell to read it, else "".
func plainWord(parts []syntax.WordPart) string {
	text, ok := literalText(&syntax.Word{Parts: parts})
	if !ok {
		return ""
	}
	return text
}

// name is what p names in root, or the directory there that holds it, and "" for
// anywhere else, for the data of git, and for a pattern.
func (n *rootNames) name(p string) (name string, deeper bool) {
	if p == "" || strings.ContainsAny(p, "*?[{~\n") || p[0] == '-' {
		return "", false
	}
	if filepath.IsAbs(p) {
		below, err := filepath.Rel(n.root, p)
		if err != nil {
			return "", false
		}
		p = below
	}
	if p = filepath.Clean(p); !filepath.IsLocal(p) || p == "." {
		return "", false
	}
	name, _, deeper = strings.Cut(p, string(filepath.Separator))
	if strings.EqualFold(name, ".git") {
		return "", false
	}
	return name, deeper
}
