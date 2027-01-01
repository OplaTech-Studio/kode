package agent

import (
	"runtime"
	"slices"
	"strings"
	"unicode"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	psRisk = "ps with these options may show the environment of other programs, which often holds keys"
	setsPs = "sets a variable by which " + psRisk
)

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

// psVariables matches those by which ps reads its options in another way, on Linux and on macOS:
// with PS_PERSONALITY=bsd, or COMMAND_MODE=legacy there, "-e" beside others shows the environment.
var (
	psVariables = textutil.Lazily(`(?:^|\W)(?:PS_FORMAT|PS_PERSONALITY|CMD_ENV|UNIX95|_XPG|I_WANT_A_BROKEN_PS|COMMAND_MODE)(?:$|\W)`)
	readsOnly   = textutil.Lazily(`\$(?:\w+|\{\w+\})`) // the value of a variable, in the text of a script
)

func namesPsVariable(text string) bool {
	return psVariables.Get().MatchString(readsOnly.Get().ReplaceAllString(text, " "))
}

var (
	// onlyReads are the commands that do nothing with the name of a variable but print, search or
	// remove it, or run a script that is read by itself. givesValues may give it a value, and
	// exports are those of them whose words all begin with the name of one.
	onlyReads   = words("unset echo printf print grep egrep fgrep rg git gh sed awk cat ls test [ head tail wc jq diff man which type sh bash zsh dash")
	givesValues = words("env read mapfile readarray vared getopts let set eval alias trap zstyle")
	exports     = words("export typeset declare local readonly integer")
	// printsInto matches the option by which printf and print write into a variable.
	printsInto = textutil.Lazily(`^-[A-Za-z]*v`)
)

// psSettings finds the statements of a command that may give one of psVariables a value: named
// says that one does, and unknown that one may, as it has the name for another purpose, or as
// only the shell knows which variable it sets. What a script or a program that the command runs
// sets is not seen.
type psSettings struct{ named, unknown bool }

func (s *psSettings) find(node syntax.Node) {
	syntax.Walk(node, func(node syntax.Node) bool { return !s.named && s.visit(node) })
}

// visit looks at node, and reports whether to go on with what is in it.
func (s *psSettings) visit(node syntax.Node) bool {
	switch n := node.(type) {
	case *syntax.Redirect:
		if n.Hdoc != nil { // that of a shell is read as a script of its own
			s.inside(n.Hdoc)
			return false
		}
	case *syntax.Assign:
		s.sets(n.Name)
	case *syntax.ParamExp:
		if n.Exp != nil && (n.Exp.Op == syntax.AssignUnset || n.Exp.Op == syntax.AssignUnsetOrNull) {
			s.sets(n.Param)
		}
	case *syntax.BinaryArithm:
		if w, ok := n.X.(*syntax.Word); ok && arithmeticSets[n.Op] {
			s.named = s.named || namesPsVariable(flat(w))
		}
	case *syntax.ForClause:
		if iter, ok := n.Loop.(*syntax.WordIter); ok {
			s.sets(iter.Name)
		}
	case *syntax.Word:
		s.unknown = s.unknown || namesPsVariable(flat(n))
	case *syntax.DeclClause:
		return s.declares(n.Args)
	case *syntax.CallExpr:
		return s.call(n)
	}
	return true
}

func (s *psSettings) sets(name *syntax.Lit) {
	s.named = s.named || name != nil && namesPsVariable(name.Value)
}

// inside finds what a word runs or sets, whatever its own text is.
func (s *psSettings) inside(w *syntax.Word) {
	syntax.Walk(w, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.ArithmExp:
			s.find(node)
			return false
		case *syntax.ParamExp:
			return s.visit(node)
		}
		return true
	})
}

var arithmeticSets = map[syntax.BinAritOperator]bool{
	syntax.Assgn: true, syntax.AddAssgn: true, syntax.SubAssgn: true, syntax.MulAssgn: true, syntax.QuoAssgn: true, syntax.RemAssgn: true, syntax.AndAssgn: true, syntax.OrAssgn: true, syntax.XorAssgn: true,
}

// declares looks at the arguments of export, declare and the like, and reports whether they do
// more than show a variable or take it back.
func (s *psSettings) declares(args []*syntax.Assign) bool {
	words := make([]*syntax.Word, 0, len(args))
	for _, a := range args {
		if a.Name == nil && a.Value != nil {
			words = append(words, a.Value)
		} else if !a.Naked {
			words = append(words, &syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: "x="}}})
		}
	}
	if onlyShows(words) {
		return false
	}
	for _, w := range words {
		s.exported(w)
	}
	return true
}

func (s *psSettings) exported(w *syntax.Word) {
	s.named = s.named || namesPsVariable(flat(w))
	s.unknown = s.unknown || dynamicName(w)
}

func onlyShows(words []*syntax.Word) bool {
	return slices.ContainsFunc(words, func(w *syntax.Word) bool { return showsOnly.Get().MatchString(w.Lit()) }) &&
		!slices.ContainsFunc(words, func(w *syntax.Word) bool { return strings.Contains(flat(w), "=") })
}

func (s *psSettings) call(n *syntax.CallExpr) bool {
	args := n.Args
	for len(args) > 1 && slices.Contains([]string{"builtin", "noglob", "command"}, args[0].Lit()) {
		args = args[1:]
	}
	if len(args) == 0 {
		return true
	}
	first, _ := literalText(args[0])
	cmd, at := normCmd(first), func(name string) bool {
		return slices.ContainsFunc(args, func(w *syntax.Word) bool { return normCmd(w.Lit()) == name })
	}
	forPs := at("ps")
	for _, a := range n.Assigns {
		if a.Name != nil && namesPsVariable(a.Name.Value) {
			s.named, s.unknown = s.named || forPs || givesValues[cmd], true
		}
		if a.Value != nil {
			s.inside(a.Value)
		}
	}
	// As in "timeout 5 env $x ps": what stands before ps may be for it alone.
	exporting := exports[cmd] && !onlyShows(args[1:]) || forPs && at("env")
	into := (cmd == "printf" || cmd == "print") && slices.ContainsFunc(args, func(w *syntax.Word) bool { return printsInto.Get().MatchString(flat(w)) })
	for _, w := range args {
		s.inside(w)
		switch {
		case exporting:
			s.exported(w)
		case givesValues[cmd], into:
			s.named = s.named || namesPsVariable(printsInto.Get().ReplaceAllString(flat(w), " "))
		case !onlyReads[cmd] && !exports[cmd]:
			s.unknown = s.unknown || namesPsVariable(flat(w))
		}
	}
	return false
}

// showsOnly matches the options with which export and declare show a variable or take it back.
var showsOnly = textutil.Lazily(`^(?:-[A-Za-z]*[pnf][A-Za-z]*|\+[A-Za-z]*x[A-Za-z]*)$`)

// besidePs notes what is wrong with the call of ps that argv is, in a command with such a
// statement: the review goes on, as something worse may stand behind it.
func (e *evaluation) besidePs(call *syntax.CallExpr, argv []string) {
	if !slices.ContainsFunc(ruleViews(argv), func(view []string) bool { return normCmd(view[0]) == "ps" }) {
		return
	}
	inFront := slices.ContainsFunc(call.Assigns, func(a *syntax.Assign) bool { return a.Name == nil || !harmlessForPs(a.Name.Value) })
	e.psSets = e.psSets || e.ps.named || inFront && normCmd(argv[0]) == "ps"
	e.psAsks = e.psAsks || e.ps.unknown && showsMoreBSD(argv)
}

// psReason is reason, why the review stops, with what besidePs has noted.
func (e *evaluation) psReason(reason string) string {
	switch {
	case e.psSets && (reason == "" || reason == setsPs):
		return e.unclear(setsPs)
	case e.psSets:
		return e.unclear(setsPs + ", and " + reason)
	case e.psAsks && reason == "":
		return "may set a variable by which " + psRisk
	}
	return reason
}

// unknownText stands in flat for what only the shell knows.
const unknownText = "\x00"

// flat is the text of w, whatever its quotes.
func flat(w *syntax.Word) string {
	var b strings.Builder
	var add func(parts []syntax.WordPart)
	add = func(parts []syntax.WordPart) {
		for _, p := range parts {
			switch p := p.(type) {
			case *syntax.Lit:
				b.WriteString(strings.ReplaceAll(p.Value, `\`, ""))
			case *syntax.SglQuoted:
				if p.Dollar && strings.Contains(p.Value, `\`) { // such as $'\x50'
					b.WriteString(unknownText)
				}
				b.WriteString(p.Value)
			case *syntax.DblQuoted:
				add(p.Parts)
			default:
				b.WriteString(unknownText)
			}
		}
	}
	add(w.Parts)
	return b.String()
}

// dynamicName reports whether only the shell knows which variable w, such as "$x=1", gives a value.
func dynamicName(w *syntax.Word) bool {
	name, _, _ := strings.Cut(flat(w), "=")
	return strings.ContainsAny(name, unknownText+"{")
}

// showsMoreBSD reports whether the ps of args shows the environment once it reads them as that of
// BSD does: for an "e" behind a dash.
func showsMoreBSD(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "e")
	})
}

// harmlessForPs are the variables, set in front of one call, that do not change how ps reads its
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
