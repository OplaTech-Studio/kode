package agent

import (
	"regexp"
	"slices"
	"strings"
)

// cmdSpec is one auto-approvable command: the options it may use and how its
// operands are checked. Unknown options make the command ask.
type cmdSpec struct {
	opts       optSpec
	noOperands bool
	minOps     int
	noRoot     bool // an operand may not be the worktree root itself
}

// readOnlyCmds run without asking in every mode when every operand is a
// readable path inside the worktree.
var readOnlyCmds = map[string]cmdSpec{
	"ls": {opts: opts("@ABCFGHILOPRSTUWabcdefghiklmnopqrstuvwxy1%,",
		"all", "almost-all", "color::", "human-readable", "classify", "directory", "recursive", "reverse", "size")},
	"cat": {opts: opts("benstuvAETl",
		"number", "number-nonblank", "show-all", "show-ends", "show-tabs", "squeeze-blank", "show-nonprinting")},
	"head":   {opts: opts("n:c:qv#", "lines:", "bytes:", "quiet", "silent", "verbose")},
	"tail":   {opts: opts("n:c:b:fFqrv#", "lines:", "bytes:", "follow::", "quiet", "silent", "verbose")},
	"wc":     {opts: opts("clmwL", "bytes", "chars", "lines", "words", "max-line-length")},
	"pwd":    {opts: opts("LP"), noOperands: true},
	"whoami": {noOperands: true},
	"uname": {opts: opts("amnoprsv", "all", "kernel-name", "nodename", "kernel-release", "kernel-version",
		"machine", "processor", "hardware-platform", "operating-system"), noOperands: true},
	"date": {opts: opts("uR", "utc", "universal", "rfc-email"), noOperands: true},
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
	program, ok := awkProgram(args)
	return !ok || awkProgramRuns(program)
}

// awkProgram returns the program of an awk call. ok is false when it is not an
// argument kode can read: -f or another option, or none.
func awkProgram(args []string) (program string, ok bool) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-F" || a == "-v":
			if i++; i < len(args) && args[i] == anyWords {
				return "", false
			}
		case a == "--" || strings.HasPrefix(a, "-F") || strings.HasPrefix(a, "-v"):
		case strings.HasPrefix(a, "-"):
			return "", false
		default:
			return a, true
		}
	}
	return "", false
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
	program, found := awkProgram(args)
	code, ok := awkCode(program)
	code = strings.ReplaceAll(code, "\\\n", "") // a continued line is one
	return found && ok && (strings.Contains(code, "ARGV") || awkRedirectedRead.MatchString(code))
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
	case "export", "set", "declare", "typeset":
		return len(view) == 1 || (len(view) == 2 && (view[1] == "-p" || view[1] == "-x"))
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

func mutatesPaths(cmd string, argv []string) bool {
	if cmd == "git" {
		return !isGitReadOnly(argv[1:])
	}
	return pathMutators[cmd]
}

func isNetworkCommand(cmd string, argv []string) bool {
	if globals := subcommandTools[cmd]; len(globals) > 0 {
		argv = append([]string{cmd}, argv[min(afterGlobals(globals, argv), len(argv)):]...)
	}
	switch cmd {
	case "curl", "wget", "nc", "ncat", "socat", "scp", "rsync":
		return true
	case "go":
		return len(argv) >= 2 && (argv[1] == "get" || (len(argv) >= 3 && argv[1] == "mod" && argv[2] == "download"))
	case "npm", "pnpm", "yarn", "bun":
		if len(argv) == 1 && cmd == "yarn" {
			return true
		}
		return len(argv) >= 2 && slices.Contains([]string{"install", "i", "ci", "add", "update"}, argv[1])
	case "pip", "pip3":
		return len(argv) >= 2 && argv[1] == "install"
	case "uvx", "pipx":
		return true
	case "uv":
		return len(argv) >= 2 && slices.Contains([]string{"sync", "add", "lock", "tool"}, argv[1]) ||
			len(argv) >= 3 && slices.Contains([]string{"pip install", "pip sync", "pip compile", "python install"}, argv[1]+" "+argv[2])
	case "poetry", "bundle":
		return len(argv) >= 2 && slices.Contains([]string{"install", "add", "update", "lock"}, argv[1])
	case "cargo":
		return len(argv) >= 2 && slices.Contains([]string{"fetch", "install"}, argv[1])
	case "git":
		return len(argv) >= 2 && slices.Contains([]string{"clone", "fetch", "pull", "push", "ls-remote"}, argv[1])
	default:
		return false
	}
}

// dangerousUse names options that run another program or write files, which
// an allow rule for the command must not cover.
func dangerousUse(cmd string, argv []string) string {
	switch cmd {
	case "git":
		return gitRisk(argv[1:])
	case "go":
		return goRisk(argv[1:])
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

// readOnlyOK reports whether argv is a built-in read-only command whose
// operands all stay readable, and how many words it path-checked.
func (e *evaluation) readOnlyOK(cmd string, argv []string) (int, bool) {
	if cmd == "git" {
		return e.gitReadOnlyOK(argv[1:])
	}
	spec, ok := readOnlyCmds[cmd]
	if !ok {
		return 0, false
	}
	operands, paths, ok := spec.opts.parse(argv[1:])
	if !ok || (spec.noOperands && len(operands) > 0) {
		return 0, false
	}
	words := append(operands, paths...)
	return len(words), e.paths.allReadable(words)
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
	words := append(operands, paths...)
	for _, w := range words {
		if !e.paths.writable(w) || (spec.noRoot && e.paths.isRoot(w)) {
			return 0, false
		}
	}
	return len(words), true
}
