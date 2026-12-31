package agent

import (
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// allTexts is a cmdSpec.texts for a command that takes every operand for text.
const allTexts = -1

var (
	grepShort = "acEFGHhIiLlnoPqrsvwxy" + "e:m:A:B:C:#"
	grepLong  = []string{
		"extended-regexp", "fixed-strings", "basic-regexp", "perl-regexp", "regexp:", "ignore-case", "no-ignore-case",
		"invert-match", "word-regexp", "line-regexp", "count", "color::", "files-with-matches", "files-without-match",
		"max-count:", "only-matching", "quiet", "silent", "no-messages", "with-filename", "no-filename", "line-number",
		"after-context:", "before-context:", grepContext(), "text", "binary-files:", "recursive", "include:", "exclude:", "exclude-dir:",
	}
)

// grepContext is the option --context of grep, which takes the next word for its
// number in GNU's and leaves it alone in BSD's.
func grepContext() string {
	if runtime.GOOS == "linux" {
		return "context:"
	}
	return "context::"
}

// readOnlyCmds run without asking in every mode when every operand is a
// readable path inside the worktree. An option is left out when it writes a file,
// starts a program, takes the names of files from a file, or follows links.
var readOnlyCmds = map[string]cmdSpec{
	"ls": {opts: opts("@ABCFGHIOPRSTUWabcdefghiklmnopqrstuvwxy1%,",
		"all", "almost-all", "color::", "human-readable", "classify", "directory", "recursive", "reverse", "size")},
	"cat": {opts: opts("benstuvAETl",
		"number", "number-nonblank", "show-all", "show-ends", "show-tabs", "squeeze-blank", "show-nonprinting")},
	"head":   {opts: opts("n:c:qv#", "lines:", "bytes:", "quiet", "silent", "verbose")},
	"tail":   {opts: opts("n:c:b:fFqrv#", "lines:", "bytes:", "follow::", "quiet", "silent", "verbose")},
	"wc":     {opts: opts("clmwL", "bytes", "chars", "lines", "words", "max-line-length")},
	"pwd":    {opts: opts("LP"), noOperands: true},
	"whoami": {noOperands: true},
	"id":     {opts: opts("Ggnru"), noOperands: true},
	"true":   {noOperands: true},
	"false":  {noOperands: true},
	"uname": {opts: opts("amnoprsv", "all", "kernel-name", "nodename", "kernel-release", "kernel-version",
		"machine", "processor", "hardware-platform", "operating-system"), noOperands: true},
	"date": {opts: opts("uR", "utc", "universal", "rfc-email"), noOperands: true},

	"grep":  {opts: opts(grepShort, grepLong...), texts: 1, textIn: patternOpts},
	"egrep": {opts: opts(grepShort, grepLong...), texts: 1, textIn: patternOpts},
	"fgrep": {opts: opts(grepShort, grepLong...), texts: 1, textIn: patternOpts},
	"rg": {opts: opts("acFHhIilNnoPpqSsUuVvwx.0"+"e:m:A:B:C:g:t:T:d:j:M:r:",
		"regexp:", "ignore-case", "smart-case", "case-sensitive", "fixed-strings", "word-regexp", "line-regexp",
		"invert-match", "count", "count-matches", "files-with-matches", "files-without-match", "only-matching",
		"line-number", "no-line-number", "with-filename", "no-filename", "heading", "no-heading", "column",
		"after-context:", "before-context:", "context:", "max-count:", "max-depth:", "max-columns:", "glob:", "iglob:",
		"type:", "type-not:", "files", "hidden", "no-ignore", "no-ignore-vcs", "multiline", "multiline-dotall", "pcre2", "replace:",
		"sort:", "sortr:", "stats", "trim", "json", "color:", "quiet", "no-messages", "text", "unrestricted"),
		texts: 1, textIn: patternOpts + " --files"},

	"sort": {opts: withDanger(opts("bdfghiMnRrsuVcz"+"k:t:", "reverse", "numeric-sort", "unique", "key:", "field-separator:", "version-sort",
		"human-numeric-sort", "ignore-case", "stable", "check::"), "output", "compress-program", "files0-from", "temporary-directory", "random-source")},
	// A second operand of uniq is where it writes to.
	"uniq": {opts: opts("cdDiu"+"f:s:w:", "count", "repeated", "unique", "ignore-case"), maxOps: 1},
	"cut": {opts: opts("nsz"+"b:c:d:f:", "bytes:", "characters:", "fields:", "delimiter:", "only-delimited",
		"complement", "output-delimiter:")},
	"tr": {opts: opts("cCdstu", "delete", "squeeze-repeats", "complement"), texts: allTexts},
	"nl": {opts: opts("p" + "b:d:f:h:i:l:n:s:v:w:")},
	"jq": {opts: opts("cenrjsSCMa", "compact-output", "raw-output", "null-input", "slurp", "sort-keys", "exit-status",
		"join-output", "raw-input", "tab"), texts: 1},
	"diff": {opts: opts("abBdeEiNpqstTuwy"+"C:U:W:", "brief", "unified::", "context::", "ignore-all-space", "ignore-space-change",
		"ignore-blank-lines", "ignore-case", "side-by-side", "color::", "text", "report-identical-files", "width:"), noDirs: true},
	"cmp": {opts: opts("bls", "print-bytes", "verbose", "quiet", "silent")},
	"du": {opts: opts("achHkmsx0"+"d:", "all", "total", "human-readable", "summarize", "max-depth:", "apparent-size", "bytes",
		"one-file-system")},
	"stat":     {opts: opts("nrsqxtc:"+statFormat(), "format:", "printf:", "terse")},
	"file":     {opts: opts("bhIikn0", "brief", "mime", "mime-type", "mime-encoding")},
	"realpath": {opts: opts("eqmsz", "canonicalize-existing", "canonicalize-missing", "quiet"), minOps: 1},
	"readlink": {opts: opts("efmnqsz", "canonicalize", "canonicalize-existing", "canonicalize-missing"), minOps: 1},
	"tree":     {opts: opts("adfghipqstrACDFSuv"+"L:I:P:", "dirsfirst", "noreport", "gitignore", "prune", "sort:")},
	"basename": {opts: opts("az"+"s:", "multiple", "suffix:"), texts: allTexts},
	"dirname":  {opts: opts("z"), texts: allTexts},
	"test":     {opts: opts("defhLnrswxz")},
	"[":        {opts: opts("defhLnrswxz")},
}

// statFormat is the option -f of stat: the format in BSD's, and a flag in GNU's.
func statFormat() string {
	if runtime.GOOS == "linux" {
		return "f"
	}
	return "f:"
}

// jqLooksAround matches the words by which a filter of jq loads a file from any
// directory, or shows the environment.
var jqLooksAround = regexp.MustCompile(`\b(?:import|include|env|ENV)\b`)

// withDanger is s with the options that no abbreviation may reach.
func withDanger(s optSpec, long ...string) optSpec {
	s.danger = long
	return s
}

// versionCmds are tools that are often asked for their version, which is all
// they do then. Not among them are those that let a repository name the program
// that answers, as cargo, yarn and dotnet do.
var versionCmds = map[string]bool{
	"node": true, "npm": true, "bun": true, "deno": true, "python": true, "python3": true, "pip": true, "pip3": true,
	"ruby": true, "java": true, "javac": true, "php": true, "perl": true, "gcc": true, "clang": true, "cmake": true, "make": true,
	"rg": true, "jq": true,
}

// shellOwn are commands that zsh runs itself, and in a way of its own: its echo
// reads "\n" and /bin/echo does not.
var shellOwn = map[string]bool{"echo": true, "printf": true, "test": true, "[": true}

// readsMatches returns args as text when some of them are patterns for the names
// of files, such as *.go, and the command only reads whatever they match.
func (e *evaluation) readsMatches(args []*syntax.Word) ([]string, bool) {
	argv := make([]string, len(args))
	patterns := false
	for i, w := range args {
		text, ok := safeArgvWord(w)
		if !ok {
			text = w.Lit()
			if i == 0 || !namesFiles.MatchString(text) || !e.allMatchesReadable(text) {
				return nil, false
			}
			patterns = true
		}
		argv[i] = text
	}
	if !patterns || placesMatter[normCmd(argv[0])] {
		return nil, false
	}
	_, ok := e.readOnlyOK(normCmd(argv[0]), argv)
	return argv, ok
}

// placesMatter are the commands to which a file is something else at another place,
// and which a pattern may give more or other files than it seems: uniq writes to its
// second one, jq runs its first one, and diff goes through two directories.
var placesMatter = map[string]bool{"uniq": true, "jq": true, "diff": true}

// namesFiles matches a relative pattern of plain wildcards.
var namesFiles = regexp.MustCompile(`^(?:[A-Za-z0-9_.][A-Za-z0-9_./-]*)?[*?](?:[A-Za-z0-9_./?-]|\*[A-Za-z0-9_./-])*\*?$`)

// upAgain matches a "." or ".." behind a wildcard. Go lists no name for it, and the
// shell goes there, out of a link too.
var upAgain = regexp.MustCompile(`/\.\.?(?:/|$)`)

// allMatchesReadable reports whether every file that pattern matches is readable
// and none has a name that a command would take for an option.
func (e *evaluation) allMatchesReadable(pattern string) bool {
	wild := pattern[strings.IndexAny(pattern, "*?"):]
	if e.paths == nil || e.paths.lost || strings.Contains(wild, "**") || upAgain.MatchString(wild) {
		return false
	}
	names, ok := e.paths.list(pattern)
	return ok && !slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "-") }) && e.paths.allReadable(names)
}

// readOnlyOK reports whether argv is a built-in read-only command whose
// operands all stay readable, and how many words it path-checked.
func (e *evaluation) readOnlyOK(cmd string, argv []string) (int, bool) {
	args := argv[1:]
	switch cmd {
	case "git":
		return e.gitReadOnlyOK(args)
	case "go":
		return e.goReadOnlyOK(args)
	case "find":
		return e.findReadOnlyOK(args)
	case "sed":
		return e.sedReadOnlyOK(args)
	case "awk", "gawk", "mawk", "nawk":
		return e.awkReadOnlyOK(args)
	case "echo", "which":
		return 0, true
	case "printf": // -v sets a variable
		return 0, len(args) > 0 && !strings.HasPrefix(args[0], "-")
	case "[":
		if len(args) == 0 || args[len(args)-1] != "]" {
			return 0, false
		}
		args = args[:len(args)-1]
	case "jq":
		if slices.ContainsFunc(args, jqLooksAround.MatchString) {
			return 0, false
		}
	case "date":
		if n := len(args); n > 0 && strings.HasPrefix(args[n-1], "+") {
			args = args[:n-1] // how to write it
		}
	}
	if versionCmds[cmd] && len(args) == 1 && args[0] == "--version" {
		return 0, true
	}
	spec, ok := readOnlyCmds[cmd]
	if !ok {
		return 0, showsMachine(cmd, args)
	}
	return e.specOK(spec, args)
}

// specOK reports whether args are options that spec knows and operands that are
// text or readable, and how many words it path-checked.
func (e *evaluation) specOK(spec cmdSpec, args []string) (int, bool) {
	operands, paths, ok := spec.opts.parse(args)
	switch {
	case !ok, spec.noOperands && len(operands) > 0, len(operands) < spec.minOps, spec.maxOps > 0 && len(operands) > spec.maxOps:
		return 0, false
	case spec.texts == allTexts:
		return 0, true
	case spec.texts > 0 && !givesOption(args, spec.textIn):
		operands = operands[min(spec.texts, len(operands)):]
	}
	words := append(operands, paths...)
	if spec.noDirs && slices.ContainsFunc(operands, func(o string) bool {
		return !e.paths.everywhere(o, func(p string) bool { return !isDir(e.paths.landsAt(p)) })
	}) {
		return 0, false
	}
	return len(words), e.paths.allReadable(words)
}

// givesOption reports whether args may hold one of options, its value attached
// or not. A short one may stand at the end of others, as in "-rne x".
func givesOption(args []string, options string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		if len(a) < 2 || a[0] != '-' {
			return false
		}
		return slices.ContainsFunc(strings.Fields(options), func(o string) bool {
			if strings.HasPrefix(o, "--") {
				name, _, _ := strings.Cut(a, "=")
				return len(name) > 2 && strings.HasPrefix(o, name)
			}
			return a[1] != '-' && strings.Contains(a, o[1:])
		})
	})
}

// findTests are what find may look at: nothing here writes, starts a program,
// follows a link or reads the names of files from one.
var findTests = map[string]bool{
	"-name": true, "-iname": true, "-path": true, "-ipath": true, "-wholename": true, "-iwholename": true, "-regex": true, "-iregex": true,
	"-type": true, "-size": true, "-empty": true, "-mtime": true, "-mmin": true, "-ctime": true, "-cmin": true, "-atime": true, "-amin": true,
	"-maxdepth": true, "-mindepth": true, "-depth": true, "-prune": true, "-perm": true, "-user": true, "-group": true,
	"-not": true, "-o": true, "-or": true, "-a": true, "-and": true, "-print": true, "-print0": true, "-true": true, "-false": true, "-E": true,
}

func (e *evaluation) findReadOnlyOK(args []string) (int, bool) {
	for len(args) > 0 && slices.Contains([]string{"-E", "-X", "-d", "-s", "-x"}, args[0]) && findTests[args[0]] {
		args = args[1:] // BSD find takes these before the directories
	}
	starts := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") || a == "!" || a == "(" })
	if starts < 0 {
		starts = len(args)
	}
	for _, a := range args[starts:] {
		if strings.HasPrefix(a, "-") && !findTests[a] && !isDigits(strings.TrimRight(a[1:], "ckMGbw")) {
			return 0, false
		}
	}
	return starts, e.paths.allReadable(args[:starts])
}

// sedShows matches sed commands that print, delete or stop, each with addresses
// that every sed ends at the same slash.
var sedShows = regexp.MustCompile(`^(?:\s*(?:` + sedPlace + `(?:,(?:\+\d+|` + sedPlace + `))?\s*)?[pdq=]\s*(?:;|$))+$`)

const sedPlace = `(?:\d+|\$|/(?:[^/\\\[\n]|\\[^\n]|\[[^\]/\\\n]+\])*/)`

// sedReadOnlyOK reports whether sed only prints the files of args, edited or not.
// Options stand before the script here: GNU sed also takes them after it, where
// BSD sed takes them for files.
func (e *evaluation) sedReadOnlyOK(args []string) (int, bool) {
	var scripts []string
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		switch a := args[i]; {
		case a == "-e" && i+1 < len(args):
			i++
			scripts = append(scripts, args[i])
		case strings.Trim(a, "nEr") != "-":
			return 0, false
		}
	}
	files := args[i:]
	if len(scripts) == 0 {
		if len(files) == 0 {
			return 0, false
		}
		scripts, files = files[:1], files[1:]
	}
	if slices.ContainsFunc(files, func(f string) bool { return strings.HasPrefix(f, "-") }) {
		return 0, false
	}
	for _, s := range scripts {
		if !isSafeSedScript(s) && !sedShows.MatchString(s) {
			return 0, false
		}
	}
	return len(files), e.paths.allReadable(files)
}

var (
	goListSpec = cmdSpec{opts: opts("", "m", "json::", "e", "deps", "test", "f:")}
	goDocOpts  = opts("", "all", "short", "src", "u", "c", "cmd")
)

// goReadOnlyOK accepts what only tells about packages. Go takes its options with
// one dash or two.
func (e *evaluation) goReadOnlyOK(args []string) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	long := slices.Clone(args[1:])
	for i, a := range long {
		if len(a) > 2 && a[0] == '-' && a[1] != '-' || len(a) == 2 && a[0] == '-' {
			long[i] = "-" + a
		}
	}
	switch args[0] {
	case "env": // but "go env -w", see goRisk
		return 0, true
	case "version": // of programs too
		files := slices.DeleteFunc(slices.Clone(args[1:]), func(a string) bool { return strings.HasPrefix(a, "-") })
		return len(files), e.paths.allReadable(files)
	case "list":
		return e.specOK(goListSpec, long)
	case "doc":
		names, _, ok := goDocOpts.parse(long)
		if e.docLeadsOut(args) {
			return 0, false
		}
		paths := slices.DeleteFunc(names, func(n string) bool { return !strings.HasPrefix(n, "/") && !strings.HasPrefix(n, ".") })
		return len(paths), ok && e.paths.allReadable(paths)
	}
	return 0, false
}

// docLeadsOut reports whether args of go print the source of a package that may lie outside
// the workspace: a replace of go.mod, a use of go.work and a link name any directory. What the
// command changes of that before, kode cannot know.
func (e *evaluation) docLeadsOut(args []string) bool {
	at := slices.Index(args, "doc")
	if at < 0 || !slices.ContainsFunc(args[at:], func(a string) bool {
		return len(a) > 1 && a[0] == '-' && strings.HasPrefix(strings.TrimLeft(a, "-"), "src")
	}) {
		return false
	}
	if e.paths == nil || e.goSet || e.paths.lost {
		return true
	}
	dirs := append([]string{e.paths.worktree}, e.paths.dirs...)
	for i, a := range args {
		if name, value, attached := strings.Cut(strings.TrimLeft(a, "-"), "="); a != "" && a[0] == '-' && name == "C" {
			if !attached && i+1 < len(args) {
				value = args[i+1]
			}
			for _, dir := range slices.Clone(dirs) {
				dirs = append(dirs, filepath.Join(dir, value))
			}
		}
	}
	return slices.ContainsFunc(dirs, func(dir string) bool {
		return leadsOut(e.paths, dir) || slices.ContainsFunc(args[at:], func(a string) bool { return linkLeadsOut(e.paths, dir, a) })
	})
}

// linkLeadsOut reports whether the end of name, the path of a package with or without a symbol
// behind it, is a directory below dir that lies somewhere else.
func linkLeadsOut(c *pathChecker, dir, name string) bool {
	for rest := name; rest != ""; _, rest, _ = strings.Cut(rest, "/") {
		plain, _, _ := strings.Cut(filepath.Base(rest), ".")
		for _, p := range []string{rest, filepath.Join(filepath.Dir(rest), plain)} {
			if p = filepath.Join(dir, p); pathExists(p) && !c.inside(p) {
				return true
			}
		}
	}
	return false
}

// goVars are the variables by which go finds modules.
var goVars = []string{"GOWORK", "GOFLAGS", "GOPATH", "GOROOT", "GO111MODULE", "GOENV"}

// setsGo reports whether something in prog may change by what go finds the modules, before it
// prints the first source: one of goVars, or a command that may write one of the files.
func setsGo(prog *syntax.File, depth int) bool {
	sets, done := false, false
	syntax.Walk(prog, func(node syntax.Node) bool {
		if done || sets {
			return false
		}
		switch n := node.(type) {
		case *syntax.Assign:
			sets = n.Name != nil && slices.Contains(goVars, n.Name.Value)
		case *syntax.Redirect:
			to, ok := literalText(n.Word)
			sets = writesTarget(n.Op) && (!ok || strings.HasSuffix(to, "go.mod") || strings.HasSuffix(to, "go.work"))
		case *syntax.Stmt:
			if script, _, found, readable := shellString(n); found && readable && depth < maxShellDepth {
				sub, err := parseShell(script)
				sets = err != nil || setsGo(sub, depth+1)
			}
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			view := readCall(n.Args).known
			if done = len(view) > 1 && normCmd(view[0]) == "go" && slices.Contains(view, "doc") && slices.ContainsFunc(view, func(a string) bool { return strings.HasPrefix(strings.TrimLeft(a, "-"), "src") && a[0] == '-' }) && len(n.Assigns) == 0; !done {
				sets = makesFiles(n) && !leavesModules(view)
			}
		}
		return true
	})
	return sets
}

// leavesModules reports whether argv, which may make files, makes no go.mod or go.work.
func leavesModules(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	switch normCmd(argv[0]) {
	case "go":
		return slices.Contains([]string{"build", "vet", "test", "list", "version", "env", "doc", "fmt"}, argv[1])
	case "git":
		return slices.Contains([]string{"diff", "status", "log", "show", "ls-files", "branch", "add", "commit"}, argv[1])
	case "gofmt", "touch", "mkdir", "which", "type":
		return true
	case "sed", "awk", "find": // they may write what they are told to
		return !slices.ContainsFunc(argv, func(a string) bool {
			return strings.Contains(a, "go.mod") || strings.Contains(a, "go.work") || strings.HasPrefix(a, "-exec") || strings.HasPrefix(a, "-ok")
		})
	}
	return false
}

var (
	goComment = textutil.Lazily(`(?m)(?:^|\s)//.*$`)
	// goPlace matches a directory in go.mod or go.work: the names of modules begin otherwise.
	goPlace = textutil.Lazily(`(?m)(?:^|[\s(])(\.\.?(?:/[^\s)]*)?|/[^\s)]*)(?:$|[\s)])`)
)

// leadsOut reports whether a go.mod or go.work, in the directory from or above it, names a
// directory outside of the workspace, or one in quotes, which nobody writes and kode does not
// read. Go looks for go.work up to the root of the disk.
func leadsOut(c *pathChecker, from string) bool {
	for dir := c.landsAt(from); ; dir = filepath.Dir(dir) {
		if goFileLeadsOut(c, dir, "go.mod") || goFileLeadsOut(c, dir, "go.work") {
			return true
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

func goFileLeadsOut(c *pathChecker, dir, name string) bool {
	raw, err := config.ReadRegularFileMax(filepath.Join(dir, name), maxGoFile)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	text := goComment.Get().ReplaceAllString(string(raw), "")
	return strings.ContainsAny(text, "\"`") || slices.ContainsFunc(goPlace.Get().FindAllStringSubmatch(text, -1), func(m []string) bool {
		to := m[1]
		if !filepath.IsAbs(to) {
			to = filepath.Join(dir, to)
		}
		return !c.inside(to)
	})
}

const maxGoFile = 1 << 20
