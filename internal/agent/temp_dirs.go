package agent

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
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
	return below, ok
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
		case *syntax.Assign:
			found = found || n.Name != nil && slices.Contains([]string{"TMPDIR", "PATH", "path"}, n.Name.Value)
		case *syntax.CallExpr:
			found = found || len(n.Args) > 0 && slices.Contains([]string{"alias", "hash", "eval", "source", "."}, n.Args[0].Lit())
		}
		return !found
	})
	return found
}

// tempWalk follows a command in the order in which it runs.
type tempWalk struct {
	newDirs
	// lost is set at the first thing that may give a variable a value unseen. From there
	// on none is trusted: a trap, for one, may run at any later moment.
	lost bool
}

// run goes through statements in their order. fresh has the variables that hold a
// directory below $TMPDIR.
func (n *tempWalk) run(stmts []*syntax.Stmt, fresh map[string]tempDir) {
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
		case *syntax.DeclClause:
			for _, as := range cmd.Args {
				if as.Name != nil {
					names[as.Name.Value] = true
				}
			}
		}
		return names
	}
}

func (n *tempWalk) stmt(st *syntax.Stmt, fresh map[string]tempDir) {
	if slices.ContainsFunc(st.Redirs, func(r *syntax.Redirect) bool { return !setsNothing(r) }) {
		n.lost = true
	}
	if n.lost {
		clear(fresh)
		return
	}
	switch cmd := st.Cmd.(type) {
	case nil:
	case *syntax.CallExpr:
		n.call(cmd, fresh)
	case *syntax.DeclClause:
		if n.lost = !setsNothing(cmd); !n.lost {
			assign(cmd.Args, fresh)
		}
	case *syntax.Subshell:
		inside := *n // what is set there stays there
		inside.run(cmd.Stmts, maps.Clone(fresh))
	case *syntax.BinaryCmd:
		n.binary(cmd, fresh)
	default:
		n.lost = !setsNothing(cmd)
		clear(fresh)
	}
	if n.lost {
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
	case cmd.Op == syntax.Pipe:
		after := maps.Clone(fresh)
		n.stmt(cmd.X, after)
		n.stmt(cmd.Y, after)
		if !maps.Equal(after, fresh) {
			clear(fresh)
		}
	default:
		n.lost = !setsNothing(cmd)
		clear(fresh)
	}
}

// call notes where a cd goes, and what call assigns to the variables in fresh.
func (n *tempWalk) call(call *syntax.CallExpr, fresh map[string]tempDir) {
	if n.lost = !setsNothing(call); n.lost {
		return
	}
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
			if quoted || !strings.ContainsAny(d.below+sub, " \t\n*?[") {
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
		if as.Append || as.Array != nil || as.Value == nil {
			continue
		}
		if below, ok := belowVar(as.Value, "TMPDIR"); ok && below != "" || makesTempDir(as.Value) {
			fresh[as.Name.Value] = tempDir{below}
		}
	}
}

// setsNothing reports whether node, run by zsh, bash or sh, gives no variable a value but
// by an assignment that is seen, and arranges for nothing that would do so later. What a
// subshell does stays there.
func setsNothing(node syntax.Node) (ok bool) {
	ok = true
	syntax.Walk(node, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CmdSubst, *syntax.Subshell, *syntax.ProcSubst:
			return false
		case *syntax.FuncDecl, *syntax.ArithmCmd, *syntax.ArithmExp, *syntax.LetClause, *syntax.CStyleLoop, *syntax.CoprocClause:
			ok = false // arithmetic assigns, also with the text that a variable holds
		case *syntax.BinaryTest:
			ok = ok && !slices.Contains([]syntax.BinTestOperator{syntax.TsEql, syntax.TsNeq, syntax.TsLeq, syntax.TsGeq, syntax.TsLss, syntax.TsGtr}, n.Op)
		case *syntax.UnaryTest:
			ok = ok && n.Op != syntax.TsVarSet && n.Op != syntax.TsRefVar
		case *syntax.DeclClause:
			ok = ok && n.Variant.Value == "export" && !slices.ContainsFunc(n.Args, func(as *syntax.Assign) bool { return as.Name == nil })
		case *syntax.Assign:
			ok = ok && n.Index == nil && (n.Name == nil || !ownVars[n.Name.Value])
		case *syntax.WordIter:
			ok = ok && !ownVars[n.Name.Value]
		case *syntax.ParamExp:
			ok = ok && n.Index == nil && n.Slice == nil && !n.Excl && (n.Exp == nil || n.Exp.Op != syntax.AssignUnset && n.Exp.Op != syntax.AssignUnsetOrNull)
		case *syntax.Redirect:
			ok = ok && (n.N == nil || strings.Trim(n.N.Value, "0123456789") == "") // {fd}> sets fd
		case *syntax.CallExpr:
			ok = ok && callSetsNothing(n)
		}
		return ok
	})
	return ok
}

// words is the set of the words in s.
func words(s string) map[string]bool {
	set := map[string]bool{}
	for w := range strings.FieldsSeq(s) {
		set[w] = true
	}
	return set
}

// ownVars are variables that the shells give a value or a meaning themselves.
var ownVars = words(`_ argv status pipestatus path PATH fpath FPATH cdpath CDPATH manpath MANPATH mailpath MAILPATH module_path MODULE_PATH
	fignore FIGNORE psvar PSVAR prompt PROMPT IFS PWD OLDPWD HOME TMPDIR TMPPREFIX SECONDS RANDOM SRANDOM LINENO EPOCHSECONDS EPOCHREALTIME
	BASH BASHPID BASHOPTS SHELLOPTS BASH_ENV BASH_ARGV0 BASH_COMMAND BASH_SUBSHELL BASH_LINENO BASH_REMATCH BASH_COMPAT ENV COLUMNS LINES
	HISTCMD HISTSIZE SAVEHIST HISTCHARS histchars DIRSTACK DIRSTACKSIZE dirstack FUNCNAME FUNCNEST GROUPS PIPESTATUS SHLVL UID EUID GID EGID
	PPID USERNAME OPTIND OPTARG OPTERR ERRNO KEYTIMEOUT LISTMAX LOGCHECK MAILCHECK TTYIDLE TRY_BLOCK_ERROR TRY_BLOCK_INTERRUPT ZSH_SUBSHELL
	REPORTTIME REPORTMEMORY MATCH MBEGIN MEND match mbegin mend REPLY reply options commands functions aliases galiases saliases parameters
	signals widgets builtins modules nameddirs userdirs NULLCMD READNULLCMD ZDOTDIR`)

// quietBuiltins are the builtins that set no variable, and ownBuiltins the others of zsh,
// bash and dash. Any other command runs in a process of its own.
var (
	quietBuiltins = words(": bg break cd continue dirs echo exit false fg jobs kill pwd return times true type ulimit umask whence where which [ printf set test trap wait")
	ownBuiltins   = words(`. alias autoload bind bindkey builtin bye caller chdir command compadd compgen complete compopt compset declare disable
		disown echotc echoti emulate enable eval exec export fc float functions getcap getln getopts hash help history integer let limit local
		log logout mapfile nocorrect noglob popd print private pushd pushln read readarray readonly rehash sched setcap setopt shift shopt source
		strftime suspend sysopen sysread sysseek syswrite syserror ttyctl typeset unalias unfunction unhash unlimit unset unsetopt vared zcompile
		zformat zftp zle zmodload zparseopts zprof zpty zregexparse zselect zsocket zstat zstyle zsystem ztcp -`)
	quietOptions = words("-e -eu -eux -euo -euxo -ex -exo -eo -u -ux -uo -x -xe -o pipefail errexit nounset xtrace +e +u +x")
	quietTests   = words("-d -e -f -h -L -n -r -s -w -x -z")
)

func callSetsNothing(call *syntax.CallExpr) bool {
	if len(call.Args) == 0 {
		return true
	}
	name, ok := literalText(call.Args[0])
	switch {
	case !ok:
		return runsAFile(call.Args)
	case ownBuiltins[name], len(call.Assigns) > 0 && quietBuiltins[name]: // to sh, "x=1 :" goes on being so
		return false
	}
	args := make([]string, 0, len(call.Args))
	for _, w := range call.Args[1:] {
		text, _ := literalText(w)
		args = append(args, text)
	}
	option := func(allowed map[string]bool) func(string) bool {
		return func(a string) bool { return strings.HasPrefix(a, "-") && !allowed[a] }
	}
	switch name {
	case "trap":
		return len(args) == 2 && args[1] == "EXIT"
	case "set":
		return !slices.ContainsFunc(args, func(a string) bool { return !quietOptions[a] })
	case "printf":
		return len(args) > 0 && args[0] != "" && args[0][0] != '-' // -v names a variable
	case "test", "[":
		return !slices.ContainsFunc(args, option(quietTests)) // -eq and the like are arithmetic
	case "wait":
		return !slices.ContainsFunc(args, option(nil))
	}
	return true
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
