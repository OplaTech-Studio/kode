package agent

import (
	"cmp"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// evaluation is one EvaluateShell call: a snapshot of the policy plus a path
// checker.
type evaluation struct {
	// held says that the sandbox will hold the command, unheld that the user has turned it
	// off, elsewhere that an earlier part of the command went to another directory, and
	// strayGit that the worktree is no repository.
	held, unheld, elsewhere, strayGit bool
	// texts are the variables that the command sets to something else than numbers.
	texts map[string]bool
	// ps has what the command may set that changes what ps shows, psSets says that ps stands beside
	// that, and psAsks that it stands beside what may set it, in a form for which it matters.
	ps             psSettings
	psSets, psAsks bool
	// goSet says that the command may change by what go finds its modules.
	goSet bool
	mode  Mode
	deny  [][]string
	ask   [][]string
	allow [][]string
	paths *pathChecker

	denyPaths  []string
	forbids    bool                     // the bounds of the agent forbid paths
	readDenial func(path string) string // why reading path is blocked, or ""
	// moved is set once the deny scan is past a cd.
	moved bool
	// created is set once a scan is past a command that may create files, or
	// from the start when source order says nothing (see reorders).
	created bool
	shell   string // what runs the command
	// separators split a value that the program being reviewed uses unquoted,
	// "" when it uses none.
	separators string
	userNamed  func(path string) bool
	closed     func() []string // the places that the read rules name
	// closes says that there are such rules, and deniedPlaces lists what they name on the disk.
	// code is what closedHere has found there.
	closes       bool
	deniedPlaces func() ([]string, error)
	code         *closedCode
	// refuse is set with a review reason that the model can avoid by itself:
	// a place that the user has not named, or with rewrite a command that kode
	// cannot check as it is written.
	refuse, rewrite bool
	readDir         string
	// shown are the statements whose output nothing but the model gets, and shows
	// is set while the script of such a one is reviewed.
	shown map[*syntax.Stmt]bool
	shows bool
	// copied are the words of writing commands that they only read, see leavesAlone.
	copied map[*syntax.Word]bool
	// asked is why the command asks when an ask rule matches one of its calls,
	// wherever it stands.
	asked string
	// nearAsk is set when one of its calls nearly matches an ask rule.
	nearAsk bool
	printed map[*syntax.CallExpr]bool // see findPrinted
	// patterns are those that the shell completes in the build that is looked at, and wroteTmp
	// says that a build before it has printed into $TMPDIR.
	patterns []string
	wroteTmp bool
	// unseen is set once deny_paths would have a person look at what auto mode
	// otherwise leaves to the sandbox.
	unseen bool
}

// leafVerdict is the decision for one simple command of a chain.
type leafVerdict struct {
	allow     bool
	reason    string
	persist   string // [p] candidate when asking
	unsafe    bool   // hides [p] for the whole command
	network   bool
	direct    []string // argv to exec without a shell when allowed
	mutates   bool     // may create, move or link paths
	usedPaths bool     // approval relied on path checks
	makes     bool     // may add a name to a directory
	listed    bool     // approval relied on what a pattern matches now
	// review marks what auto mode still asks about even inside the sandbox:
	// network use, ask rules, risky options and privilege wrappers.
	review bool
}

func unsafeVerdict(reason string) leafVerdict {
	return leafVerdict{reason: reason, unsafe: true}
}

// EvaluateShell parses cmd with mvdan.cc/sh/v3/syntax, enforces deny rules on
// every call in the AST, splits compound commands and judges each simple
// command against the ask and allow rules and the built-in allowlists.
func (a *Authorizer) EvaluateShell(cmd string) (decided ShellPlan) {
	defer a.keepInBounds(&decided)
	return a.evaluate(cmd, func(*evaluation) { /* as the session has it */ })
}

// evaluate is EvaluateShell under a policy that adjust changes for this one command.
func (a *Authorizer) evaluate(cmd string, adjust func(*evaluation)) ShellPlan {
	if a.readOnly {
		return ShellPlan{Decision: DecisionDeny, Reason: "shell execution is disabled for read-only sub-agent"}
	}
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return ShellPlan{Decision: DecisionDeny, Reason: "shell command is empty"}
	}
	prog, err := parseCommand(a.shell, trimmed)
	if err != nil {
		if a.Mode() == ModeAuto { // a second model could say yes to what no rule was held against
			return ShellPlan{Decision: DecisionDeny, Reason: "kode cannot read the syntax of this command" + writeItPlainly}
		}
		return ShellPlan{Decision: DecisionAsk, Reason: "shell syntax requires manual review"}
	}
	e := a.newEvaluation(prog)
	adjust(e)
	deniedReason, nearDeny := e.scanRules(prog)
	if deniedReason == "" && a.ownWorktree && changesStash(prog, 0) {
		deniedReason = stashIsShared
	}
	if deniedReason != "" {
		return ShellPlan{Decision: DecisionDeny, Reason: deniedReason}
	}
	var looks []GitLook
	gitAlone := false
	if e.guardsReads() {
		looks, gitAlone = e.gitLooks(prog, []string{a.worktreeRoot}, 0)
	}
	if e.mode == ModeBypass {
		plan := e.unasked(prog, nearDeny, a.userHome)
		plan.GitLooks = looks
		return plan
	}
	e.findPrinted(prog)
	if len(prog.Stmts) == 0 {
		return ShellPlan{Decision: DecisionAsk, Reason: "empty statement list requires manual review"}
	}
	leaves, complexControl := splitLeaves(prog) // none for "! a | b", which is judged as a whole
	verdict := newShellVerdict(complexControl)
	verdict.judgeLeaves(e, leaves)
	plan := verdict.settle(e, prog, nearDeny)
	if e.mode == ModeAuto && e.held && plan.Decision == DecisionAsk && unreadable[plan.Reason] {
		return ShellPlan{Decision: DecisionDeny, Reason: plan.Reason + writeItPlainly}
	}
	alone := e.mode == ModeAuto || plan.Decision == DecisionAllow // no person decides about it
	plan.HideDenied = alone && e.held && e.guardsReads()
	plan.Unseen = plan.HideDenied && e.unseen
	plan.GitLooks, plan.GitAlone = looks, gitAlone
	if strings.Contains(plan.Reason, homeProgramSuffix) {
		plan.Programs = e.paths.changes
	}
	return plan
}

// newEvaluation snapshots the policy of one EvaluateShell call: the session
// rules, what the user said and the bounds, plus the path checker that follows
// the paths and cd of prog.
func (a *Authorizer) newEvaluation(prog *syntax.File) *evaluation {
	off := a.SandboxOff()
	a.session.mu.RLock()
	e := &evaluation{shown: map[*syntax.Stmt]bool{}, copied: map[*syntax.Word]bool{}, mode: a.modeLocked(), deny: a.session.denyRules, ask: a.session.askRules, allow: a.session.allowRules, denyPaths: a.session.denyPaths, forbids: len(a.bounds.Forbidden) > 0, shell: a.shell}
	said := a.session.said
	a.session.mu.RUnlock()
	if len(a.extraDeny) > 0 {
		e.deny = slices.Concat(e.deny, a.extraDeny)
	}
	reader := a.InSkillDirs(a.allSkillDirs()...)
	e.readDenial = func(p string) string {
		return cmp.Or(reader.forbidden(p), reader.readDenial(p, e.denyPaths, e.deny))
	}
	e.closed = a.closedPlaces
	e.closes = len(a.readRules()) > 0 || e.readDenial("x") != "" // some rules are for other things than files
	e.deniedPlaces = func() ([]string, error) { return a.deniedPlaces(func() error { return nil }) }
	e.userNamed = func(p string) bool { return userNamed(said, p, a.userHome) }
	e.held, e.unheld, e.strayGit = a.hasSandbox && !off, off, off && !a.hasRepo()
	e.paths = newPathChecker(a)
	e.paths.follow(prog, 0)
	e.texts = textVars(prog)
	e.ps.find(prog)
	if e.paths != nil {
		e.paths.trace(prog, e.paths.worktree)
	}
	e.goSet = setsGo(prog, 0)
	return e
}

// splitLeaves collects the simple commands of prog in order, and reports
// whether some statement of it is not one of them.
func splitLeaves(prog *syntax.File) (leaves []*syntax.Stmt, complexControl bool) {
	for _, st := range prog.Stmts {
		if !flattenStmt(st, &leaves) {
			complexControl = true
		}
	}
	return leaves, complexControl
}

// shellVerdict is what the leaves of a whole command come to: whether they all
// allow it, what still asks, and what running it needs.
type shellVerdict struct {
	allAllowed bool // no leaf asked
	compound   bool // the command is more than plain simple commands
	anyUnsafe  bool // a leaf hides [p] for the whole command
	reasons    []string
	persist    []string // [p] candidates of the leaves that asked
	direct     []string // argv to exec without a shell, when the command is one leaf
	mutated    bool     // a leaf can create, move or link paths
	made       bool     // a leaf can add names, which a later pattern then matches too
	network    bool     // a leaf needs the network
	review     bool     // auto mode asks about something the sandbox would contain
	readDir    string   // directory auto mode may offer to add for reading
}

// newShellVerdict starts the tally of one whole command; a command that is
// more than plain simple commands asks as a block whatever its leaves allow.
func newShellVerdict(compound bool) *shellVerdict {
	v := &shellVerdict{allAllowed: !compound, anyUnsafe: compound, compound: compound}
	if compound {
		v.reasons = append(v.reasons, compoundBlockReason)
	}
	return v
}

// judgeLeaves judges every leaf of the command and folds its verdict in.
func (v *shellVerdict) judgeLeaves(e *evaluation, leaves []*syntax.Stmt) {
	for _, leaf := range leaves {
		v.add(e.judgeStmt(leaf))
	}
	if len(leaves) != 1 || v.compound {
		v.direct = nil // a chain needs the shell to keep its shape
	}
}

// add folds the verdict of one leaf into what the command allows so far.
func (v *shellVerdict) add(leaf leafVerdict) {
	if leaf.allow && (v.mutated && leaf.usedPaths || v.made && leaf.listed) {
		leaf = unsafeVerdict("an earlier command can create or move paths, so later path checks cannot be trusted")
	}
	v.mutated = v.mutated || leaf.mutates
	v.made = v.made || leaf.makes || leaf.mutates
	v.network = v.network || leaf.network
	v.review = v.review || leaf.review || leaf.network
	if leaf.allow {
		v.direct = leaf.direct
		return
	}
	v.allAllowed = false
	v.anyUnsafe = v.anyUnsafe || leaf.unsafe
	v.reasons = append(v.reasons, leaf.reason)
	if !leaf.unsafe {
		addPersistCandidate(&v.persist, leaf.persist)
	}
}

// settle turns the tally into the plan for the whole command.
func (v *shellVerdict) settle(e *evaluation, prog *syntax.File, nearDeny string) ShellPlan {
	if e.mode == ModeAuto && e.held && len(e.denyPaths) > 0 {
		// The sandbox can hide the files that deny_paths names, so it need not
		// be seen what the command reads.
		if pathsUnclear[nearDeny] {
			nearDeny, e.unseen = "", true
		}
		e.unseen = e.unseen || v.review // no autoPlan looks at the rest of the command
	}
	// Auto mode lets the sandbox contain whatever the allowlists cannot
	// prove safe: unknown programs, interpreters, pipes and redirections run
	// with writes confined to the worktree and no network. What the sandbox
	// does not stop (processes left running, code the rules cannot see) still
	// asks, and approving it once is not offered as a [p] prefix. So does a
	// path outside the worktree that the user named; one that only the model
	// thought of is refused with the reason.
	if !v.allAllowed && e.mode == ModeAuto && e.held && !v.review {
		plan, why, dir, network := e.autoPlan(prog, nearDeny, v.direct)
		if plan != nil {
			return *plan
		}
		v.readDir = dir
		v.reasons = append([]string{why}, v.reasons...)
		v.anyUnsafe = true
		v.network = v.network || network
	}
	if !v.allAllowed && (e.mode != ModeAuto || e.unheld || e.ps.named) {
		if why, _ := e.review(prog, 0); saysWhere(why) && e.mode != ModeAuto || e.psSets {
			v.reasons = append([]string{why}, v.reasons...) // the place or the danger says more than the form of the command
		}
	}
	// Checked after the review, which finds the network need that an approval
	// of the whole command has to carry.
	if nearDeny != "" {
		return ShellPlan{Decision: DecisionAsk, Reason: nearDeny, NeedsNetwork: v.network}
	}
	if v.allAllowed {
		if !e.held && !e.unheld {
			return ShellPlan{Decision: DecisionAsk, Reason: "no OS sandbox available: every command needs approval"}
		}
		return ShellPlan{Decision: DecisionAllow, DirectArgv: v.direct}
	}
	return ShellPlan{
		Decision:         DecisionAsk,
		Reason:           cmp.Or(e.asked, v.reasons[0]), // auto mode has another model decide, but not about a rule
		PersistPrefixes:  v.persist,
		CanPersistPrefix: !v.anyUnsafe && len(v.persist) > 0 && len(v.persist) <= maxPersistableSubcommands,
		AllowReadDir:     v.readDir,
		NeedsNetwork:     v.network,
	}
}

// safeRedirs reports whether every redirection only duplicates or closes a
// standard descriptor, or discards output to /dev/null: the forms models
// naturally append to verification commands ("go test ./... 2>&1 | tail").
// Anything naming a real file still asks.
func safeRedirs(st *syntax.Stmt) bool {
	for _, r := range st.Redirs {
		if r.Word == nil {
			return false
		}
		word, ok := extractSafeArgv([]*syntax.Word{r.Word})
		if !ok || len(word) != 1 {
			return false
		}
		switch r.Op {
		case syntax.DplOut, syntax.DplIn:
			// 2>&1, >&2, 2>&- and friends; a word naming a file is the
			// deprecated >&file form and still asks.
			if word[0] != "0" && word[0] != "1" && word[0] != "2" && word[0] != "-" {
				return false
			}
		case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.RdrIn:
			if word[0] != "/dev/null" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (e *evaluation) judgeStmt(st *syntax.Stmt) (v leafVerdict) {
	if st.Background || st.Negated || st.Coprocess || !safeRedirs(st) && !e.writesToTmp(st) {
		return unsafeVerdict("redirection or background operator requires approval")
	}
	switch c := st.Cmd.(type) {
	case *syntax.TimeClause:
		if c.Stmt == nil || c.PosixFormat {
			return unsafeVerdict(compoundBlockReason)
		}
		v = e.judgeStmt(c.Stmt)
		v.direct = nil
		return v
	case *syntax.CallExpr:
		if v, ok := e.judgeBuild(c); ok {
			if !safeRedirs(st) {
				v.usedPaths, e.wroteTmp = true, true
			}
			return v
		}
		if len(c.Assigns) > 0 || len(c.Args) == 0 {
			return unsafeVerdict("inline environment assignment requires approval")
		}
		argv, ok := extractSafeArgv(c.Args)
		if inTmp, named := e.paths.tmpArgv(c.Args); !ok && named {
			argv, ok = inTmp, true
			defer func() { v.direct = nil }() // the shell knows where that is
		}
		if !ok {
			argv, ok = e.readsMatches(c.Args)
			defer func() { v.direct, v.listed = nil, true }() // the shell has to list the files
		}
		if !ok || len(argv) == 0 {
			return unsafeVerdict(unknownBefore(c.Args))
		}
		v = e.judge(argv)
		if len(st.Redirs) > 0 {
			v.direct = nil // direct exec would silently drop the redirection
		}
		return v
	case *syntax.DeclClause:
		if e.exportsForBuild(c) && len(st.Redirs) == 0 {
			return leafVerdict{allow: true}
		}
	}
	return unsafeVerdict(compoundBlockReason)
}

// unknownBefore is why a command asks that has a word which only the shell completes.
func unknownBefore(args []*syntax.Word) string {
	var word strings.Builder
	for _, w := range args {
		if _, ok := safeArgvWord(w); !ok && syntax.NewPrinter().Print(&word, w) == nil {
			break
		}
	}
	return "kode cannot know beforehand what the shell makes of " + textutil.TruncateUTF8(word.String(), 60)
}

// NotAllowedYet ends the reason of a command about which there is nothing more to say.
const NotAllowedYet = ", and it is not allowed yet"

// notUnasked is why a command asks that no rule and no list allows. It names no rule, as
// auto mode leaves what a rule says to the user.
func notUnasked(name string) string {
	if deleters[normCmd(name)] {
		return fmt.Sprintf("%q deletes"+NotAllowedYet, name)
	}
	return fmt.Sprintf("%q may change something"+NotAllowedYet, name)
}

// judge applies deny-free policy to one argv: wrappers, interpreters,
// dangerous options, ask rules, network, allow rules, then the built-in
// read-only and acceptEdits allowlists.
func (e *evaluation) judge(argv []string) leafVerdict {
	argv = gitRunHere(argv)
	inner, wrapped, why := unwrapStrict(argv)
	if why != "" {
		v := unsafeVerdict(why)
		v.review = true
		if rest, ok := xargsCommand(argv); ok && !e.hasRules() && !startsRisk(rest[0]) {
			e.unseen = true
			if v = e.judge(rest); v.allow {
				v = unsafeVerdict(why) // its arguments are not known
			}
		}
		return v
	}
	name := inner[0]
	cmd := normCmd(name)
	if interpreters[cmd] {
		return unsafeVerdict(fmt.Sprintf("%q runs arbitrary code", name))
	}
	network := isNetworkCommand(cmd, inner)
	if risk := e.riskyUse(cmd, inner); risk != "" {
		e.unseen = e.unseen || cmd == "find"
		return leafVerdict{reason: risk, unsafe: true, network: network, review: cmd != "find" || e.hasRules() || findRisks(inner)}
	}
	if exact, _ := matchRules(argv, e.ask); exact {
		// An allow rule would change nothing, so none is offered.
		return leafVerdict{reason: matchesAsk(argv), unsafe: true, network: network, review: true}
	}
	if network {
		return leafVerdict{reason: fmt.Sprintf("%q requires network access", name), unsafe: true, network: true}
	}
	// A path may name any program, and a repeat loop is more than one command,
	// so neither is allowed on the strength of a name; only the risks above are
	// read from them.
	if slices.ContainsFunc(argv[:len(argv)-len(inner)+1], func(s string) bool { return strings.ContainsRune(s, '/') || normCmd(s) == "repeat" }) {
		return unsafeVerdict(notUnasked(name))
	}
	var direct []string
	if !wrapped {
		direct = argv
	}
	// cd into the workspace is how models naturally prefix verification
	// commands ("cd repo && go test ./..."); the target must stay writable
	// territory (inside the worktree, outside .git and ~/.kode) so later
	// leaves cannot escape through it. Bare cd, cd - and cd ~ still ask.
	if cmd == "cd" && e.cdOK(inner) {
		e.elsewhere = true
		return leafVerdict{allow: true, usedPaths: true}
	}
	if matchesAllowRule(inner, e.allow) {
		return leafVerdict{allow: true, direct: direct, mutates: mutatesPaths(cmd, inner)}
	}
	if n, ok := e.readOnlyOK(cmd, inner); ok {
		if shellOwn[cmd] {
			direct = nil
		}
		return e.unlessUnheld(cmd, inner[1:], leafVerdict{allow: true, direct: direct, usedPaths: n > 0})
	}
	if e.mode == ModeAcceptEdits || e.mode == ModeAuto {
		if n, ok := e.editOK(cmd, inner); ok {
			return e.unlessUnheld(cmd, inner[1:], leafVerdict{allow: true, direct: direct, usedPaths: n > 0, mutates: mutatesPaths(cmd, inner), makes: pathMutators[cmd]})
		}
	}
	if paths, ok := e.buildsProject(inner); ok {
		return leafVerdict{allow: true, usedPaths: paths}
	}
	reason := notUnasked(name)
	if _, reads := readOnlyCmds[cmd]; reads {
		reason = fmt.Sprintf("%q may do more here than read files of the workspace", name)
	}
	return leafVerdict{reason: reason, persist: suggestCommandPrefix(inner)}
}

// riskyUse is dangerousUse with what depends on the workspace.
func (e *evaluation) riskyUse(cmd string, argv []string) string {
	if cmd == "go" && e.docLeadsOut(argv[1:]) {
		return "go doc -src prints source, and go.mod or go.work leads to a directory outside the workspace"
	}
	return dangerousUse(cmd, argv)
}

// cdOK reports whether argv is cd with exactly one target inside the
// workspace ("." included). Flags other than -L/-P, a missing target, "-"
// and "~" forms do not qualify.
func (e *evaluation) cdOK(argv []string) bool {
	target, ok := cdTarget(argv)
	return ok && !strings.HasPrefix(target, "~") && e.paths.copyable(target)
}

// review walks the whole command for what auto mode asks about although the
// sandbox would contain it, nested shell strings included. It returns the
// first reason and whether that use needs the network.
func (e *evaluation) review(prog *syntax.File, depth int) (reason string, network bool) {
	skip := map[*syntax.Word]bool{} // words that are not operands
	uses := map[*syntax.Word]wordUse{}
	if depth > 0 {
		e.ps.find(prog)
	}
	e.created = e.created || reorders(prog)
	outer := e.separators
	defer func() { e.separators = outer }()
	e.separators = separators(prog, depth > 0 || e.shell != "zsh")
	if depth == 0 || e.shows {
		skipPrinted(prog, skip, e.shown)
	}
	fed := fedWords(prog)
	syntax.Walk(prog, func(node syntax.Node) bool {
		if reason != "" {
			return false // Walk still visits siblings
		}
		markPatterns(node, skip)
		defer func() { e.created = e.created || makesFiles(node) }()
		switch n := node.(type) {
		case *syntax.Stmt:
			reason, network = e.reviewStmt(n, skip, uses, depth)
		case *syntax.Redirect:
			markRedirect(n, skip, uses)
		case *syntax.Word:
			if fed[n] {
				reason = e.fedOutside(n)
			}
			if !skip[n] && reason == "" {
				reason = e.outsidePath(n, uses[n])
				if len(e.ask) > 0 && hidesSubscriptCode(n) {
					reason = cmp.Or(reason, hiddenSubscript)
				}
			}
		case *syntax.ExtGlob:
			if runsQualifier(n.Pattern.Value) {
				reason = "holds a glob qualifier that can run a command"
			}
		}
		return reason == ""
	})
	if reason == "" && e.paths.rereads() {
		reason = changedPatterns
	}
	if depth == 0 {
		reason = e.psReason(reason)
	}
	return reason, network
}

func markRedirect(n *syntax.Redirect, skip map[*syntax.Word]bool, uses map[*syntax.Word]wordUse) {
	if n.Op == syntax.Hdoc || n.Op == syntax.DashHdoc {
		skip[n.Word] = true // the delimiter
	}
	if n.Hdoc != nil {
		skip[n.Hdoc] = true // data; substitutions inside are still walked
	}
	if writesTarget(n.Op) {
		uses[n.Word] = useWrite
	}
}

// hiddenSubscript is why a command with subscriptCode asks once there are rules.
const hiddenSubscript = "holds a subscript that may run a command the rules cannot see"

// changedPatterns is why a command that sets its own shell options asks.
const changedPatterns = "changes how the shell matches file names"

// compoundBlockReason is why a shell block that is more than one plain command
// asks.
const compoundBlockReason = "compound shell block requires approval"

// outsideWorkspaceSuffix follows a path that no root of the workspace holds.
const outsideWorkspaceSuffix = " outside the workspace"

const writesPrefix = "writes "

// WritesOutside reports whether reason, of a ShellPlan, is that the command writes at a
// place which no root of the workspace holds.
func WritesOutside(reason string) bool {
	return strings.HasPrefix(reason, writesPrefix) && strings.HasSuffix(reason, outsideWorkspaceSuffix)
}

// harmlessOptions are those of cp that change nothing about where it writes. A copy of a
// whole directory is not among them: what it writes is not in the command.
var harmlessOptions = []string{"-f", "-i", "-n", "-p", "-v"}

// CopiesTo is the place outside the workspace that command copies files to, for the reason
// of its ShellPlan. It is "" unless the command is one plain cp whose words say everything,
// so that whoever has read it knows what it writes: nothing in it is left to the shell, as a
// wildcard is, which can stand for an option too.
func CopiesTo(command, reason string) string {
	prog, err := parseShell(command)
	if !WritesOutside(reason) || err != nil || len(prog.Stmts) != 1 {
		return ""
	}
	st := prog.Stmts[0]
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns)+len(st.Redirs) > 0 || st.Background || st.Coprocess || st.Negated {
		return ""
	}
	words := make([]string, len(call.Args))
	for i, w := range call.Args {
		if words[i], ok = literalText(w); !ok || strings.ContainsAny(words[i], "*?[]{}") {
			return ""
		}
	}
	if len(words) == 0 || words[0] != "cp" {
		return ""
	}
	files := words[1:]
	for len(files) > 0 && slices.Contains(harmlessOptions, files[0]) {
		files = files[1:]
	}
	if len(files) < 2 || slices.ContainsFunc(files, func(f string) bool { return strings.HasPrefix(f, "-") }) {
		return ""
	}
	to := files[len(files)-1]
	if reason != writesPrefix+to+outsideWorkspaceSuffix { // a source outside is another matter
		return ""
	}
	return to
}

func (e *evaluation) reviewStmt(st *syntax.Stmt, skip map[*syntax.Word]bool, uses map[*syntax.Word]wordUse, depth int) (string, bool) {
	// "cmd &" stays in the sandbox and ends with the command, see procgroup.
	if slices.ContainsFunc(st.Redirs, opensNumberRange) {
		return e.unclear("holds a zsh number range, whose files kode cannot list"), false
	}
	if decl, ok := st.Cmd.(*syntax.DeclClause); ok && listsVariables(decl) {
		return e.unclear("dumps the environment"), false
	}
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return "", false
	}
	skip[call.Args[0]] = true
	files, reads := skipPattern(call, skip)
	for _, name := range append(files, slices.DeleteFunc(reads, func(p string) bool { return !e.paths.there(p, true) })...) {
		if why := e.outsidePath(nameWord(name), useRead); why != "" {
			return why, false
		}
	}
	if why := e.reviewPlaces(call); why != "" {
		return why, false
	}
	markOperandUses(call, uses)
	script, word, found, readable := shellString(st)
	if !found {
		return e.reviewCall(call, true)
	}
	if !readable {
		return e.unclear("runs a shell string kode cannot read"), false
	}
	if depth >= maxShellDepth {
		return e.unclear("nests shell strings too deeply to check"), false
	}
	sub, err := parseShell(script)
	if err != nil {
		return e.unclear("runs a shell string kode cannot parse"), false
	}
	if word != nil {
		skip[word] = true
	}
	if e.paths != nil && e.paths.at[st] != "" {
		e.paths.trace(sub, e.paths.at[st])
	}
	e.shows = e.shown[st]
	why, network := e.review(sub, depth+1)
	if e.shows = false; why != "" {
		return why, network
	}
	return e.reviewCall(call, !namesShell(st))
}

// reviewPlaces returns why call changes homePlaces that none of its operands is, and notes which
// of them it only reads.
func (e *evaluation) reviewPlaces(call *syntax.CallExpr) (reason string) {
	known := readCall(call.Args).known
	for _, view := range ruleViews(known) {
		if named, place := e.paths.movesPlaces(view); place != nil {
			e.refuse = !e.userNamed(named)
			e.paths.changes = append(e.paths.changes, place.name)
			return writesPrefix + named + place.suffix()
		}
		for i := range view {
			if len(known) == len(call.Args) && leavesAlone(view, i) { // else a word is none that kode can read
				e.copied[call.Args[len(known)-len(view)+i]] = true
			}
		}
	}
	return ""
}

// unclear marks reason as one that the model can avoid by writing the command
// another way, so auto mode refuses the command and does not ask.
func (e *evaluation) unclear(reason string) string {
	e.rewrite = true
	return reason
}

// opensNumberRange reports whether r is the start of zsh's "<1-5>", which
// stands for the numbers of a file name: the bash parser reads it as input
// from "1-5", followed by whatever stands after the ">".
func opensNumberRange(r *syntax.Redirect) bool {
	return r.Op == syntax.RdrIn && r.Word.Pos().Offset() == r.OpPos.Offset()+1 && rangeBounds.MatchString(r.Word.Lit())
}

var rangeBounds = regexp.MustCompile(`^[0-9]*-[0-9]*$`)

// runsQualifier reports whether the parentheses of a pattern may be a zsh
// glob qualifier that runs a command ("*(e:x:)", "*(+f)") or passes other
// words than the names ("*(P:x:)", "*(:s/a/b/)"), and not a plain filter such
// as "*(.N)". zsh takes parentheses with an unquoted "|" for a group.
func runsQualifier(inside string) bool {
	group := strings.Contains(inside, "|") && !strings.ContainsAny(inside, `'"\{[<:`)
	return !group && strings.ContainsAny(inside, "e+P:")
}

// reviewCall judges one call wherever it sits (in a pipe, subshell, loop or
// substitution), so ask rules, network use and risky options are seen there
// too. codeRunner is false for a shell whose string was already checked.
func (e *evaluation) reviewCall(call *syntax.CallExpr, codeRunner bool) (string, bool) {
	_, toTmp := e.paths.cdsToTmp(call)
	toTmp = toTmp || e.paths != nil && e.paths.newDirs.unnamed[call]
	if _, stays := cdsBelow(call, "PWD"); toTmp || cdsToTop(call) || stays && e.paths != nil && !e.paths.pwdSet {
		return "", false
	}
	rules := e.hasRules()
	words := readCall(call.Args)
	argv := words.known
	if len(argv) > 0 {
		e.besidePs(call, argv)
	}
	e.unseen = e.unseen || words.nameHidden() || codeRunner && e.runsHiddenCode(words)
	// Without rules a variable may still name the program: build tools are often
	// run that way. A glob or brace in its place has no such use.
	if words.nameHidden() && (rules || words.globName) {
		return "runs a command whose name kode cannot read, so it cannot be checked", false
	}
	if len(argv) == 0 {
		return "", false
	}
	reason, network := "", false
	readings := words.readings()
	if normCmd(argv[0]) == "ps" { // a word left out would make a value of the next one
		readings = [][]string{psWords(call, e.texts)}
	}
	for _, reading := range readings {
		why, needs := e.reviewWords(reading, words.inexact())
		reason, network = cmp.Or(reason, why), network || needs
	}
	if reason != "" {
		return reason, network
	}
	listed := readCall(e.listed(call.Args))
	if exact, near := matchRules(listed.known, e.ask); exact || near {
		return fmt.Sprintf("%q may match an ask rule", strings.Join(argv, " ")), false
	}
	if listed.mayHide(e.ask) {
		return mayCompleteAsk, false
	}
	if codeRunner && rules && e.runsHiddenCode(words) {
		return fmt.Sprintf("%q runs code that kode cannot see into, and the user %s", argv[0], e.ruledOut()), false
	}
	return "", false
}

// maxRuledOut bounds how much of the rules a reason repeats.
const maxRuledOut = 400

// ruledOut says what the rules for commands are, for whoever decides about code
// that they cannot be held against.
func (e *evaluation) ruledOut() string {
	list := func(what string, rules [][]string) string {
		if len(rules) == 0 {
			return ""
		}
		lines := make([]string, 0, len(rules))
		for _, r := range rules {
			lines = append(lines, strconv.Quote(strings.Join(r, " ")))
		}
		return what + strings.Join(lines, ", ")
	}
	never, first := list("never allows ", e.deny), list("wants to be asked before ", e.ask)
	if never != "" && first != "" {
		never += ", and "
	}
	return textutil.TruncateUTF8(never+first, maxRuledOut)
}

// reviewWords judges one reading of a call's words, and the commands its
// wrappers run, for what auto mode asks about.
func (e *evaluation) reviewWords(argv []string, inexact bool) (string, bool) {
	v := e.judge(argv)
	views := ruleViews(argv)
	for i, view := range views {
		cmd := normCmd(view[0])
		switch {
		case i > 0 && cmd == "ps" && slices.ContainsFunc(argv[:len(argv)-len(view)], func(a string) bool {
			name, _, sets := strings.Cut(a, "=")
			return sets && !strings.HasPrefix(name, "-") && !harmlessForPs(name)
		}):
			return e.unclear(setsPs), v.network
		case detaches(cmd, view):
			return e.unclear("hands the command to a server outside the sandbox"), v.network
		case dumpsEnv(cmd, view, i == len(views)-1):
			return e.unclear("dumps the environment"), v.network
		case chdirCmds[cmd]:
			if _, ok := cdTarget(view); !ok || inexact {
				return e.unclear("changes to a directory outside the workspace, or to one that kode cannot tell"), v.network
			}
		}
		if why := e.followsOut(cmd, view); why != "" {
			return why, v.network
		}
	}
	if v.review || v.network {
		return v.reason, v.network
	}
	return "", false
}

// keepsFiles are commands, besides cd and the read-only ones, that create no
// file unless redirected.
var keepsFiles = map[string]bool{
	"echo": true, "printf": true, "rm": true, "rmdir": true, "test": true, "[": true, "true": true, "false": true,
}

// makesFiles reports whether node may create a file, which a glob after it
// could then match.
func makesFiles(node syntax.Node) bool {
	switch n := node.(type) {
	case *syntax.Redirect:
		to := n.Word.Lit()
		descriptor := n.Op == syntax.DplOut && (to == "-" || isDigits(to))
		return writesTarget(n.Op) && !descriptor && to != "/dev/null"
	case *syntax.CallExpr:
		if len(n.Args) == 0 {
			return false
		}
		words := readCall(n.Args)
		views := ruleViews(words.known)
		if words.nameHidden() || len(views) == 0 {
			return true
		}
		cmd := normCmd(views[len(views)-1][0])
		_, readOnly := readOnlyCmds[cmd]
		return !readOnly && !chdirCmds[cmd] && !keepsFiles[cmd]
	}
	return false
}

// reorders reports whether a glob of prog may expand after a command written
// behind it has created a file: a function runs wherever it is called, which
// may be after anything, and a loop or repeat runs again after what follows
// the glob in its body.
func reorders(prog *syntax.File) bool {
	function, loop, creates := false, false, false
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.FuncDecl:
			function = true
		case *syntax.WhileClause, *syntax.ForClause:
			loop = true
		case *syntax.CallExpr:
			loop = loop || len(n.Args) > 0 && n.Args[0].Lit() == "repeat"
		}
		creates = creates || makesFiles(node)
		return true
	})
	// A function body in an eval string is seen without what creates files.
	return function || loop && creates
}

// listed returns args with each glob that starts a word replaced by the files
// it matches now, so that rules judge what the program will get instead of any
// words at all. A glob stays as written when that cannot be told in advance.
func (e *evaluation) listed(args []*syntax.Word) []*syntax.Word {
	if e.created || e.paths == nil || e.paths.lost {
		return args
	}
	out := make([]*syntax.Word, 0, len(args))
	for i, w := range args {
		names, ok := e.leadingGlob(w)
		if !ok || awaitsCommand(readCall(args[:i]).known) {
			out = append(out, w)
			continue
		}
		for _, name := range names {
			out = append(out, &syntax.Word{Parts: []syntax.WordPart{&syntax.SglQuoted{Value: name}}})
		}
	}
	return out
}

// leadingGlob returns the matches of w when it is a glob starting with a
// wildcard, "**" and named classes apart, whose matches can all be listed.
func (e *evaluation) leadingGlob(w *syntax.Word) ([]string, bool) {
	_, ok := literalText(w)
	expands, pattern := zshExpands(w)
	if !ok || expands || !pattern {
		return nil, false
	}
	text := pathText(w.Parts) // brackets as Go's matcher reads them
	if text == "" || strings.IndexByte("*?[", text[0]) < 0 ||
		strings.Contains(text, "{") || strings.Contains(text, "**") || classBracket.MatchString(text) {
		return nil, false
	}
	return e.paths.list(text)
}

// outsidePath returns a reason when word w names a path outside the worktree
// and the project tmp dir that auto mode may not let the sandbox touch
// unasked: any write there, and reads except of system files that hold no
// secrets.
func (e *evaluation) outsidePath(w *syntax.Word, use wordUse) string {
	texts, ok := pathTexts(w)
	if !ok {
		return "expands to too many paths to check"
	}
	partial := !renderPath(&strings.Builder{}, w.Parts, plainPath)
	_, pattern := zshExpands(w)
	if e.separators != "" {
		for _, text := range texts {
			texts = append(texts, strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(e.separators, r) })...)
			pattern = pattern || strings.ContainsAny(text, "*?[")
		}
	}
	for _, text := range texts {
		for _, p := range pathCandidates(e.paths.named(text)) {
			through := ""
			if !slices.ContainsFunc(e.paths.seenBy(w, p), func(q string) bool {
				if e.paths.outsideFor(q, use, e.copied[w]) {
					return !e.paths.systemReadOK(q, use, partial)
				}
				if !pattern {
					return false
				}
				link, out := e.paths.linksOut(q, use, partial)
				if link != "" {
					through = " through the link " + link
				}
				return out
			}) {
				continue
			}
			e.refuse = !e.userNamed(p)
			if e.paths != nil && e.paths.lost && !filepath.IsAbs(p) && e.paths.inside(p) {
				through = ", as an earlier cd, or a command whose name stands in a variable, may have changed the directory"
			}
			where := e.paths.sayWhere(p, through)
			switch use {
			case useWrite:
				return writesPrefix + p + where
			case useChdir:
				return "changes to " + p + where
			default:
				e.recordReadDir(p, partial, through)
				return "reads " + p + where
			}
		}
	}
	return ""
}

func (e *evaluation) recordReadDir(p string, partial bool, through string) {
	if e.refuse || partial || through != "" {
		return
	}
	// After a cd a relative path may be one of several files; offer none then.
	from := e.paths.from(p)
	if len(from) != 1 {
		return
	}
	if dir, ok := e.paths.grantableReadDir(from[0]); ok {
		e.readDir = dir
	}
}

// separators returns the characters at which a value may come apart into
// several words, or "" when prog uses every value in quotes. zsh splits only
// what "$(...)" prints, other shells (vars) also "$x", whose words they then
// match against file names.
func separators(prog *syntax.File, vars bool) string {
	unquoted, chars := false, " \t\n"
	whole := map[*syntax.Word]bool{} // assigned as it is
	syntax.Walk(prog, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Assign:
			whole[n.Value] = true
			if n.Name != nil && n.Name.Value == "IFS" && n.Value != nil {
				text, _ := literalText(n.Value)
				chars += text
			}
		case *syntax.Word:
			unquoted = unquoted || !whole[n] && slices.ContainsFunc(n.Parts, func(part syntax.WordPart) bool {
				switch part.(type) {
				case *syntax.CmdSubst:
					return true
				case *syntax.ParamExp:
					return vars
				}
				return false
			})
		}
		return true
	})
	if !unquoted {
		return ""
	}
	return chars
}

// listsVariables reports whether an export, declare or typeset clause names
// no variable ("export", "export -p"), which prints them all.
func listsVariables(d *syntax.DeclClause) bool {
	for _, a := range d.Args {
		if a.Name != nil || a.Value == nil {
			return false
		}
		if lit, ok := literalText(a.Value); !ok || !strings.HasPrefix(lit, "-") {
			return false
		}
	}
	return true
}
