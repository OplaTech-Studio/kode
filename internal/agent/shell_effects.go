package agent

import (
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// effect is what a command may do to the variables of the shell without an assignment that
// can be seen, in zsh, bash or sh.
type effect int

const (
	quiet effect = iota
	sets         // it may have given any variable a value
	later        // it may do so at a later moment, or change what an assignment does
)

// effectOf is the strongest effect of node. What a subshell does stays there.
func effectOf(node syntax.Node) (most effect) {
	syntax.Walk(node, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.CmdSubst, *syntax.Subshell, *syntax.ProcSubst:
			return false
		case *syntax.FuncDecl, *syntax.CoprocClause:
			most = later
		case *syntax.BinaryArithm, *syntax.UnaryArithm:
			// Arithmetic assigns what it names, see namesSet. A variable whose text is an
			// assignment does so too, but no command comes to one by itself.
			if assigns(n) && len(namesSet(n)) == 0 {
				most = max(most, sets)
			}
		case *syntax.DeclClause:
			if n.Variant.Value != "export" && !plainDeclaration(n) || n.Variant.Value == "export" && slices.ContainsFunc(n.Args, func(as *syntax.Assign) bool { return as.Name == nil || tracing[as.Name.Value] }) {
				most = later
			}
		case *syntax.Assign:
			if n.Index != nil {
				most = max(most, sets)
			}
		case *syntax.WordIter:
			if tracing[n.Name.Value] {
				most = later
			}
		case *syntax.ParamExp:
			most = max(most, expansionEffect(n))
		case *syntax.Word:
			most = max(most, indexEffect(n.Parts))
		case *syntax.DblQuoted:
			most = max(most, indexEffect(n.Parts))
		case *syntax.Redirect:
			if n.N != nil && strings.Trim(n.N.Value, "0123456789") != "" { // {fd}> sets fd
				most = max(most, sets)
			}
		case *syntax.CallExpr:
			most = max(most, callEffect(n))
		}
		return most != later
	})
	return most
}

// assigns reports whether an operation of arithmetic is "a=1", "a+=1", "a++" or the like.
func assigns(node syntax.Node) bool {
	switch n := node.(type) {
	case *syntax.BinaryArithm:
		return slices.Contains([]syntax.BinAritOperator{
			syntax.Assgn, syntax.AddAssgn, syntax.SubAssgn, syntax.MulAssgn, syntax.QuoAssgn, syntax.RemAssgn,
			syntax.AndAssgn, syntax.OrAssgn, syntax.XorAssgn, syntax.ShlAssgn, syntax.ShrAssgn,
		}, n.Op)
	case *syntax.UnaryArithm:
		return n.Op == syntax.Inc || n.Op == syntax.Dec
	}
	return false
}

// plainDeclaration reports whether decl gives none of its variables another way to take a
// value than text or a list.
func plainDeclaration(decl *syntax.DeclClause) bool {
	return !slices.ContainsFunc(decl.Args, func(as *syntax.Assign) bool {
		if as.Name != nil {
			return tracing[as.Name.Value]
		}
		flag := ""
		if as.Value != nil {
			flag = as.Value.Lit()
		}
		return !strings.HasPrefix(flag, "-") || strings.Trim(flag, "-aAgirx") != ""
	})
}

// expansionEffect: "${a:=b}" assigns.
func expansionEffect(v *syntax.ParamExp) effect {
	if v.Exp != nil && (v.Exp.Op == syntax.AssignUnset || v.Exp.Op == syntax.AssignUnsetOrNull) {
		return sets
	}
	return quiet
}

// indexEffect sees what only zsh takes for an index: "$v[D=1]".
func indexEffect(parts []syntax.WordPart) effect {
	after := false // a variable without braces
	for _, p := range parts {
		if v, ok := p.(*syntax.ParamExp); ok {
			after = v.Short
			continue
		}
		lit, ok := p.(*syntax.Lit)
		if !ok {
			after = false
			continue
		}
		text := strings.ReplaceAll(lit.Value, `\$`, "")
		if after && anIndex.MatchString(lit.Value) || strings.Contains(text, "$") && strings.Contains(text, "[") {
			return sets
		}
		after = false
	}
	return quiet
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
	fignore FIGNORE psvar PSVAR prompt PROMPT PROMPT2 PROMPT3 PROMPT4 PS1 PS2 PS3 PS4 RPS1 RPS2 RPROMPT RPROMPT2 SPROMPT IFS PWD OLDPWD HOME
	TMPDIR TMPPREFIX SECONDS RANDOM SRANDOM LINENO EPOCHSECONDS EPOCHREALTIME
	BASH BASHPID BASHOPTS SHELLOPTS BASH_ENV BASH_ARGV0 BASH_COMMAND BASH_SUBSHELL BASH_LINENO BASH_REMATCH BASH_COMPAT ENV COLUMNS LINES
	HISTCMD HISTSIZE SAVEHIST HISTCHARS histchars DIRSTACK DIRSTACKSIZE dirstack FUNCNAME FUNCNEST GROUPS PIPESTATUS SHLVL UID EUID GID EGID
	PPID USERNAME OPTIND OPTARG OPTERR ERRNO KEYTIMEOUT LISTMAX LOGCHECK MAILCHECK TTYIDLE TRY_BLOCK_ERROR TRY_BLOCK_INTERRUPT ZSH_SUBSHELL
	REPORTTIME REPORTMEMORY MATCH MBEGIN MEND match mbegin mend REPLY reply options commands functions aliases galiases saliases parameters
	signals widgets builtins modules nameddirs userdirs NULLCMD READNULLCMD ZDOTDIR`)

// tracing are the variables whose text set -x expands before each command.
var tracing = words("PS4 PROMPT4")

// The builtins of zsh, bash and dash. Any other command runs in a process of its own.
var (
	onceBuiltins = words("jobs let limit mapfile popd print pushd readarray shift unlimit wait")
	// namingBuiltins set the variables that they are given by name.
	namingBuiltins = words("getopts read unset")
	laterBuiltins  = words(`. alias autoload bind bindkey builtin bye caller chdir compadd compgen complete compopt compset declare disable
		echotc echoti emulate enable eval exec export fc float functions getcap getln hash help history integer local
		log logout nocorrect noglob private pushln readonly rehash sched setcap setopt source
		strftime suspend sysopen sysread sysseek syswrite syserror ttyctl typeset unalias unfunction unhash unsetopt vared zcompile
		zformat zftp zle zmodload zparseopts zprof zpty zregexparse zselect zsocket zstat zstyle zsystem ztcp -`)
	globOptions = words("-s -u -q nullglob globstar extglob dotglob failglob nocaseglob inherit_errexit")
	// lastingBuiltins let an assignment in front of them last, in sh.
	lastingBuiltins = words(": break continue exit return set shift times trap unset")
	quietOption     = regexp.MustCompile(`^(?:[-+][aEeuxo]+|pipefail|errexit|errtrace|nounset|xtrace)$`)
	quietFormat     = regexp.MustCompile(`^(?:[^%\\]|\\.|%%|%-?[0-9.]*[sbqc])+$`)
	anIndex         = regexp.MustCompile(`^\w*\[`)
	anIndexIn       = regexp.MustCompile(`\w\[`)
	aName           = regexp.MustCompile(`^[A-Za-z_]\w*$`)
)

func callEffect(call *syntax.CallExpr) effect {
	lasts := func(as *syntax.Assign) bool { return as.Name != nil && tracing[as.Name.Value] }
	if len(call.Args) == 0 {
		if slices.ContainsFunc(call.Assigns, lasts) {
			return later
		}
		return quiet
	}
	name, ok := literalText(call.Args[0])
	if !ok {
		if runsAFile(call.Args) {
			return quiet
		}
		return sets
	}
	args, readable := make([]string, 0, len(call.Args)), true
	for _, w := range call.Args[1:] {
		text, ok := literalText(w)
		args, readable = append(args, text), readable && ok
	}
	switch {
	case laterBuiltins[name], strings.HasPrefix(name, "{"): // zsh takes "{read" for a block
		return later
	case len(call.Assigns) > 0 && lastingBuiltins[name]:
		return sets
	case namingBuiltins[name]:
		if !readable || len(namesSet(call)) == 0 {
			return sets
		}
	case onceBuiltins[name] && len(args) > 0:
		return sets
	case name == "command":
		return commandEffect(call)
	case name == "trap":
		return trapEffect(call, args)
	case name == "shopt":
		if slices.ContainsFunc(args, func(a string) bool { return !globOptions[a] }) {
			return later
		}
	case name == "set":
		if i := slices.Index(args, "--"); i >= 0 {
			args = args[:i]
		}
		if slices.ContainsFunc(args, func(a string) bool { return !quietOption.MatchString(a) }) {
			return later
		}
	case name == "printf":
		if len(args) == 0 || args[0] == "" || !quietFormat.MatchString(args[0]) || args[0][0] == '-' {
			return sets // -v and %n name a variable, and a number is arithmetic to zsh
		}
	}
	return quiet
}

// commandEffect is for "command -v git", and for "command ls", which is ls.
func commandEffect(call *syntax.CallExpr) effect {
	if len(call.Args) < 2 {
		return quiet
	}
	switch first, ok := literalText(call.Args[1]); {
	case first == "-v" || first == "-V":
		return quiet
	case !ok, first == "", first[0] == '-', first == "cd", namingBuiltins[first]:
		return later
	}
	return callEffect(&syntax.CallExpr{Args: call.Args[1:]})
}

// trapEffect: what is to run at the end of the shell changes nothing for the commands
// before, and a text that sets nothing may run at any time.
func trapEffect(call *syntax.CallExpr, args []string) effect {
	if len(args) == 0 || args[0] == "-" || args[0] == "-l" || args[0] == "-p" {
		return quiet
	}
	if len(args) > 1 && !slices.ContainsFunc(args[1:], func(signal string) bool { return signal != "EXIT" && signal != "0" }) {
		return quiet
	}
	if args[0] == "" && noAssignment(call.Args[1]) { // such as "rm -rf '$d'"
		return quiet
	}
	if prog, err := parseShell(args[0]); args[0] != "" && err == nil && effectOf(prog) == quiet {
		return quiet
	}
	return later
}

// noAssignment reports whether what can be read of w holds none.
func noAssignment(w *syntax.Word) (none bool) {
	none = true
	syntax.Walk(w, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Lit:
			none = none && !strings.Contains(n.Value, "=") && !anIndexIn.MatchString(n.Value)
		case *syntax.CmdSubst, *syntax.ProcSubst:
			none = false
		}
		return none
	})
	return none
}

// namesSet are the variables that node itself gives a value, or takes it away from.
func namesSet(node syntax.Node) (names []string) {
	switch n := node.(type) {
	case *syntax.BinaryArithm:
		if assigns(n) {
			names = arithmName(n.X)
		}
	case *syntax.UnaryArithm:
		if assigns(n) {
			names = arithmName(n.X)
		}
	case *syntax.Assign:
		if n.Name != nil && !n.Naked {
			names = append(names, n.Name.Value)
		}
	case *syntax.WordIter:
		names = append(names, n.Name.Value)
	case *syntax.CallExpr:
		if len(n.Args) == 0 {
			return nil
		}
		if name, _ := literalText(n.Args[0]); !namingBuiltins[name] {
			return nil
		}
		for _, w := range n.Args[1:] {
			text, _ := literalText(w)
			if text, _, _ = strings.Cut(text, "?"); aName.MatchString(text) { // zsh: read "name?prompt"
				names = append(names, text)
			}
		}
	}
	return names
}

func arithmName(x syntax.ArithmExpr) []string {
	if w, ok := x.(*syntax.Word); ok && aName.MatchString(w.Lit()) {
		return []string{w.Lit()}
	}
	return nil
}

// assignedIn are the variables that node gives a value in the shell it runs in, but for
// what its part except does.
func assignedIn(node, except syntax.Node) (names []string) {
	syntax.Walk(node, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.CmdSubst, *syntax.Subshell, *syntax.ProcSubst:
			return false
		}
		if node == nil || node == except {
			return false
		}
		names = append(names, namesSet(node)...)
		return true
	})
	return names
}
