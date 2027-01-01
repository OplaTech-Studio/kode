package agent

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// The commands that build, test, check or format a project. With the sandbox turned off, auto
// mode runs them at once, as the user has decided: they run what the project says, which a
// second model lets pass by the name anyway. Named is what is meant, never what is not, so a
// verb, a target, a script, an option or a form of an option that is missing here is left to
// the second model. Not here on purpose:
//   - npx, bunx, pnpm dlx, cargo +toolchain, go test of a package that is not named by its
//     directory, -mod=mod: they may fetch what they run first
//   - go generate, go run, make without a target: they run whatever the files name
//   - yarn lint, pnpm build: without such a script they start a program of that name
//   - -exec, -toolexec, -vettool, -overlay, -modfile, -gcflags, cargo --config, make --eval and
//     VAR=value, pytest -o and -p, mypy --python-executable, a reporter or a format by a path
//     and the like: they name a program, or a file in a way that the path checks do not read

// buildOpts are the options of a program with their dashes, exactly as they are written: an
// abbreviation may stand for another one, whose next word is then the verb. The value says
// what kind of word goes with it.
type buildOpts map[string]byte

const (
	optAlone  = 0   // none
	optMaybe  = '?' // an attached one, checked as a path
	optPath   = ':' // one that is checked as a path, attached or in the next word
	optDir    = '/' // the directory that the program goes to first
	optText   = '~' // a pattern that picks from what the program runs or says anyway, a number or a word of its own
	optChoice = '!' // one of buildChoices
	// These name a part of the project by something else than its path, see followsName.
	optPackage = '@' // the directory or the name of a package, which may begin with "@"
	optModule  = '%' // a module, a crate or a project
	optTarget  = '&' // a program, a test or an example of a crate
	optSource  = '$' // as optMaybe; a module too, which may stand in the next word
	optImports = '^' // directories and import paths of Go
)

// buildChoices are values that name something the programs have themselves. Any other may be
// a module of the workspace, or let go fetch what it does not find.
var buildChoices = words("readonly vendor all always auto never on off yes no true false " +
	"default verbose dot basic json junit html tap tap-flat hanging-process github-actions github gitlab sarif summary short long line native tree spec min " +
	"stylish compact unix concise full grouped text text-summary lcov lcovonly clover cobertura colored-line-number line-number tab checkstyle " +
	"node jsdom happy-dom edge-runtime threads forks vmThreads vmForks term term-missing xml annotate loadfile loadscope loadgroup worksteal load importlib prepend append")

func buildOptions(lists ...string) buildOpts {
	o := buildOpts{}
	for name := range strings.FieldsSeq(strings.Join(lists, " ")) {
		kind := byte(optAlone)
		if last := name[len(name)-1]; strings.IndexByte("?:/~!@%&$^", last) >= 0 {
			kind, name = last, name[:len(name)-1]
		}
		if len(name) == 1 {
			o["-"+name] = kind
		} else {
			o["--"+name] = kind
		}
	}
	return o
}

// buildTool is one program and how it is called.
type buildTool struct {
	verbs   map[string]buildOpts // by the first word, "" for a program without verbs
	globals buildOpts            // may stand before the verb
	only    map[string]bool      // operands have to be of these, and one has to be there
	places  bool                 // operands have to be directories or files, written as such
	// after is what may follow split: nothing without an entry, and any path with an empty one.
	split string
	after map[string]buildOpts
	// also says how many words at the start of args, where an option may stand, are a form
	// that is harmless and that no kind describes.
	also func(args []string) int
}

const (
	goBuilds = "C/ a? n? v? x? p~ race? msan? asan? cover? covermode~ coverpkg^ buildmode~ buildvcs? json? linkshared? mod! modcacherw? pgo: tags~ trimpath? "
	goTests  = "o: c? bench~ benchmem? benchtime~ blockprofile: blockprofilerate~ count~ coverprofile: cpu~ cpuprofile: failfast? fullpath? fuzz~ fuzztime~ fuzzminimizetime~ " +
		"list~ memprofile: memprofilerate~ mutexprofile: mutexprofilefraction~ parallel~ run~ short? shuffle~ skip~ timeout~ trace: vet~ "
	cargoBuilds = "F~ p% j~ q v r release all workspace all-targets all-features features~ no-default-features package% exclude~ lib bin& bins test& tests example& examples bench& benches " +
		"jobs~ locked offline frozen quiet verbose color! message-format! profile~ target: target-dir: manifest-path: keep-going timings ignore-rust-version "
	// What the scripts of a package, and the runners behind them, are usually given.
	scriptOpts = "t~ g~ u q i b run ci silent verbose quiet coverage? no-coverage bail? fix check noEmit pretty? color? no-color colors? watch? watchAll? runInBand maxWorkers~ passWithNoTests " +
		"testNamePattern~ testPathPattern~ testPathPatterns~ testTimeout~ test-name-pattern~ test-timeout~ timeout~ updateSnapshot update-snapshots update detectOpenHandles forceExit shard~ " +
		"grep~ reporter! reporters! max-warnings~ ext~ list-different "
)

var knownBuilds = sync.OnceValue(func() map[string]buildTool {
	one := func(lists ...string) buildTool {
		return buildTool{verbs: map[string]buildOpts{"": buildOptions(lists...)}}
	}
	pytest := one("q v s x l k~ m~ n~ r~ c: quiet verbose tb! maxfail~ exitfirst lf last-failed ff failed-first nf new-first sw stepwise showlocals capture~ durations~ durations-min~ co collect-only " +
		"no-header no-summary color! disable-warnings strict-markers strict-config strict import-mode! rootdir: confcutdir: ignore: ignore-glob~ deselect: junitxml: junit-xml: " +
		"cov$ cov-report: cov-config: cov-branch cov-append cov-fail-under~ no-cov numprocesses~ dist! timeout~ doctest-modules runslow log-level~ log-cli-level~ asyncio-mode! reruns~ reruns-delay~")
	pytest.also = reportsPlainly
	return map[string]buildTool{
		"go": {globals: buildOptions("C/"), verbs: map[string]buildOpts{
			"build": buildOptions(goBuilds, "o:"), "test": buildOptions(goBuilds, goTests), "vet": buildOptions(goBuilds, "c~"), "fmt": buildOptions("n? x? mod!"),
		}, places: true, split: "--args", after: map[string]buildOpts{"test": {}}, also: linksPlainly},
		"gofmt": one("l? w? d? s? e? r~"),
		"golangci-lint": {verbs: map[string]buildOpts{"run": buildOptions("c: v E~ D~ p~ j~ n config: no-config enable~ disable~ enable-only~ enable-all disable-all default! fast fast-only fix timeout~ " +
			"build-tags~ tests? new new-from-rev~ new-from-merge-base~ whole-files max-issues-per-linter~ max-same-issues~ allow-parallel-runners allow-serial-runners concurrency~ verbose color! " +
			"show-stats? issues-exit-code~ modules-download-mode! go~ uniq-by-line? presets~ out-format!")}},
		"tsc":    one("p: b noEmit project: build pretty? skipLibCheck? strict? incremental? listFiles noErrorTruncation force verbose diagnostics extendedDiagnostics"),
		"eslint": one("c: q f! o: fix fix-dry-run quiet config: ext~ max-warnings~ cache cache-location: format! output-file: no-error-on-unmatched-pattern report-unused-disable-directives no-color color ignore-pattern~ ignore-path: no-ignore"),
		"vitest": {verbs: map[string]buildOpts{"run": buildOptions(scriptOpts, "config: root/ dir: project% outputFile: globals environment! typecheck? changed? retry~ pool! hideSkippedTests")}},
		"jest": one(scriptOpts, "w~ o config: rootDir/ selectProjects% runTestsByPath findRelatedTests onlyChanged onlyFailures changedSince~ collectCoverage collectCoverageFrom~ coverageDirectory: "+
			"coverageReporters! no-cache clearCache expand json outputFile: listTests logHeapUsage"),
		"pytest": pytest,
		"ruff": {verbs: map[string]buildOpts{
			"check": buildOptions("q v s n w e o: quiet verbose silent fix no-fix unsafe-fixes diff select~ extend-select~ ignore~ extend-ignore~ fixable~ unfixable~ config: isolated output-format! output-file: exclude~ " +
				"extend-exclude~ line-length~ target-version~ statistics preview no-preview no-cache cache-dir: exit-zero exit-non-zero-on-fix force-exclude show-files per-file-ignores~"),
			"format": buildOptions("q v s n quiet verbose silent check diff config: isolated exclude~ line-length~ target-version~ preview no-preview no-cache cache-dir: force-exclude"),
		}},
		"mypy": one("v p% m% strict config-file: python-version~ platform~ ignore-missing-imports show-error-codes hide-error-codes show-error-context show-column-numbers no-error-summary pretty no-pretty " +
			"follow-imports~ explicit-package-bases namespace-packages no-incremental cache-dir: check-untyped-defs disallow-untyped-defs disallow-incomplete-defs warn-unused-ignores " +
			"warn-redundant-casts warn-return-any warn-unreachable no-implicit-optional strict-optional exclude~ enable-error-code~ disable-error-code~ package% module% verbose no-color-output"),
		"cargo": {globals: buildOptions("q v quiet verbose locked offline frozen color!"), verbs: map[string]buildOpts{
			"build": buildOptions(cargoBuilds), "check": buildOptions(cargoBuilds), "test": buildOptions(cargoBuilds, "no-run no-fail-fast doc"),
			"clippy": buildOptions(cargoBuilds, "fix allow-dirty allow-staged allow-no-vcs no-deps"),
			"fmt":    buildOptions("p% q v all check package% manifest-path: quiet verbose message-format!"),
		}, split: "--", after: map[string]buildOpts{"test": {}, "clippy": buildOptions("D~ W~ A~ F~ deny~ warn~ allow~ forbid~"), "fmt": buildOptions("l q v check files-with-diff quiet verbose")}, also: namesLint},
		"make": {verbs: map[string]buildOpts{"": buildOptions("C/ f: j? k i s n B r R t w directory/ file: makefile: jobs? keep-going silent quiet dry-run always-make no-print-directory print-directory output-sync?")},
			only: words("test check build lint fmt"), also: countsJobs},
	}
})

// scripts are the scripts of a package.json that are named after what is meant here, and
// packageOpts what may stand before one of them. Bun takes the first word without a dash for
// its verb, so its options have to have their value attached.
var (
	scripts     = words("test build lint check typecheck format")
	packageOpts = sync.OnceValue(func() map[string]buildOpts {
		return map[string]buildOpts{
			"npm":  buildOptions("s w@ silent if-present workspace@ workspaces prefix/"),
			"pnpm": buildOptions("r s F@ C/ w recursive silent filter@ dir/ workspace-root if-present parallel stream no-bail"),
			"yarn": buildOptions("s silent cwd/"),
			"bun":  buildOptions("silent filter$"),
		}
	})
	scriptArgs = sync.OnceValue(func() buildOpts { return buildOptions(scriptOpts) })
)

// buildWords are the words of a build that say more than what to do.
type buildWords struct {
	paths    []string // what may name a file, to be checked
	operands []string // those of paths that belong to no option
	dirs     []string // where the program goes first, also in paths
	names    []string // what names a part of the project by something else than its path
	targets  []string // the same for a program, a test or an example of a crate, as its path without the end
	imports  []string // the same for packages of Go
	patterns []string // what picks from all that is there
	near     []string // where else such names are looked for
}

func (w *buildWords) add(more buildWords) {
	w.paths, w.dirs, w.operands = append(w.paths, more.paths...), append(w.dirs, more.dirs...), append(w.operands, more.operands...)
	w.names, w.targets = append(w.names, more.names...), append(w.targets, more.targets...)
	w.imports, w.patterns, w.near = append(w.imports, more.imports...), append(w.patterns, more.patterns...), append(w.near, more.near...)
}

// manyShort matches short options in one word, and numberOf one with its number, as in "-j4".
var (
	manyShort = regexp.MustCompile(`^-[A-Za-z]{2,}$`)
	numberOf  = regexp.MustCompile(`^-[A-Za-z][0-9]+$`)
)

// read goes through args, or with verb only up to the first operand, and says how many words
// it has read. ok is false for an option that o does not have, or has in another form.
func (o buildOpts) read(args []string, verb bool, also func([]string) int) (w buildWords, n int, ok bool) {
	for n < len(args) {
		if also != nil {
			if more := also(args[n:]); more > 0 {
				n += more
				continue
			}
		}
		a := args[n]
		if strings.HasPrefix(a, "-") {
			more, ok := o.option(args[n:], &w)
			if n += more; !ok {
				return w, n, false
			}
			continue
		}
		if verb {
			return w, n, true
		}
		if strings.HasPrefix(a, "@") {
			return w, n, false // more options may stand in the file of that name
		}
		w.operands, w.paths, n = append(w.operands, a), append(w.paths, a), n+1
	}
	return w, n, true
}

// option reads the one at the start of args, adds its value to w, and says how many words it is.
func (o buildOpts) option(args []string, w *buildWords) (words int, ok bool) {
	if o.complete(args[0]) {
		if o[args[0]] == optSource && len(args) > 1 && !strings.HasPrefix(args[1], "-") {
			w.names = append(w.names, args[1]) // or an operand, which has to hold as well
		}
		return 1, true
	}
	name, value, attached := strings.Cut(args[0], "=")
	kind, known := o[name]
	words = 1
	if !attached && len(args) > 1 {
		value, words = args[1], 2
	}
	// Another program may take a word with a dash for an option, and one with "@" for a file of them.
	if !known || kind == optAlone || !attached && words == 1 || strings.HasPrefix(value, "-") || kind != optPackage && strings.HasPrefix(value, "@") {
		return words, false
	}
	if name == "--manifest-path" {
		w.near = append(w.near, filepath.Dir(value))
	}
	switch kind {
	case optPackage, optModule, optSource:
		w.names = append(w.names, value)
		if name == "--selectProjects" { // which takes all that follow
			after := args[words:]
			if end := slices.IndexFunc(after, func(a string) bool { return strings.HasPrefix(a, "-") }); end >= 0 {
				after = after[:end]
			}
			w.names = append(w.names, after...)
		}
	case optTarget:
		w.targets = append(w.targets, targetDirs[name]+value)
	case optImports:
		w.imports = append(w.imports, strings.Split(value, ",")...)
	case optText:
		if picksFiles[name] {
			w.patterns = append(w.patterns, partsOf(patternSigns.Replace(value))...)
		}
	}
	switch kind {
	case optPath, optMaybe, optPackage, optSource, optImports:
		w.paths = append(w.paths, value)
		return words, !strings.ContainsAny(value, "{}=\"'") // some take a piece of a config there
	case optDir:
		w.paths, w.dirs = append(w.paths, value), append(w.dirs, value)
	case optChoice:
		return words, !slices.ContainsFunc(strings.Split(value, ","), func(v string) bool { return !buildChoices[v] })
	}
	return words, true
}

var (
	// targetDirs are where a crate has its programs, tests and examples.
	targetDirs = map[string]string{"--bin": "src/bin/", "--test": "tests/", "--example": "examples/", "--bench": "benches/"}
	// picksFiles are the options whose pattern is held against the names of files.
	picksFiles = words("--testPathPattern --testPathPatterns --collectCoverageFrom -k")
)

// complete reports whether the option a needs no value, or has a number for it.
func (o buildOpts) complete(a string) bool {
	alone := func(name string) bool {
		kind, known := o[name]
		return known && (kind == optAlone || kind == optMaybe || kind == optSource)
	}
	return alone(a) || numberOf.MatchString(a) && (o[a[:2]] == optText || o[a[:2]] == optModule || o[a[:2]] == optMaybe && a[1] == 'j') ||
		manyShort.MatchString(a) && !strings.ContainsFunc(a[1:], func(r rune) bool { return !alone("-" + string(r)) })
}

// buildsProject reports whether argv, which auto mode is to run without a sandbox, does no
// more than build, test, check or format the project, and whether a word may name a path that
// an earlier command has moved.
func (e *evaluation) buildsProject(argv []string) (paths, ok bool) {
	if e.mode != ModeAuto || !e.unheld || e.forbids || e.nearAsk || len(argv) == 0 {
		return false, false
	}
	var w buildWords
	cmd, args := argv[0], argv[1:]
	if before, known := packageOpts()[cmd]; known {
		w, ok = runsScript(cmd, before, args)
	} else {
		if (cmd == "python" || cmd == "python3") && len(args) > 1 && args[0] == "-m" && pythonBuilds[args[1]] {
			cmd, args = args[1], args[2:]
		}
		if cmd == "go" || cmd == "gofmt" {
			args = doubleDashes(args)
		}
		w, ok = knownBuilds()[cmd].takes(args)
	}
	if !ok || len(w.dirs) > 1 || slices.ContainsFunc(w.paths, func(p string) bool { return e.leadsOut(p, w.dirs) }) || e.closes && !e.followsNames(cmd, w) {
		return false, false
	}
	// The shell makes names of a pattern where it is, and not where the program goes. Of those
	// that it makes only the first is the value of an option.
	if len(w.dirs) > 0 && slices.ContainsFunc(w.paths, func(p string) bool { return strings.ContainsAny(p, "*?") }) ||
		slices.ContainsFunc(e.patterns, func(p string) bool { return count(argv, p) != count(w.operands, p) }) {
		return false, false
	}
	// What a build has printed there may hold words of the command, in the place of its files.
	if e.wroteTmp && (slices.ContainsFunc(w.paths, e.paths.inTmpDir) || slices.ContainsFunc(e.paths.dirs, e.paths.inTmpDir)) {
		return false, false
	}
	return e.closes && len(w.names)+len(w.targets)+len(w.imports) > 0 || slices.ContainsFunc(w.paths, func(p string) bool { return p != "." && p != "./..." && !knownBuilds()[cmd].only[p] }), true
}

func count(words []string, word string) (n int) {
	for _, w := range words {
		if w == word {
			n++
		}
	}
	return n
}

var pythonBuilds = words("pytest mypy ruff")

var (
	// linkerFlags are what go build is usually told to have the linker do: a smaller file, and
	// the value of a variable. Others name a linker.
	linkerFlags = regexp.MustCompile(`^(?:(?:-s|-w|-X [\w./-]+=[\w./:+-]*)(?: |$))+$`)
	// reportOf says which results pytest sums up, and warningOf what it does with a warning of
	// Python itself: a name with a dot would be a module to load.
	reportOf  = regexp.MustCompile(`^-r[A-Za-z]+$`)
	warningOf = regexp.MustCompile(`^[a-z]+(?:::[A-Za-z]+)?$`)
	lintLevel = regexp.MustCompile(`^-[DWAF][a-z][a-z_:-]*$`)
)

func linksPlainly(args []string) int {
	name, value, attached := strings.Cut(args[0], "=")
	switch {
	case name != "--ldflags":
	case attached && linkerFlags.MatchString(value):
		return 1
	case !attached && len(args) > 1 && linkerFlags.MatchString(args[1]):
		return 2
	}
	return 0
}

func reportsPlainly(args []string) int {
	switch {
	case reportOf.MatchString(args[0]):
		return 1
	case len(args) > 1 && (args[0] == "-W" && warningOf.MatchString(args[1]) || args[0] == "-p" && strings.HasPrefix(args[1], "no:")): // which turns a plugin off
		return 2
	}
	return 0
}

func countsJobs(args []string) int {
	if len(args) > 1 && args[0] == "-j" && isDigits(args[1]) {
		return 2
	}
	return 0
}

func namesLint(args []string) int {
	if lintLevel.MatchString(args[0]) {
		return 1
	}
	return 0
}

// doubleDashes writes the long options of a go program with two dashes, as buildOptions has them.
func doubleDashes(args []string) []string {
	args = slices.Clone(args)
	for i, a := range args {
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if dashes := len(a) - len(strings.TrimLeft(a, "-")); dashes == 1 && len(name) > 1 && !strings.Contains(name, " ") {
			args[i] = "-" + a
		} else if dashes == 2 && len(name) == 1 {
			args[i] = a[1:]
		}
	}
	return args
}

// takes reports whether t is called as it is meant, and the words that say more.
func (t buildTool) takes(args []string) (w buildWords, ok bool) {
	verb := ""
	if _, plain := t.verbs[""]; !plain {
		before, n, ok := t.globals.read(args, true, nil)
		if !ok || n == len(args) {
			return w, false
		}
		w, verb, args = before, args[n], args[n+1:]
	}
	options, known := t.verbs[verb]
	if !known {
		return w, false
	}
	if i := slices.Index(args, t.split); t.split != "" && i >= 0 {
		after, given := t.after[verb]
		rest := buildWords{paths: args[i+1:]}
		switch {
		case len(after) > 0:
			rest, _, given = after.read(rest.paths, false, t.also)
		case t.places: // a test of go is in the directory of its package by then
			given = given && !slices.ContainsFunc(rest.paths, func(a string) bool {
				return strings.ContainsAny(a, "/~") || strings.HasPrefix(strings.TrimLeft(a, "-"), "test.")
			})
		}
		if w.add(rest); !given {
			return w, false
		}
		args = args[:i]
	}
	own, _, ok := options.read(args, false, t.also)
	w.add(own)
	return w, ok && (t.only == nil || len(own.operands) > 0 && !slices.ContainsFunc(own.operands, func(o string) bool { return !t.only[o] })) &&
		(!t.places || !slices.ContainsFunc(own.operands, func(o string) bool {
			return o != "." && !strings.HasPrefix(o, "./") && (!strings.HasSuffix(o, ".go") || strings.Contains(o, "/"))
		}))
}

// runsScript reports whether args have the package manager cmd run a script that is meant
// here, and the words that say more.
func runsScript(cmd string, before buildOpts, args []string) (w buildWords, ok bool) {
	run, all := false, args
	for {
		more, n, ok := before.read(args, true, nil)
		if w.add(more); !ok || n == len(args) {
			return w, false
		}
		if args = args[n:]; run || args[0] != "run" {
			break
		}
		run, args = true, args[1:]
	}
	script, args := args[0], args[1:]
	if script == "t" && cmd == "npm" && !run {
		script = "test"
	}
	if !scripts[script] || !run && script != "test" {
		return w, false
	}
	i := slices.Index(args, "--")
	if cmd == "npm" { // which keeps the options before "--" to itself
		own := args
		if args = nil; i >= 0 {
			own, args = own[:i], own[i+1:]
		}
		more, _, ok := before.read(own, false, nil)
		if w.add(more); !ok || script == "build" && len(more.operands) > 0 {
			return w, false
		}
	} else if i == 0 {
		args = args[1:]
	}
	more, _, ok := scriptArgs().read(args, false, nil)
	if w.add(more); len(more.paths) > 0 && slices.ContainsFunc(all, runsInOthers) {
		return w, false // they count from there
	}
	// A build may be told to publish what it has made, by a word that only the script knows.
	return w, ok && (script != "build" || len(args) == 0)
}

// runsInOthers reports whether option has a package manager run a script in other directories.
func runsInOthers(option string) bool {
	name, _, _ := strings.Cut(option, "=")
	return otherPackages[name]
}

var otherPackages = words("-w --workspace --workspaces -r --recursive -F --filter --parallel --stream --workspace-root")

// leadsOut reports whether word, or a part of it such as one of several paths, may name a
// place outside the workspace and $TMPDIR, or one that the user keeps closed. dirs is where
// the program goes before it looks. What begins with "/" counts as a path.
func (e *evaluation) leadsOut(word string, dirs []string) bool {
	if word == "" {
		return true // each program makes something else of it
	}
	return slices.ContainsFunc(append(partsOf(word), word), func(p string) bool {
		if p == "/dev/null" {
			return false
		}
		closed := func(p string) bool { return !e.paths.writable(p) || e.closedToRead(p) }
		return p[0] == '~' || strings.Contains(p, `\`) || closed(p) ||
			p[0] != '/' && slices.ContainsFunc(dirs, func(dir string) bool { return closed(dir + "/" + p) })
	})
}

func partsOf(word string) []string {
	return strings.FieldsFunc(word, func(r rune) bool { return strings.ContainsRune("=:,;\"'`{}[]()| \t", r) })
}

// closedToRead reports whether the user forbids to read p, or what a link there leads to.
func (e *evaluation) closedToRead(p string) bool {
	return e.guardsReads() && !e.paths.everywhere(p, func(q string) bool { return e.readDenial(q) == "" && e.readDenial(e.paths.landsAt(q)) == "" })
}

// followsNames reports whether what w names by something else than its path may be read, for a
// user who keeps a part of the project closed. What kode does not find is left to the second model
// when the closed part holds code, which the name may stand for. That says nothing of a build that
// names nothing: it reads the whole project, as the user has decided, and a pattern only picks
// from that.
func (e *evaluation) followsNames(cmd string, w buildWords) bool {
	from := slices.Concat([]string{"."}, w.dirs, w.near)
	all := 0
	for _, list := range []*[]string{&w.names, &w.targets, &w.imports, &w.patterns} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
		all += len(*list)
		if all > maxNames || slices.ContainsFunc(*list, func(p string) bool { return len(p) > maxNames }) {
			return false // each is looked up
		}
	}
	for _, name := range w.names {
		if name == "*" { // all of them
			continue
		}
		forms := []string{name}
		if dottedName.Get().MatchString(name) {
			slashed := strings.ReplaceAll(name, ".", "/")
			forms = append(forms, slashed, slashed+".py", slashed+".pyi", slashed+"/__init__.py")
		}
		if e.closesEnding(name) || e.closesNamed(name) || !e.opens(in(from, forms...)) {
			return false
		}
	}
	for _, t := range w.targets {
		if e.closesTarget(t) || e.closesNamed(path.Base(t)) || !e.opens(in(from, t+".rs", t+"/main.rs")) {
			return false
		}
	}
	if slices.ContainsFunc(w.imports, func(name string) bool { return !e.followsImport(name, from) }) {
		return false
	}
	if (cmd == "go" || cmd == "golangci-lint") && slices.ContainsFunc(w.operands, func(o string) bool { return strings.Contains(strings.TrimSuffix(o, "/..."), "...") }) {
		return false // "./sec..." is any package that begins so
	}
	return !slices.ContainsFunc(w.patterns, func(part string) bool {
		part = strings.TrimPrefix(strings.TrimPrefix(part, "./"), "**/")
		slashed := strings.ReplaceAll(part, ".", "/")
		return part != "" && (slices.ContainsFunc(in(from, part, slashed, slashed+".py"), e.closedToRead) || codeFile.Get().MatchString(part) && e.closesEnding(part))
	})
}

// maxNames bounds how many names of a command are looked up, and how long one is.
const maxNames = 200

// patternSigns are the signs of a pattern around a name that is meant as it is.
var patternSigns = strings.NewReplacer(".*", " ", "<rootDir>/", "", "^", "", "$", "", `\`, "")

// in is each of names as seen from each of dirs.
func in(dirs []string, names ...string) (paths []string) {
	for _, dir := range dirs {
		for _, name := range names {
			paths = append(paths, dir+"/"+name)
		}
	}
	return paths
}

// opens reports whether none of paths, which are what one name may stand for, is closed, and one
// of them is there. Without that the name is fine when nothing that is closed can have one.
func (e *evaluation) opens(paths []string) bool {
	if slices.ContainsFunc(paths, func(p string) bool { return !e.paths.writable(p) || e.closedToRead(p) }) {
		return false
	}
	return slices.ContainsFunc(paths, func(p string) bool { return e.paths.there(p, false) }) || !e.closesCode()
}

var allPackages = words("all std ...") // which name none

// followsImport does the same for packages of Go: a directory, or an import path below the module
// that the program is in.
func (e *evaluation) followsImport(name string, from []string) bool {
	if allPackages[name] {
		return true
	}
	name = strings.TrimSuffix(name, "/...")
	if strings.Contains(name, "...") {
		return !e.closesCode()
	}
	if first, _, _ := strings.Cut(name, "/"); first == "." {
		return e.opens(in(from, name))
	}
	var paths []string
	for _, dir := range from {
		for _, at := range e.paths.from(dir) {
			p, known := importedFrom(e.paths.landsAt(at), name)
			if !known {
				return false
			}
			if p != "" {
				paths = append(paths, p)
			}
		}
	}
	return e.opens(paths)
}

// importedFrom is the directory of the package name of the module that dir is in, "" when the
// module has none of that name. known is false where a go.mod or a go.work may lead somewhere else.
func importedFrom(dir, name string) (place string, known bool) {
	for module := false; ; dir = filepath.Dir(dir) {
		if raw, err := config.ReadRegularFileMax(filepath.Join(dir, "go.mod"), maxGoFile); err == nil && !module {
			module = true
			text := goComment.Get().ReplaceAllString(string(raw), "")
			m := goModule.Get().FindStringSubmatch(text)
			if m == nil || strings.ContainsAny(text, "\"`") {
				return "", false
			}
			for _, other := range goReplaced.Get().FindAllStringSubmatch(text, -1) {
				if _, taken := belowImport(name, other[1]); taken {
					return "", false
				}
			}
			if below, ok := belowImport(name, m[1]); ok {
				place = filepath.Join(dir, below)
			}
		}
		if _, err := os.Lstat(filepath.Join(dir, "go.work")); err == nil {
			return "", false
		}
		if dir == filepath.Dir(dir) {
			return place, true
		}
	}
}

// belowImport is what stands in the import path name after that of module.
func belowImport(name, module string) (rest string, ok bool) {
	all, first := strings.Split(name, "/"), strings.Split(module, "/")
	if len(all) < len(first) || !slices.Equal(all[:len(first)], first) {
		return "", false
	}
	return strings.Join(all[len(first):], "/"), true
}

// closedHere lists what the user keeps closed in the workspace and that a module, a crate or a
// package may be called after, as it is on the disk: a directory, or a file of code. No name
// means a .env file. all is false when that is not known.
func (e *evaluation) closedHere() (places []string, all bool) {
	if e.code == nil {
		found, err := e.deniedPlaces()
		kept := slices.DeleteFunc(found, func(p string) bool {
			info, err := os.Stat(p)
			return err != nil || !info.IsDir() && !codeFile.Get().MatchString(p) || !e.paths.writable(p) || madeByTools.Get().MatchString(p)
		})
		names, readAll := manifestNames(kept)
		e.code = &closedCode{places: kept, names: names, all: readAll && (found != nil || err == nil) && len(found) <= maxDeniedPlaces}
	}
	return e.code.places, e.code.all
}

type closedCode struct {
	places []string
	names  map[string]bool // what the manifests in places call their packages and programs
	all    bool
}

// maxManifestFiles is how many files of closed places are looked through for manifests.
const maxManifestFiles = 20_000

// manifestNames are the names that the manifests in places give to packages, crates and
// programs, and now and then the name of something else in them. all is false when some of them
// could not be read.
func manifestNames(places []string) (names map[string]bool, all bool) {
	names, all = map[string]bool{}, true
	files := 0
	for _, place := range places {
		_ = filepath.WalkDir(place, func(p string, d fs.DirEntry, err error) error {
			if files++; files > maxManifestFiles {
				all = false
				return fs.SkipAll
			}
			switch {
			case err != nil:
				return fs.SkipDir // where nobody may look no build gets to either
			case d.IsDir() && (d.Name() == ".git" || madeByTools.Get().MatchString(p)):
				return fs.SkipDir
			case !manifestFile.Get().MatchString(p):
				return nil
			}
			raw, err := config.ReadRegularFileMax(p, maxGoFile)
			all = all && err == nil
			for _, m := range manifestName.Get().FindAllSubmatch(raw, -1) {
				names[string(m[1])] = true
			}
			return nil
		})
	}
	return names, all
}

func (e *evaluation) closesCode() bool {
	places, all := e.closedHere()
	return !all || len(places) > 0
}

// closesNamed reports whether a package, a crate or a program in a closed place is called name.
// It may have the name of a directory that is open, so that one being there says nothing.
func (e *evaluation) closesNamed(name string) bool {
	_, all := e.closedHere()
	return !all || e.code.names[name]
}

// closesEnding reports whether a closed place has one of ends for its last parts.
func (e *evaluation) closesEnding(ends ...string) bool {
	places, all := e.closedHere()
	return !all || slices.ContainsFunc(places, func(p string) bool {
		return slices.ContainsFunc(ends, func(end string) bool { return strings.HasSuffix(p, "/"+end) })
	})
}

// closesTarget reports whether the target t of any crate of the workspace is closed, by itself or
// with its directory.
func (e *evaluation) closesTarget(t string) bool {
	places, _ := e.closedHere()
	dir, name := filepath.Split(t)
	return e.closesEnding(t+".rs", t+"/main.rs") || slices.ContainsFunc(places, func(p string) bool {
		return strings.HasSuffix(p+"/", "/"+dir) && (pathExists(p+"/"+name+".rs") || pathExists(p+"/"+name+"/main.rs"))
	})
}

var (
	codeFile     = textutil.Lazily(`(?i)\.(?:go|rs|py[ix]?|[cm]?[jt]sx?|vue|svelte)$|(?:^|/)(?:package\.json|cargo\.toml)$`)
	manifestFile = textutil.Lazily(`(?i)(?:^|/)(?:package\.json|cargo\.toml|(?:jest|vite|vitest)\.config\.[cm]?[jt]s)$`)
	// manifestName matches the name of a package, of a crate or one of its programs, or of what
	// jest and vitest call a project.
	manifestName = textutil.Lazily(`\b(?:name|displayName)["']?\s*[=:]\s*["']([^"'\n]+)["']`)
	// madeByTools matches where no module, crate or package of the project itself is.
	madeByTools = textutil.Lazily(`/(?:node_modules|\.venv|dist|target)(?:/|$)`)
	dottedName  = textutil.Lazily(`^\w+(?:\.\w+)*$`) // a module of Python
	goModule    = textutil.Lazily(`(?m)^module\s+(\S+)\s*$`)
	goReplaced  = textutil.Lazily(`(?m)^\s*(?:replace\s+)?(\S+)(?:\s+v\S+)?\s+=>`)
)

// buildSettings are the variables that may be set for a build, with the values where not any
// plain one will do: none of them names a program, a file or an address.
var (
	buildSettings = words("CGO_ENABLED CI GOOS GOARCH GOARM GOAMD64 GOMAXPROCS GOGC GOMEMLIMIT GOEXPERIMENT GOTRACEBACK " +
		"NODE_ENV FORCE_COLOR NO_COLOR CLICOLOR CLICOLOR_FORCE TERM COLUMNS LANG LC_ALL TZ GOWORK=off GOTOOLCHAIN=local " +
		"PYTHONUNBUFFERED PYTHONDONTWRITEBYTECODE PYTHONHASHSEED RUST_BACKTRACE RUST_TEST_THREADS CARGO_TERM_COLOR CARGO_INCREMENTAL")
	plainSetting = regexp.MustCompile(`^[A-Za-z0-9_.+-]*$`)
)

func isBuildSetting(name, value string) bool {
	return buildSettings[name+"="+value] || buildSettings[name] && plainSetting.MatchString(value)
}

// setsMore reports whether a sets anything but a setting for builds.
func setsMore(a *syntax.Assign) bool {
	if a.Append || a.Naked || a.Index != nil || a.Array != nil || a.Name == nil {
		return true
	}
	value, ok := "", true
	if a.Value != nil {
		value, ok = safeArgvWord(a.Value)
	}
	return !ok || !isBuildSetting(a.Name.Value, value)
}

// buildArgv is the argv of a build of the project with the directory in the place of $TMPDIR,
// also where that is the value of an option, and without the settings of env. ok is false for
// every other command, and for one that sets more. listed says that the shell has to list files.
func (e *evaluation) buildArgv(call *syntax.CallExpr) (argv []string, listed, ok bool) {
	if e.mode != ModeAuto || !e.unheld || len(call.Args) == 0 || slices.ContainsFunc(call.Assigns, setsMore) {
		return nil, false, false
	}
	e.patterns = nil
	for i, w := range call.Args {
		text, ok := safeArgvWord(w)
		if !ok && i > 0 {
			text, ok = e.tmpValue(w)
		}
		if !ok && i > 0 && e.namesOwnFiles(w.Lit()) {
			text, ok, listed = w.Lit(), true, true
			e.patterns = append(e.patterns, text)
		}
		if !ok {
			return nil, false, false
		}
		argv = append(argv, text)
	}
	for argv[0] == "env" && len(argv) > 2 {
		name, value, sets := strings.Cut(argv[1], "=")
		if !sets || !isBuildSetting(name, value) {
			return nil, false, false
		}
		if argv = slices.Delete(argv, 1, 2); !strings.Contains(argv[1], "=") {
			argv = argv[1:]
		}
	}
	inner, _, why := unwrapStrict(argv)
	if why != "" {
		return nil, false, false
	}
	_, ok = e.buildsProject(inner)
	return argv, listed, ok
}

// tmpValue is w with the directory in the place of $TMPDIR, by itself or behind "--option=".
func (e *evaluation) tmpValue(w *syntax.Word) (text string, ok bool) {
	option, value := "", *w
	if lit, isLit := w.Parts[0].(*syntax.Lit); isLit && len(w.Parts) > 1 && optionBefore.MatchString(lit.Value) {
		option, value.Parts = lit.Value, w.Parts[1:]
	}
	dir, ok := e.paths.tmpPath(&value)
	return option + dir, ok
}

var optionBefore = regexp.MustCompile(`^--?[A-Za-z][A-Za-z-]*=$`)

// namesOwnFiles reports whether pattern, such as tests/test_*.py, matches only files of the
// workspace, and none that a program would take for an option.
func (e *evaluation) namesOwnFiles(pattern string) bool {
	if pattern == "" || strings.ContainsRune("*?", rune(pattern[0])) || !namesFiles.MatchString(pattern) || !e.allMatchesReadable(pattern) {
		return false
	}
	names, ok := e.paths.list(pattern)
	return ok && !slices.ContainsFunc(names, func(n string) bool { return !e.paths.writable(n) })
}

// writesToTmp reports whether st is a build of the project that only writes what it prints to
// a file in $TMPDIR, besides what safeRedirs lets pass.
func (e *evaluation) writesToTmp(st *syntax.Stmt) bool {
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok {
		return false
	}
	if _, _, ok := e.buildArgv(call); !ok {
		return false
	}
	rest := *st
	rest.Redirs = slices.DeleteFunc(slices.Clone(st.Redirs), func(r *syntax.Redirect) bool {
		switch r.Op {
		case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll:
			return e.ownTmp(r.Word)
		}
		return false
	})
	return safeRedirs(&rest)
}

// ownTmp reports whether w names a place in $TMPDIR that no link leads out of.
func (e *evaluation) ownTmp(w *syntax.Word) bool {
	path, ok := e.paths.tmpPath(w)
	return ok && !e.leadsOut(path, nil)
}

// judgeBuild judges a build of the project and what is written around one: the settings that
// are exported for it, "set -o pipefail", what it printed that goes to a file in $TMPDIR by
// tee, and an echo of how it ended. ok is false for any other command.
func (e *evaluation) judgeBuild(call *syntax.CallExpr) (v leafVerdict, ok bool) {
	if e.asked != "" || e.nearAsk {
		return v, false // a rule of the user is meant, or nearly
	}
	argv, listed, ok := e.buildArgv(call)
	if ok {
		v = e.judge(argv)
		v.direct = nil // the shell knows the settings and where $TMPDIR is
		v.listed = v.listed || listed
		return v, true
	}
	if e.mode != ModeAuto || !e.unheld || e.forbids || len(call.Assigns) > 0 || len(call.Args) < 2 {
		return v, false
	}
	args := call.Args[1:]
	switch call.Args[0].Lit() {
	case "set":
		ok = !slices.ContainsFunc(args, func(w *syntax.Word) bool { return !strictShell[w.Lit()] })
	case "tee":
		if args[0].Lit() == "-a" {
			args = args[1:]
		}
		ok = e.printed[call] && len(args) > 0 && !slices.ContainsFunc(args, func(w *syntax.Word) bool { return !e.ownTmp(w) })
		e.wroteTmp = e.wroteTmp || ok
		v.usedPaths = true
	case "echo":
		ok = !slices.ContainsFunc(args, func(w *syntax.Word) bool { _, ok := safeArgvWord(withExitCode(w)); return !ok })
	}
	v.allow = ok
	return v, ok
}

// exportsForBuild reports whether d is an export of settings for builds and nothing more.
func (e *evaluation) exportsForBuild(d *syntax.DeclClause) bool {
	return e.mode == ModeAuto && e.unheld && e.asked == "" && !e.nearAsk && d.Variant != nil && d.Variant.Value == "export" && len(d.Args) > 0 && !slices.ContainsFunc(d.Args, setsMore)
}

// findPrinted notes the calls that get what a build of the project prints.
func (e *evaluation) findPrinted(prog *syntax.File) {
	if e.mode != ModeAuto || !e.unheld {
		return
	}
	e.printed = map[*syntax.CallExpr]bool{}
	syntax.Walk(prog, func(node syntax.Node) bool {
		if pipe, ok := node.(*syntax.BinaryCmd); ok && (pipe.Op == syntax.Pipe || pipe.Op == syntax.PipeAll) {
			from, isCall := pipe.X.Cmd.(*syntax.CallExpr)
			to, _ := pipe.Y.Cmd.(*syntax.CallExpr)
			if isCall && to != nil {
				_, _, e.printed[to] = e.buildArgv(from)
			}
		}
		return true
	})
}

var strictShell = words("-e -u -o -eu -eo -uo -euo pipefail")

// withExitCode is w with a number in the place of $? and ${PIPESTATUS[0]}.
func withExitCode(w *syntax.Word) *syntax.Word {
	plain := func(parts []syntax.WordPart) []syntax.WordPart {
		parts = slices.Clone(parts)
		for i, p := range parts {
			v, ok := p.(*syntax.ParamExp)
			if !ok || v.Param == nil {
				continue
			}
			bare := *v
			if bare.Index = nil; !isPlain(&bare) {
				continue
			}
			index, isWord := v.Index.(*syntax.Word)
			if i+1 < len(parts) {
				// zsh calculates what stands in brackets, and in what changes a value as in ":F:x:h".
				if next, isLit := parts[i+1].(*syntax.Lit); !isLit || next.Value[0] == '[' || next.Value[0] == ':' && !strings.HasPrefix(next.Value, ": ") {
					continue
				}
			}
			if v.Param.Value == "?" && v.Index == nil || strings.EqualFold(v.Param.Value, "PIPESTATUS") && isWord && isDigits(index.Lit()) {
				parts[i] = &syntax.Lit{Value: "0"}
			}
		}
		return parts
	}
	out := &syntax.Word{Parts: plain(w.Parts)}
	for i, p := range out.Parts {
		if q, ok := p.(*syntax.DblQuoted); ok {
			out.Parts[i] = &syntax.DblQuoted{Dollar: q.Dollar, Parts: plain(q.Parts)}
		}
	}
	return out
}
