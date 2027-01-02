package agent

import (
	"regexp"
	"slices"
	"strings"
)

// cmdSpec is one auto-approvable command: the options it may use and how its
// operands are checked. Unknown options make the command ask.
type cmdSpec struct {
	opts           optSpec
	noOperands     bool
	minOps, maxOps int  // maxOps 0 is any number
	noRoot         bool // an operand may not be the worktree root itself
	// texts is how many operands at the start are text and no path, as the pattern
	// of grep is; none of them when one of the options textIn gives that text.
	texts  int
	textIn string
	noDirs bool // an operand may not be a directory, where the command would follow links
}

// editCmds run without asking in acceptEdits mode when every operand is a
// writable path: inside the worktree, outside ~/.kode and outside .git. cp and
// mv may not recurse, follow links or take a target directory flag.
var editCmds = map[string]cmdSpec{
	"mkdir": {opts: opts("pv", "parents", "verbose"), minOps: 1},
	"touch": {opts: opts("acm"), minOps: 1},
	"rm":    {opts: opts("rRfdv", "recursive", "force", "dir", "verbose"), minOps: 1, noRoot: true},
	"rmdir": {opts: opts("pv", "parents", "verbose"), minOps: 1, noRoot: true},
	"mv":    {opts: opts("finv", "force", "interactive", "no-clobber", "verbose"), minOps: 2},
	"cp":    {opts: opts("finpvP", "force", "interactive", "no-clobber", "verbose"), minOps: 2},
}

// interpreters run code given as arguments or read from a file, so they always
// ask and are never offered for [p].
var interpreters = map[string]bool{
	"eval": true, "sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "csh": true,
	"tcsh": true, "fish": true, "su": true, "sandbox-exec": true, "ssh": true, "source": true, ".": true,
	"trap": true, "emulate": true, "alias": true, "compgen": true, "complete": true,
	"watch": true, "setsid": true, "script": true, "chroot": true, "unbuffer": true, "osascript": true,
}

// codeRunners run code that deny and ask rules cannot read: interpreters
// given inline code or a script, and recipe runners that execute commands from
// repository files (gmake and bmake are make under other names). Auto mode asks
// before them, and before shells, eval, source and ./script, once any deny or
// ask rule is configured. Versioned names ("python3.12", "node18") match after
// the version is trimmed. Test runners and package scripts (go test, npm test,
// cargo build) also run repository code and are not listed: the sandbox, not
// the rules, is what contains them.
var codeRunners = map[string]bool{
	"python": true, "node": true, "nodejs": true, "perl": true, "ruby": true, "php": true, "lua": true,
	"luajit": true, "deno": true, "bun": true, "tclsh": true,
	"make": true, "gmake": true, "bmake": true, "just": true, "rake": true,
}

// runsHiddenCode reports whether a call runs code the rules cannot see.
func (e *evaluation) runsHiddenCode(c callWords) bool {
	// A word kode cannot read keeps its place, so a sed or awk script must be
	// readable where it stands. One that may vanish or split moves the others,
	// so the readable words are judged by themselves too.
	return slices.ContainsFunc(ruleViews(c.held), e.runsCode) ||
		slices.Contains(c.held, anyWords) && slices.ContainsFunc(ruleViews(c.known), e.runsCode)
}

// runsCode reports whether view runs code the rules cannot see: a code
// runner, an interpreter from the interpreters list, a program named by path
// such as ./build.sh, or a sed or awk script that may run a command.
func (e *evaluation) runsCode(view []string) bool {
	name := view[0]
	if strings.ContainsRune(name, '/') {
		return true
	}
	cmd := foldName(name)
	return interpreters[cmd] || codeRunners[strings.TrimRight(cmd, "0123456789.")] || e.scriptRunsCode(view)
}

// scriptRunsCode judges the commands that take code as an argument.
func (e *evaluation) scriptRunsCode(view []string) bool {
	if len(view) == 2 && (view[1] == "--version" || view[1] == "--help") {
		return false
	}
	switch foldName(view[0]) {
	case "mapfile", "readarray": // bash runs the callback of -C
		return slices.ContainsFunc(view[1:], func(arg string) bool { return strings.HasPrefix(arg, "-") && strings.Contains(arg, "C") })
	case "sed", "gsed":
		_, plain := e.sedDialectOK(view[1:], false, false)
		return !plain
	case "awk", "gawk", "mawk", "nawk":
		return awkRunsCode(view[1:])
	}
	return false
}

// awkRunsCode reports whether an awk call may run a command: its program may,
// or is not an argument kode can read.
func awkRunsCode(args []string) bool {
	at, ok := awkProgramAt(args)
	return !ok || awkProgramRuns(args[at])
}

// awkProgramAt returns where the program of an awk call stands. ok is false when it is
// not an argument kode can read: -f or another option, or none.
func awkProgramAt(args []string) (at int, ok bool) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-F" || a == "-v":
			if i++; i < len(args) && args[i] == anyWords {
				return 0, false
			}
		case a == "--" || strings.HasPrefix(a, "-F") || strings.HasPrefix(a, "-v"):
		case strings.HasPrefix(a, "-"):
			return 0, false
		default:
			return i, true
		}
	}
	return 0, false
}

// awkRedirectedRead matches a getline that reads a file the program names.
var awkRedirectedRead = regexp.MustCompile(`\bgetline\b[^;\n}]*<`)

// awkOpensFiles reports whether cmd is awk with a program that opens files on
// its own, by "getline <" or through the list of files in ARGV. A program kode
// cannot read at all is code it cannot see into, which is judged as that.
func awkOpensFiles(cmd string, args []string) bool {
	switch cmd {
	case "awk", "gawk", "mawk", "nawk":
	default:
		return false
	}
	at, found := awkProgramAt(args)
	if !found {
		return false
	}
	code, ok := awkCode(args[at])
	code = strings.ReplaceAll(code, "\\\n", "") // a continued line is one
	return ok && (strings.Contains(code, "ARGV") || awkRedirectedRead.MatchString(code))
}

// awkProgramRuns reports whether program calls system or a function by name
// ("@f"), or holds a pipe, or cannot be read.
func awkProgramRuns(program string) bool {
	if strings.ContainsAny(program, oneWord+anyWords) {
		return true
	}
	code, ok := awkCode(program)
	return !ok || strings.Contains(code, "system") || strings.Contains(code, "@") ||
		strings.Contains(strings.ReplaceAll(code, "||", ""), "|")
}

// awkCode returns program without its strings, regular expressions and
// comments. ok is false when where one of them ends is unclear.
func awkCode(program string) (string, bool) {
	var code strings.Builder
	for i := 0; i < len(program); i++ {
		switch c := program[i]; {
		case c == '#':
			for i+1 < len(program) && program[i+1] != '\n' {
				i++
			}
		case c == '"' || c == '/' && startsRegexp(code.String()):
			end, ok := awkLiteralEnd(program, i)
			if !ok {
				return "", false
			}
			i = end
			code.WriteByte('_') // a value stands here
		case c == '/' && mayOpenLiteral(program[i+1:]):
			return "", false
		default:
			code.WriteByte(c)
		}
	}
	return code.String(), true
}

// startsRegexp reports whether a "/" after code opens a regular expression,
// which it does where no value stands for it to divide.
func startsRegexp(code string) bool {
	code = strings.TrimRight(code, " \t")
	if code == "" {
		return true
	}
	if strings.HasSuffix(code, "++") || strings.HasSuffix(code, "--") || strings.HasSuffix(code, "\\\n") {
		return false
	}
	return strings.IndexByte("(,~!{};&|=?:\n", code[len(code)-1]) >= 0
}

// mayOpenLiteral reports whether rest, which follows a "/" taken as division,
// reads differently if that "/" opens a regular expression after all, as in
// "if (x) /\"/": a quote or a "#" stands before another "/" on the line.
func mayOpenLiteral(rest string) bool {
	line, _, _ := strings.Cut(rest, "\n")
	body, _, closed := strings.Cut(line, "/")
	return closed && strings.ContainsAny(body, `"#`)
}

// awkLiteralEnd returns the index of the byte that ends the string or regular
// expression opened at i. ok is false when it does not end on its line, or
// when a bracket holds the closing "/", which awks read differently.
func awkLiteralEnd(program string, i int) (end int, ok bool) {
	quote, depth := program[i], 0
	for j := i + 1; j < len(program); j++ {
		switch program[j] {
		case '\\':
			j++
		case '\n':
			return 0, false
		case quote:
			return j, depth == 0
		case '[':
			if quote == '/' {
				depth++
				// "]" written first is plain text
				rest := strings.TrimPrefix(program[j+1:], "^")
				if strings.HasPrefix(rest, "]") {
					j = len(program) - len(rest)
				}
			}
		case ']':
			depth = max(depth-1, 0)
		}
	}
	return 0, false
}

// detaches reports whether view hands a command to the server of screen or
// tmux, which may run outside the sandbox. What nohup, setsid or "&" start stays
// in it and ends with the command.
func detaches(cmd string, view []string) bool {
	return (cmd == "screen" || cmd == "tmux") && len(view) > 1 && view[1] != "-V"
}

// dumpsEnv reports whether view prints environment variables: printenv, env
// with no command to run (last is set when no inner command follows), and
// export, set, declare or typeset with no names.
func dumpsEnv(cmd string, view []string, last bool) bool {
	switch cmd {
	case "printenv":
		return true
	case "env":
		return last
	case "set":
		return len(view) == 1 || len(view) == 2 && (view[1] == "-p" || view[1] == "-x")
	case "export", "declare", "typeset":
		return !slices.ContainsFunc(view[1:], func(a string) bool { return !strings.HasPrefix(a, "-") })
	}
	return false
}

// cdTarget returns the directory cd, chdir or pushd changes to. ok is false
// when the path check cannot follow it: no directory (home), "-" and "+1" (the
// directory stack), two words (zsh edits the current path with them), unknown
// options, or ".." after another component, which cd resolves by name.
func cdTarget(view []string) (target string, ok bool) {
	args := view[1:]
	for len(args) > 0 && isCdOption(args[0]) {
		args = args[1:]
	}
	if len(args) != 1 || args[0] == "" || args[0][0] == '-' || args[0][0] == '+' {
		return "", false
	}
	parts := strings.Split(args[0], "/")
	up := func(name string) bool { return name == ".." }
	for len(parts) > 0 && up(parts[0]) {
		parts = parts[1:]
	}
	return args[0], !slices.ContainsFunc(parts, up)
}

func isCdOption(a string) bool {
	return a == "--" || len(a) > 1 && a[0] == '-' && strings.Trim(a[1:], "LPqs") == ""
}

// pathMutators can create, move or link paths, so the path checks of the
// commands after them in the same chain no longer hold.
var pathMutators = map[string]bool{
	"mv": true, "cp": true, "ln": true, "link": true, "mkdir": true, "touch": true,
	"install": true, "tar": true, "unzip": true, "rsync": true,
}

// writesOperands reports whether view may write to its path operands: the
// acceptEdits filesystem commands, the path mutators, sed -i and a few more.
// Auto mode treats every outside path such a command names as written, so it
// asks even where reading would have been fine.
func writesOperands(cmd string, view []string) bool {
	switch cmd {
	case "tee", "truncate", "chmod", "chown", "chgrp", "shred", "patch":
		return true
	case "sed":
		return slices.ContainsFunc(view[1:], func(a string) bool {
			return strings.HasPrefix(a, "--in-place") ||
				(len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsRune(a, 'i'))
		})
	}
	_, edit := editCmds[cmd]
	return edit || pathMutators[cmd]
}

// mutatesPaths reports whether a command may have a path lead somewhere else than before.
// What mkdir and touch make is where its path says, but a pattern may match it.
func mutatesPaths(cmd string, argv []string) bool {
	if cmd == "git" {
		return !isGitReadOnly(argv[1:])
	}
	return pathMutators[cmd] && cmd != "mkdir" && cmd != "touch"
}

// networkUses are the subcommands, of one word or two, that need the network. A tool
// without any here always needs it.
var networkUses = map[string][]string{
	"curl": nil, "wget": nil, "nc": nil, "ncat": nil, "socat": nil, "scp": nil, "rsync": nil, "uvx": nil, "pipx": nil,
	"go":  {"get", "mod download"},
	"npm": nodeUses, "pnpm": nodeUses, "yarn": nodeUses, "bun": nodeUses,
	"pip": {"install", "download", "index"}, "pip3": {"install", "download", "index"},
	"uv":     {"sync", "add", "lock", "tool", "pip install", "pip sync", "pip compile", "python install"},
	"poetry": {"install", "add", "update", "lock"}, "bundle": {"install", "add", "update", "lock"},
	"cargo": {"fetch", "install"},
	"git":   {"clone", "fetch", "pull", "push", "ls-remote"},
}

var nodeUses = []string{"install", "i", "ci", "add", "update", "up", "upgrade", "outdated", "view", "info", "show", "search", "dlx"}

func isNetworkCommand(cmd string, argv []string) bool {
	uses, known := networkUses[cmd]
	if !known || len(uses) == 0 {
		return known
	}
	if globals := subcommandTools[cmd]; len(globals) > 0 {
		argv = append([]string{cmd}, argv[min(afterGlobals(globals, argv), len(argv)):]...)
	}
	if len(argv) == 1 {
		return cmd == "yarn"
	}
	two := ""
	if len(argv) > 2 {
		two = argv[1] + " " + argv[2]
		if (argv[1] == "create" || argv[1] == "init") && slices.Equal(uses, nodeUses) && !strings.HasPrefix(argv[2], "-") {
			return true // npm create vite, but not npm init -y
		}
	}
	return slices.Contains(uses, argv[1]) || slices.Contains(uses, two)
}

// dangerousUse names options that run another program or write files, which
// an allow rule for the command must not cover.
func dangerousUse(cmd string, argv []string) string {
	switch cmd {
	case "git":
		return gitRisk(argv[1:])
	case "go":
		return goRisk(argv[1:])
	case "ps":
		if psShowsEnvironment(argv[1:]) {
			return psRisk
		}
	case "find":
		for _, a := range argv[1:] {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
				return "find " + a + " runs commands or writes files"
			}
		}
	}
	return ""
}

func goRisk(args []string) string {
	switch { // go -C <dir> comes before the subcommand
	case len(args) > 1 && (args[0] == "-C" || args[0] == "--C"):
		args = args[2:]
	case len(args) > 0 && (strings.HasPrefix(args[0], "-C=") || strings.HasPrefix(args[0], "--C=")):
		args = args[1:]
	}
	if len(args) > 0 && args[0] == "env" && slices.ContainsFunc(args[1:], func(a string) bool {
		return a == "-w" || a == "-u" || strings.HasPrefix(a, "-w=") || strings.HasPrefix(a, "-u=")
	}) {
		return "go env -w changes flags for later go commands"
	}
	for i, a := range args {
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch name {
		case "exec", "toolexec", "vettool":
			return "go -" + name + " runs another program"
		case "ldflags":
			if !hasVal && i+1 < len(args) {
				val = args[i+1]
			}
			if strings.Contains(val, "extld") || strings.Contains(val, "extar") {
				return "go -ldflags with an external linker runs another program"
			}
		}
	}
	return ""
}

// editOK reports whether argv is an acceptEdits filesystem command whose
// operands all stay writable, and how many words it path-checked.
func (e *evaluation) editOK(cmd string, argv []string) (int, bool) {
	if cmd == "sed" {
		return e.sedOK(argv[1:])
	}
	spec, ok := editCmds[cmd]
	if !ok {
		return 0, false
	}
	operands, paths, ok := spec.opts.parse(argv[1:])
	if !ok || len(operands) < spec.minOps {
		return 0, false
	}
	if _, place := e.paths.movesPlaces(argv); place != nil {
		return 0, false
	}
	words := append(operands, paths...)
	for i, w := range words {
		goes := spec.noRoot || cmd == "mv" && i < len(operands)-1 // from where it is
		stays := cmd == "cp" && i < len(operands)-1 && e.paths.copyable(w)
		if !stays && !e.paths.writable(w) || goes && e.paths.isRoot(w) {
			return 0, false
		}
	}
	return len(words), true
}
