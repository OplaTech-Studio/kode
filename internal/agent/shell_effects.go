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
		case *syntax.ArithmCmd, *syntax.ArithmExp, *syntax.LetClause, *syntax.CStyleLoop:
			most = max(most, sets) // arithmetic assigns, also with the text that a variable holds
		case *syntax.BinaryTest:
			if slices.Contains([]syntax.BinTestOperator{syntax.TsEql, syntax.TsNeq, syntax.TsLeq, syntax.TsGeq, syntax.TsLss, syntax.TsGtr}, n.Op) {
				most = max(most, sets)
			}
		case *syntax.DeclClause:
			if n.Variant.Value != "export" || slices.ContainsFunc(n.Args, func(as *syntax.Assign) bool { return as.Name == nil || ownVars[as.Name.Value] }) {
				most = later
			}
		case *syntax.Assign:
			if n.Index != nil {
				most = max(most, sets)
			}
		case *syntax.WordIter:
			if ownVars[n.Name.Value] {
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

// expansionEffect: "${a:=b}" assigns, and what stands in brackets or behind a colon is
// arithmetic, unless it is a number, "@" or "*".
func expansionEffect(v *syntax.ParamExp) effect {
	plain := func(x syntax.ArithmExpr) bool {
		w, word := x.(*syntax.Word)
		return x == nil || word && strings.Trim(w.Lit(), "0123456789@*") == "" && w.Lit() != ""
	}
	if v.Exp != nil && (v.Exp.Op == syntax.AssignUnset || v.Exp.Op == syntax.AssignUnsetOrNull) ||
		!plain(v.Index) || v.Slice != nil && (!plain(v.Slice.Offset) || !plain(v.Slice.Length)) {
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
		if after && anIndex.MatchString(lit.Value) || strings.Contains(lit.Value, "$") && strings.Contains(lit.Value, "[") {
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

// The builtins of zsh, bash and dash. Any other command runs in a process of its own.
var (
	onceBuiltins = words("jobs let limit mapfile popd print pushd readarray shift unlimit wait")
	// namingBuiltins set the variables that they are given by name.
	namingBuiltins = words("getopts read unset")
	laterBuiltins  = words(`. alias autoload bind bindkey builtin bye caller chdir compadd compgen complete compopt compset declare disable
		disown echotc echoti emulate enable eval exec export fc float functions getcap getln hash help history integer local
		log logout nocorrect noglob private pushln readonly rehash sched setcap setopt shopt source
		strftime suspend sysopen sysread sysseek syswrite syserror ttyctl typeset unalias unfunction unhash unsetopt vared zcompile
		zformat zftp zle zmodload zparseopts zprof zpty zregexparse zselect zsocket zstat zstyle zsystem ztcp -`)
	// lastingBuiltins let an assignment in front of them last, in sh.
	lastingBuiltins = words(": break continue exit return set shift times trap unset")
	quietOption     = regexp.MustCompile(`^(?:[-+][Eeuxo]+|pipefail|errexit|errtrace|nounset|xtrace)$`)
	quietFormat     = regexp.MustCompile(`^(?:[^%\\]|\\.|%%|%-?[0-9.]*[sbqc])+$`)
	anIndex         = regexp.MustCompile(`^\w*\[`)
	aName           = regexp.MustCompile(`^[A-Za-z_]\w*$`)
)

func callEffect(call *syntax.CallExpr) effect {
	lasts := func(as *syntax.Assign) bool { return as.Name != nil && ownVars[as.Name.Value] }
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
		return trapEffect(args)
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
func trapEffect(args []string) effect {
	if len(args) == 0 || args[0] == "-" || args[0] == "-l" || args[0] == "-p" {
		return quiet
	}
	if len(args) > 1 && !slices.ContainsFunc(args[1:], func(signal string) bool { return signal != "EXIT" && signal != "0" }) {
		return quiet
	}
	if prog, err := parseShell(args[0]); args[0] != "" && err == nil && effectOf(prog) == quiet && len(assignedIn(prog, nil)) == 0 {
		return quiet
	}
	return later
}

// namesSet are the variables that node itself gives a value, or takes it away from.
func namesSet(node syntax.Node) (names []string) {
	switch n := node.(type) {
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
