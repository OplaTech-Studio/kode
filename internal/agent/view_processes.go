package agent

import (
	"runtime"
	"slices"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const psRisk = "ps with these options may show the environment of other programs, which often holds keys"

// The options of ps that take a value: behind a dash, without one, and the long ones that take
// the next word for it.
const (
	psValuedBSD = "OokpqtU"
	psLong      = "--cols --columns --format --lines --pid --ppid --rows --sort --user --User --group --Group --width --tty --sid --quick-pid"
)

// psValued are those behind a dash. The ps of macOS has fewer.
func psValued() string {
	if runtime.GOOS == "darwin" {
		return "GgOoptUu"
	}
	return "CGgOopqstUu"
}

// psEvery matches an option word of ps that means the same in every reading. The ps of Linux
// reads the words anew without the dash when a value is none, such as a user that is not there.
var psEvery = textutil.Lazily(`^-(?:-.*|[AaeFfHjLlMmTwyZ]*(?:[opqsC].*)?)$`)

// psShowsEnvironment reports whether ps may print the environment of programs: for an "e"
// without a dash, for -E, or for a column. The ps of Linux takes "-auxe" for "auxe" when there
// is no user xe, so an "e" stands only beside options that it cannot read in two ways.
func psShowsEnvironment(args []string) bool {
	if slices.ContainsFunc(args, func(a string) bool {
		return strings.Contains(strings.ToLower(a), "env") || strings.ContainsAny(a, "*?[{")
	}) {
		return true
	}
	every, twoWays := false, false // -e, and words that it cannot stand beside
	for i := 0; i < len(args); i++ {
		word, valued, dash := args[i], psValuedBSD, strings.HasPrefix(args[i], "-")
		if strings.HasPrefix(word, "--") {
			if isOption(psLong, word) {
				i++
			}
			continue
		}
		if dash {
			every = every || strings.Contains(word, "e")
			twoWays = twoWays || !psEvery.Get().MatchString(word)
			word, valued = word[1:], psValued()
		}
		letters := word
		if at := strings.IndexAny(word, valued); at >= 0 {
			if letters = word[:at]; at == len(word)-1 {
				i++
			}
		}
		if strings.Contains(letters, "E") || !dash && strings.Contains(letters, "e") {
			return true
		}
		twoWays = twoWays || !dash && strings.ContainsFunc(letters, func(r rune) bool { return r < '0' || r > '9' })
	}
	return every && twoWays
}

// psWords is the call of ps with a stand-in for each word that only the shell knows: a value
// where an option takes one, or where it is a number, and else what would show the environment.
func psWords(call *syntax.CallExpr, texts map[string]bool) []string {
	out := make([]string, 0, len(call.Args))
	for i, w := range call.Args {
		text, ok := literalText(w)
		_, pattern := zshExpands(w)
		switch attached := attachedNumber(w); {
		case ok && !pattern:
		case pattern, i == 0:
			text = "e"
		case attached != "":
			text = attached
		case isNumber(w) && !texts[w.Parts[0].(*syntax.ParamExp).Param.Value], printsNumbers(w), takesValue(out[len(out)-1]) && isPID(w):
			text = "0"
		default: // it may be more than one word
			out, text = append(out, "0"), "e"
		}
		out = append(out, text)
	}
	return out
}

// attachedNumber is an option with the id of a process in the same word, as in "-p$pid", with a
// number for the variable. It is empty for any other word.
func attachedNumber(w *syntax.Word) string {
	lit, ok := w.Parts[0].(*syntax.Lit)
	if !ok || len(w.Parts) != 2 || !takesValue(lit.Value) || !isNumber(&syntax.Word{Parts: w.Parts[1:]}) {
		return ""
	}
	return lit.Value + "0"
}

// textVars are the variables to which prog gives something else than ids.
func textVars(prog *syntax.File) map[string]bool {
	texts := map[string]bool{}
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Assign:
			if n.Name != nil && (n.Value == nil || n.Append || n.Index != nil || !isIDs(n.Value)) {
				texts[n.Name.Value] = true
			}
		case *syntax.ForClause:
			if iter, ok := n.Loop.(*syntax.WordIter); ok && slices.ContainsFunc(iter.Items, func(w *syntax.Word) bool { return !isIDs(w) }) {
				texts[iter.Name.Value] = true
			}
		case *syntax.CallExpr:
			if len(n.Args) > 0 && slices.Contains([]string{"read", "printf", "mapfile", "readarray", "set", "eval"}, n.Args[0].Lit()) {
				for _, w := range n.Args[1:] {
					texts[w.Lit()] = true
				}
			}
		}
		return true
	})
	return texts
}

// isNumber reports whether w is a variable that holds the id of a process, by its name.
func isNumber(w *syntax.Word) bool {
	if len(w.Parts) != 1 {
		return false
	}
	v, ok := w.Parts[0].(*syntax.ParamExp)
	return ok && isPlain(v) && (pidName.Get().MatchString(v.Param.Value) || slices.Contains(shellNumbers, v.Param.Value))
}

// shellNumbers are the variables in which the shell itself keeps a number.
var shellNumbers = []string{"$", "?", "!", "PPID"}

// takesValue reports whether the next word of ps, pgrep, top or lsof is a value of option.
func takesValue(option string) bool {
	if strings.HasPrefix(option, "--") {
		return isOption(psLong, option)
	}
	return len(option) > 1 && option[0] == '-' && strings.IndexAny(option, psValued()) == len(option)-1
}

// harmlessForPs are the variables, set for one call, that do not change how ps reads its
// options.
func harmlessForPs(name string) bool {
	return name == "LANG" || name == "COLUMNS" || name == "TZ" || strings.HasPrefix(name, "LC_")
}

// ViewsProcesses reports whether command only looks at the processes of the machine: each
// program in it is one that shows them, in a form that keeps their environment to itself, or
// only passes text on. The viewers run outside the sandbox on macOS, and any other program
// beside them could start them in a form of its own. So it knows what is harmless, and takes
// all else for more than looking.
func ViewsProcesses(command string) bool {
	prog, err := parseShell(command)
	if err != nil {
		return false
	}
	v := viewing{only: true}
	syntax.Walk(prog, func(node syntax.Node) bool {
		v.only = v.only && v.fine(node)
		return v.only
	})
	return v.views && v.only
}

type viewing struct{ views, only bool }

// pidName and textName match the variables that such a command may set, to ids or to a plain
// word. Any other name may mean something to the shell or to a program: in zsh "path" is where
// it looks for them.
var (
	pidName  = textutil.Lazily(`^(?:p|i|n|port|(?:\w+_)?pp?ids?|(?:\w+_)?PIDS?)$`)
	textName = textutil.Lazily(`^(?:name|pat|pattern)$`)
)

func (v *viewing) fine(node syntax.Node) bool {
	switch n := node.(type) {
	case nil, *syntax.File, *syntax.Comment, *syntax.Word, *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted, *syntax.CmdSubst,
		*syntax.Subshell, *syntax.Block, *syntax.WordIter, *syntax.IfClause, *syntax.WhileClause, *syntax.TimeClause:
		return true
	case *syntax.Stmt:
		return !n.Coprocess && !n.Background
	case *syntax.BinaryCmd:
		return n.Op == syntax.Pipe || n.Op == syntax.AndStmt || n.Op == syntax.OrStmt
	case *syntax.Redirect:
		return n.Hdoc == nil && !opensNumberRange(n)
	case *syntax.ForClause:
		iter, ok := n.Loop.(*syntax.WordIter)
		return ok && pidName.Get().MatchString(iter.Name.Value) && !slices.ContainsFunc(iter.Items, func(w *syntax.Word) bool { return !isIDs(w) })
	case *syntax.ParamExp:
		return isPlain(n) && (textName.Get().MatchString(n.Param.Value) || pidName.Get().MatchString(n.Param.Value) || n.Param.Value == "USER" || slices.Contains(shellNumbers, n.Param.Value))
	case *syntax.Assign:
		return n.Name != nil && !n.Append && n.Index == nil && n.Array == nil && n.Value != nil &&
			(pidName.Get().MatchString(n.Name.Value) && isIDs(n.Value) || (textName.Get().MatchString(n.Name.Value) || harmlessForPs(n.Name.Value)) && isPID(n.Value))
	case *syntax.CallExpr:
		return len(n.Args) == 0 || v.call(n)
	}
	return false
}

// digits matches the ids of processes, and what else is short and plain.
var digits = textutil.Lazily(`^[\w.,:-]*$`)

// ids matches the ids of processes and other numbers.
var ids = textutil.Lazily(`^(?:[0-9, ]*|\{[0-9]+\.\.[0-9]+\})$`)

// isIDs reports whether w is ids, in whatever number of words.
func isIDs(w *syntax.Word) bool {
	if text, ok := literalText(w); ok {
		return ids.Get().MatchString(text)
	}
	return isNumber(w) || printsNumbers(w)
}

// printsNumbers reports whether w is what a program prints that prints ids alone.
func printsNumbers(w *syntax.Word) bool {
	if len(w.Parts) != 1 {
		return false
	}
	part := w.Parts[0]
	if q, ok := part.(*syntax.DblQuoted); ok && len(q.Parts) == 1 {
		part = q.Parts[0]
	}
	sub, ok := part.(*syntax.CmdSubst)
	return ok && len(sub.Stmts) == 1 && printsIDs(sub.Stmts[0])
}

// isPID reports whether w is one plain word, or ids, for an option that takes a value.
func isPID(w *syntax.Word) bool {
	if text, ok := literalText(w); ok {
		return digits.Get().MatchString(text) && !strings.HasPrefix(text, "-")
	}
	parts := w.Parts
	quoted, inQuotes := parts[0].(*syntax.DblQuoted)
	if inQuotes && len(parts) == 1 {
		parts = quoted.Parts
	}
	if len(parts) != 1 {
		return false
	}
	switch p := parts[0].(type) {
	case *syntax.ParamExp:
		return isPlain(p)
	case *syntax.CmdSubst: // in quotes it is one word, whatever it prints
		return len(p.Stmts) == 1 && (inQuotes || printsIDs(p.Stmts[0]))
	}
	return false
}

// printsIDs reports whether st is pgrep, lsof -t or something else that prints ids or a name of
// this user and terminal, with no more than head or tail behind it.
func printsIDs(st *syntax.Stmt) bool {
	for {
		pipe, ok := st.Cmd.(*syntax.BinaryCmd)
		if !ok {
			break
		}
		last, isCall := pipe.Y.Cmd.(*syntax.CallExpr)
		if pipe.Op != syntax.Pipe || !isCall || len(last.Args) == 0 || !slices.Contains([]string{"head", "tail"}, last.Args[0].Lit()) {
			return false
		}
		st = pipe.X
	}
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	short := func(letters string) bool {
		return slices.ContainsFunc(call.Args[1:], func(w *syntax.Word) bool {
			lit := w.Lit()
			return len(lit) > 1 && lit[0] == '-' && strings.ContainsAny(lit, letters)
		})
	}
	switch call.Args[0].Lit() {
	case "pgrep":
		return !short("la") && !slices.ContainsFunc(call.Args, func(w *syntax.Word) bool { return separatesByText.Get().MatchString(textOrLetter(w)) }) && !separatorIsText(call.Args)
	case "lsof":
		return short("t")
	case "seq":
		return !slices.ContainsFunc(call.Args[1:], func(w *syntax.Word) bool { return !ids.Get().MatchString(w.Lit()) })
	case "whoami", "tty":
		return len(call.Args) == 1
	case "id":
		return len(call.Args) == 2 && (call.Args[1].Lit() == "-u" || call.Args[1].Lit() == "-un")
	}
	return false
}

// separatesByText matches the option of pgrep for what stands between two ids, with letters.
var separatesByText = textutil.Lazily(`^-[a-z]*d.*[A-Za-z]`)

// separatorIsText reports whether that stands in the next word, and has letters.
func separatorIsText(args []*syntax.Word) bool {
	for i, w := range args[:len(args)-1] {
		if lit := w.Lit(); len(lit) > 1 && lit[0] == '-' && strings.HasSuffix(lit, "d") {
			return strings.ContainsFunc(textOrLetter(args[i+1]), unicode.IsLetter)
		}
	}
	return false
}

// textOrLetter is the text of w, or a letter where that is not known.
func textOrLetter(w *syntax.Word) string {
	if text, ok := literalText(w); ok {
		return text
	}
	return "x"
}

// viewers are the programs that show what runs, as they may be named here.
var viewers = map[string]string{
	"ps": "ps", "top": "top", "lsof": "lsof", "pgrep": "pgrep", "/bin/ps": "ps", "/usr/bin/top": "top", "/usr/sbin/lsof": "lsof", "/usr/bin/pgrep": "pgrep",
}

// passers only read, pass text on or wait. Those of them that could start a program are looked
// at.
var passers = map[string]bool{
	"grep": true, "egrep": true, "fgrep": true, "head": true, "tail": true, "wc": true, "sort": true, "uniq": true, "cut": true, "tr": true, "nl": true,
	"awk": true, "sed": true, "cat": true, "ls": true, "pwd": true, "echo": true, "printf": true, "date": true, "rg": true,
	"uptime": true, "df": true, "free": true, "vm_stat": true, "sw_vers": true, "nproc": true,
}

// harmless start nothing, whatever they are given.
var harmless = map[string]bool{"sleep": true, "true": true, "false": true, ":": true, "kill": true, "pkill": true, "column": true, "cd": true, "tee": true, "which": true, "netstat": true, "seq": true, "whoami": true, "tty": true, "id": true}

// plainTest matches a word of a test in which nothing is worked out.
var plainTest = textutil.Lazily(`^[\w./=!<>-]*$`)

func (v *viewing) call(call *syntax.CallExpr) bool {
	name := call.Args[0].Lit()
	argv := []string{name}
	unknown := false
	for i, w := range call.Args[1:] {
		text, ok := literalText(w)
		expands, pattern := zshExpands(w)
		if expands || pattern || ok && subscriptCode.MatchString(text) {
			return false
		}
		if attached := attachedNumber(w); attached != "" {
			text = attached
		} else if !ok {
			if text = "0"; !isPID(w) || viewers[name] != "" && !takesValue(argv[i]) && !isIDs(w) {
				return false
			}
			unknown = true
		}
		argv = append(argv, text)
	}
	if program := viewers[name]; program != "" {
		v.views = true
		_, _, known := machineCmds[program].parse(argv[1:])
		return (known || program == "ps") && (program != "ps" || !psShowsEnvironment(argv[1:]))
	}
	return len(call.Assigns) == 0 && passesOn(name, argv, unknown)
}

// passesOn reports whether the command argv starts no program. unknown says that a word of it
// is known to the shell alone.
func passesOn(name string, argv []string, unknown bool) bool {
	switch {
	case harmless[name]:
		return true
	case name == "[" || name == "test":
		return !slices.ContainsFunc(argv[1:], func(a string) bool { return a != "]" && !plainTest.Get().MatchString(a) })
	case name == "xargs":
		return len(argv) > 1 && argv[1] == "kill" && !unknown
	case name == "printf": // it works out what stands for a number, and -v sets any variable
		return len(argv) > 1 && !strings.HasPrefix(argv[1], "-") && !slices.ContainsFunc(argv, func(a string) bool { return strings.Contains(a, "[") })
	case !passers[name] || unknown && !slices.Contains([]string{"echo", "grep", "head", "tail"}, name):
		return false
	}
	if spec, reads := readOnlyCmds[name]; reads { // none of its options starts a program
		_, _, known := spec.opts.parse(argv[1:])
		return known
	}
	_, ok := (&evaluation{}).readOnlyOK(name, argv)
	return ok
}
