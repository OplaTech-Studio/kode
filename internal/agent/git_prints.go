package agent

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// What git has stored of a file comes out of commands that do not name it: git log -p, git
// show, git diff between two commits. The rules against reading see only names. So here is
// what is known to print the content of no file, and what git can be asked about, as it
// lists the files whose changes a command shows. Anything else may print all that git has.

// GitLook is a git command that may print the content of files which it does not name.
type GitLook struct {
	// Dirs are where it may run; the workspace, without any.
	Dirs []string
	// Globals are the options in front of its subcommand that change what it finds.
	Globals []string
	// Names are the arguments with which git lists those files, nil when it cannot be asked.
	Names []string
	// Revs are its operands. They have to be commits, or files that are there, for Names to
	// be right. Silent says that nothing is printed when they are.
	Revs   []string
	Silent bool
	// Stored is what it may print where git cannot be asked.
	Stored GitStore
}

// GitStore says which of the files that git has are meant.
type GitStore uint8

const (
	GitNow      GitStore = iota // those of the index and the last commit
	GitHistory                  // those of all commits too
	GitAdded                    // and those that the command itself adds
	GitAnywhere                 // those of a repository that cannot be told, or of what the command fetches
)

var (
	// gitTotals say of a change which files it is about, and how large it is.
	gitTotals = []string{"stat-width:", "stat-count:", "stat-name-width:", "stat-graph-width:", "stat::", "numstat", "shortstat", "dirstat::", "compact-summary", "summary", "name-only", "name-status", "no-patch", "quiet"}
	// gitPicks say which changes are meant, and how they are shown.
	gitPicks = []string{
		"cached", "staged", "merge-base", "color::", "no-color", "no-renames", "find-renames::", "find-copies::", "diff-filter:", "exit-code", "abbrev::",
		"ignore-space-change", "ignore-all-space", "raw", "no-ext-diff", "ignore-submodules::", "notes::", "no-notes",
	}
	// gitLooksOnly are the options that say how it looks, and do not go with a list of files.
	gitLooksOnly = textutil.Lazily(`^--(color|no-color|word-diff|color-words|oneline|format|pretty|abbrev|abbrev-commit|no-abbrev-commit|decorate|no-decorate|date|relative-date|check|exit-code|find-renames|find-copies)(=.*)?$|^-[MC]\d*%?$`)
)

// gitSpecs are the options with which git prints the content of no file, made on first use.
type gitSpecs struct {
	// names are gitTotals and gitPicks for the commits that gitLogWalk picks, and showNames
	// those of git show, which is not told to go through all branches.
	names, showNames optSpec
	// listed are the options that git may get together with those that have it list files.
	// The others change how a commit is written, or leave out one whose list is empty.
	listed optSpec
	status optSpec
	// changes are subcommands that change the repository, with the options that have them do
	// so in silence. With others, such as -p and -v, they show what they change.
	changes map[string]optSpec
	// subs are the subcommands to know a git command by among the arguments of another.
	subs map[string]bool
}

var gitTables = sync.OnceValue(func() *gitSpecs {
	t := &gitSpecs{
		names: gitOpts("n:#igszrtM::C::S:G:", slices.Concat(gitTotals, gitPicks, gitLogWalk, []string{"root", "no-commit-id"})...),
		listed: gitOpts("pubwRWzamcn:#iU::", slices.Concat(gitTotals[:len(gitTotals)-2], []string{ // a newer git lists nothing with --no-patch
			"notes::", "no-notes", "include-untracked", "only-untracked",
			"cached", "staged", "merge-base", "patch", "unified::", "raw", "text", "ignore-space-change", "ignore-all-space", "ignore-blank-lines", "ignore-space-at-eol",
			"no-renames", "minimal", "patience", "histogram", "full-index", "binary", "no-prefix", "function-context", "no-ext-diff", "no-textconv", "root", "cc",
			"all", "branches::", "tags::", "remotes::", "max-count:", "skip:", "since:", "until:", "after:", "before:", "author:", "committer:", "grep:",
			"regexp-ignore-case", "all-match", "invert-grep", "reverse", "first-parent", "merges", "no-merges", "topo-order", "date-order", "author-date-order",
			"full-history", "max-parents:", "min-parents:", "no-walk::", "ancestry-path",
		})...),
		status: gitOpts("sbzu::", "short", "branch", "porcelain::", "long", "untracked-files::", "ignored::", "ignore-submodules::", "column::", "no-column", "ahead-behind", "no-ahead-behind", "renames", "no-renames", "find-renames::", "show-stash"),
		changes: map[string]optSpec{
			"add":         gitOpts("AufnNv", "all", "no-all", "update", "force", "dry-run", "intent-to-add", "verbose", "ignore-errors", "renormalize", "chmod:"),
			"commit":      gitOpts("m:aqnsF:C:ioS::zu::", "status", "no-status", "short", "porcelain", "long", "branch", "null", "untracked-files::", "no-post-rewrite", "gpg-sign::", "message:", "all", "amend", "no-edit", "quiet", "no-verify", "signoff", "allow-empty", "allow-empty-message", "author:", "date:", "file:", "reuse-message:", "fixup:", "squash:", "no-gpg-sign", "reset-author", "only", "include", "trailer:", "cleanup:"),
			"checkout":    gitOpts("b:B:qftd", "quiet", "force", "detach", "track::", "no-track", "orphan:", "ours", "theirs", "progress", "no-progress"),
			"switch":      gitOpts("c:C:qftd", "create:", "force-create:", "quiet", "force", "discard-changes", "detach", "track::", "no-track", "orphan:"),
			"restore":     gitOpts("s:SWq", "source:", "staged", "worktree", "quiet", "ours", "theirs"),
			"reset":       gitOpts("qN", "soft", "mixed", "hard", "merge", "keep", "quiet", "intent-to-add"),
			"stash":       gitOpts("um:kqaS", "include-untracked", "message:", "keep-index", "no-keep-index", "quiet", "all", "staged", "index"),
			"rebase":      gitOpts("qr::s:X:mnf", "rebase-merges::", "strategy:", "strategy-option:", "merge", "apply", "keep-empty", "empty:", "fork-point", "no-fork-point", "no-verify", "signoff", "update-refs", "stat", "no-stat", "force-rebase", "committer-date-is-author-date", "continue", "abort", "skip", "quit", "onto:", "autostash", "no-autostash", "autosquash", "no-autosquash", "quiet", "root"),
			"merge":       gitOpts("m:qs:X:nS::", "stat", "no-stat", "no-verify", "signoff", "log::", "gpg-sign::", "autostash", "no-autostash", "progress", "no-progress", "message:", "ff", "no-ff", "ff-only", "squash", "no-squash", "commit", "no-commit", "abort", "continue", "quit", "no-edit", "quiet", "strategy:", "strategy-option:", "allow-unrelated-histories"),
			"cherry-pick": gitOpts("nxm:sX:", "no-commit", "continue", "abort", "skip", "quit", "mainline:", "signoff", "strategy-option:", "allow-empty"),
			"revert":      gitOpts("nm:sX:", "no-commit", "continue", "abort", "skip", "quit", "mainline:", "signoff", "strategy-option:", "no-edit"),
			"pull":        gitOpts("qvr::ptfns:X:j:", "stat", "no-stat", "squash", "commit", "no-commit", "no-verify", "strategy:", "strategy-option:", "allow-unrelated-histories", "jobs:", "no-tags", "recurse-submodules::", "no-recurse-submodules", "progress", "unshallow", "rebase::", "no-rebase", "ff", "no-ff", "ff-only", "autostash", "no-autostash", "quiet", "verbose", "tags", "all", "prune", "depth:", "force", "no-edit"),
			"fetch":       gitOpts("qvptafnj:", "jobs:", "multiple", "dry-run", "append", "atomic", "refetch", "filter:", "shallow-since:", "recurse-submodules::", "no-recurse-submodules", "progress", "no-progress", "all", "prune", "tags", "no-tags", "quiet", "verbose", "depth:", "deepen:", "unshallow", "force", "prune-tags"),
			"push":        gitOpts("uqfvndo:", "porcelain", "progress", "no-progress", "prune", "mirror", "signed::", "no-signed", "thin", "no-thin", "recurse-submodules::", "no-force-with-lease", "set-upstream", "force", "force-with-lease::", "force-if-includes", "tags", "quiet", "verbose", "dry-run", "delete", "follow-tags", "all", "no-verify", "atomic", "push-option:"),
			"am":          gitOpts("3sqk", "3way", "signoff", "keep-cr", "quiet", "continue", "skip", "abort", "quit"),
			"apply":       gitOpts("p:3RvC:", "3way", "check", "reverse", "index", "cached", "verbose", "stat", "numstat", "summary", "whitespace:", "directory:", "exclude:", "include:", "recount", "ignore-whitespace", "allow-empty"),
		},
		subs: map[string]bool{},
	}
	t.showNames = gitOpts("n:#iszM::C::S:G:", slices.Concat(gitTotals, gitPicks, gitLogWalkHere)...)
	for _, o := range []string{"all", "branches", "tags", "remotes", "walk-reflogs"} {
		delete(t.showNames.long, o)
		t.showNames.danger = append(slices.Clip(t.showNames.danger), o) // nor is it short for another one
	}
	for _, name := range slices.Concat(gitTellsNames, strings.Fields("cat-file archive format-patch whatchanged bundle worktree reflog diff-tree diff-index diff-files checkout-index clone submodule range-diff annotate bisect")) {
		t.subs[name] = true
	}
	for name := range t.changes {
		t.subs[name] = true
	}
	for name := range gitReadOnlySubs {
		t.subs[name] = true
	}
	return t
})

// gitTellsNames are the subcommands that show names, numbers and messages, or nothing, with
// any option but those in gitTellsMore.
var gitTellsNames = []string{
	"branch", "tag", "remote", "rev-parse", "rev-list", "ls-files", "ls-tree", "describe", "merge-base", "name-rev", "for-each-ref", "show-ref", "symbolic-ref",
	"check-ignore", "count-objects", "init", "rm", "mv", "clean", "gc", "fsck", "config", "version", "help", "var",
	"shortlog", "cherry", "show-branch", "hash-object", "ls-remote", "check-attr", "check-ref-format", "check-mailmap", "update-index", "update-ref", "prune", "pack-refs",
	"sparse-checkout", "write-tree", "commit-tree", "maintenance", "repack", "verify-commit", "verify-tag", "replace",
}

// gitTellsMore are config --blob, fsck --lost-found and a format with the content of a tag.
var gitTellsMore = textutil.Lazily(`^--(b|bl|blo|blob|lo|los|lost|lost-f.*)(=.*)?$|%\(\*?raw`)

// gitLooks returns the git commands of prog that may print the content of a file which they
// do not name. in is where they run when no cd in prog says otherwise. alone says that git runs
// in prog, and beside it nothing that reads files which it does not name.
func (e *evaluation) gitLooks(prog *syntax.File, in []string, depth int) (looks []GitLook, alone bool) {
	r := gitReader{e: e, in: in, depth: depth}
	if !runsInOrder(prog) {
		r.read(prog) // for what it leaves behind, which the first command of it may meet
		r.looks = nil
	}
	r.read(prog)
	return r.looks, r.runs && !r.roams
}

// runsInOrder reports whether the commands of prog run once and as they are written.
func runsInOrder(prog *syntax.File) bool {
	ordered := true
	syntax.Walk(prog, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.FuncDecl, *syntax.ForClause, *syntax.WhileClause, *syntax.CmdSubst, *syntax.ProcSubst:
			ordered = false
		case *syntax.Stmt:
			ordered = ordered && !n.Background && !n.Coprocess
		}
		return ordered
	})
	return ordered
}

// gitReader goes through a command and gathers its git commands.
type gitReader struct {
	e     *evaluation
	in    []string
	depth int
	looks []GitLook
	// left is what the commands so far may have made of the repository. others is set when
	// one of them is a program that may change its files, and renamed when one may have given
	// a name to what is no commit.
	left            GitStore
	others, renamed bool
	// runs is set when one of them is git, and roams when one of the others may read files that
	// it does not name.
	runs, roams bool
}

// gitHosts are programs that check out what others wrote.
const gitHosts = " gh glab hub "

// ownGitDir is where git keeps a repository, beside its files.
const ownGitDir = ".git"

func (r *gitReader) read(prog *syntax.File) {
	syntax.Walk(prog, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.Stmt:
			if script, _, given, readable := shellString(n); given && readable {
				r.nested(script, n)
			}
			r.others = r.others || !safeRedirs(n)
			for _, to := range n.Redirs {
				if to.Word != nil && slices.Contains(strings.Split(wordText(to.Word), "/"), ownGitDir) {
					r.left = max(r.left, GitHistory) // a branch is a file there
				}
			}
		case *syntax.Assign:
			if n.Name == nil {
				break
			}
			if text, ok := literalText(cmp.Or(n.Value, &syntax.Word{})); ok && gitRuns[n.Name.Value] && namesGit.Get().MatchString(text) {
				r.nested(text, n)
			}
			if pointsElsewhere(n) {
				r.left = GitAnywhere
			}
		case *syntax.CallExpr:
			r.call(n)
		}
		return true
	})
}

// gitPointers are the variables that have git work on another repository.
var gitPointers = map[string]bool{
	"GIT_ICASE_PATHSPECS": true, "GIT_GLOB_PATHSPECS": true, "GIT_NOGLOB_PATHSPECS": true, "GIT_LITERAL_PATHSPECS": true, "GIT_NO_REPLACE_OBJECTS": true, "GIT_REPLACE_REF_BASE": true,
	"GIT_CONFIG": true, "GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_SYSTEM": true, "GIT_CONFIG_PARAMETERS": true, "GIT_CONFIG_COUNT": true,
	"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_COMMON_DIR": true, "GIT_INDEX_FILE": true, "GIT_OBJECT_DIRECTORY": true, "GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_NAMESPACE": true,
}

func wordText(w *syntax.Word) string {
	text, _ := literalText(w)
	return text
}

// gitRuns are the variables with a command that git runs, and runsText the programs that
// run a text which they are given.
var (
	gitRuns = map[string]bool{
		"GIT_EDITOR": true, "GIT_SEQUENCE_EDITOR": true, "EDITOR": true, "VISUAL": true, "GIT_PAGER": true, "PAGER": true, "GIT_EXTERNAL_DIFF": true, "GIT_SSH_COMMAND": true, "GIT_ASKPASS": true,
	}
	runsText = map[string]bool{"flock": true, "script": true, "trap": true, "watch": true, "env": true}
	namesGit = textutil.Lazily(`\bgit\b`)
)

// nested reads a script that n has another program run.
func (r *gitReader) nested(script string, n syntax.Node) {
	sub, err := parseShell(script)
	if err != nil || r.depth >= maxShellDepth {
		r.looks, r.roams = append(r.looks, GitLook{Stored: GitAnywhere}), true
		return
	}
	inner := gitReader{e: r.e, in: r.dirsOf(n), depth: r.depth + 1, left: r.left, others: r.others, renamed: r.renamed}
	inner.read(sub)
	r.looks, r.left, r.renamed = append(r.looks, inner.looks...), inner.left, inner.renamed
	r.runs, r.roams = r.runs || inner.runs, r.roams || inner.roams
}

// dirsOf are the directories that n may run in, nil when nobody knows.
func (r *gitReader) dirsOf(n syntax.Node) []string {
	paths := r.e.paths
	switch {
	case paths == nil:
		return r.in
	case paths.at[n] != "":
		return []string{paths.at[n]}
	case paths.lost:
		return nil
	}
	return slices.Concat(r.in, paths.dirs, paths.strayed)
}

func (r *gitReader) call(n *syntax.CallExpr) {
	argv := readCall(n.Args).held
	if len(argv) == 0 {
		return
	}
	for i, w := range n.Args {
		if unreadableWord(argv[i]) && holdsRange(w) {
			argv[i] = someRange
		}
	}
	if runsText[normCmd(argv[0])] {
		for _, a := range argv[1:] {
			if strings.Contains(a, " ") && namesGit.Get().MatchString(a) {
				r.nested(a, n.Args[0])
			}
		}
	}
	calls := gitCalls(argv)
	r.runs = r.runs || len(calls) > 0
	led := slices.ContainsFunc(n.Assigns, pointsElsewhere)
	if len(calls) == 0 {
		name := normCmd(argv[0])
		changes := !strings.Contains(leavesFiles, " "+name+" ")
		r.others, r.roams = r.others || changes, r.roams || changes || readsUnseen(name, argv[1:])
		if strings.Contains(gitHosts, " "+name+" ") || strings.Contains(argv[0], "/") || shells[name] && !givesOption(argv[1:], "-c") {
			r.left = max(r.left, GitHistory) // it may well be a script that checks something out
		}
	}
	for _, c := range calls {
		c.elsewhere = c.elsewhere || led
		g := r.git(c, r.dirsOf(n.Args[0]))
		if g.prints {
			r.looks = append(r.looks, g.look)
		}
		r.left, r.others = max(r.left, g.leaves), r.others || g.changes
	}
}

// leavesFiles are programs that change no file of the workspace.
const leavesFiles = " cd pushd popd echo printf cat head tail less more wc sort uniq cut tr grep egrep fgrep rg jq nl column true false test [ ls pwd date sleep which type man set export "

// someRange stands for commits that cannot be read, such as $BASE..HEAD. That is no option,
// whatever $BASE is, nor the content of a file.
const someRange = ".." + oneWord

// gitRange is what stands between two commits, as in main..HEAD.
var gitRange = textutil.Lazily(`\.\.`)

func holdsRange(w *syntax.Word) (found bool) {
	for _, part := range w.Parts {
		lit, ok := part.(*syntax.Lit)
		found = found || ok && gitRange.Get().MatchString(lit.Value)
	}
	return found
}

// gitCall is a git command as it stands behind other programs.
type gitCall struct {
	args      []string
	elsewhere bool // the program in front of it has it run in another directory
	fed       bool // the program in front of it adds arguments
}

// gitCalls returns the git commands that argv runs, itself or behind other programs.
func gitCalls(argv []string) (calls []gitCall) {
	moves := func(before []string) bool {
		return slices.ContainsFunc(before, func(a string) bool {
			return strings.HasPrefix(a, "-C") || strings.HasPrefix(a, "--ch") || strings.HasPrefix(a, "-execdir") || strings.HasPrefix(a, "-okdir") || isGitPointer(a)
		})
	}
	for _, view := range ruleViews(argv) {
		if args, ok := gitArgs(view); ok {
			before := argv[:len(argv)-len(view)]
			return append(calls, gitCall{args: args, elsewhere: moves(before), fed: slices.ContainsFunc(before, func(a string) bool { return slices.Contains([]string{"xargs", "parallel"}, normCmd(a)) })})
		}
	}
	if slices.Contains([]string{"echo", "printf", "man", "which", "type", "whereis", "command"}, normCmd(argv[0])) {
		return nil
	}
	for i := 1; i < len(argv); i++ { // xargs git show, and what kode has no table for
		if args, ok := gitArgs(argv[i:]); ok && (len(args) == 0 || gitTables().subs[args[0]] || strings.HasPrefix(args[0], "-") || unreadableWord(args[0])) {
			calls = append(calls, gitCall{args: args, elsewhere: moves(argv[:i]), fed: true})
		}
	}
	return calls
}

func isGitPointer(word string) bool {
	name, value, given := strings.Cut(word, "=")
	return given && gitPointers[name] && value != ownGitDir
}

func pointsElsewhere(a *syntax.Assign) bool {
	if a.Name == nil || a.Value == nil {
		return a.Name != nil && gitPointers[a.Name.Value]
	}
	value, _ := literalText(a.Value)
	return isGitPointer(a.Name.Value + "=" + value)
}

// gitArgs returns the arguments of git when argv begins with it: as git, as one of its
// programs such as git-show, or as a variable in front of a subcommand that shows files.
func gitArgs(argv []string) ([]string, bool) {
	name := normCmd(argv[0])
	if sub, ok := strings.CutPrefix(name, "git-"); ok && gitTables().subs[sub] {
		return append([]string{sub}, argv[1:]...), true
	}
	byVariable := unreadableWord(argv[0]) && len(argv) > 1 && slices.Contains([]string{"show", "log", "diff", "cat-file", "format-patch"}, argv[1])
	return argv[1:], name == "git" || byVariable
}

// gitSays is what a git command prints and leaves behind.
type gitSays struct {
	prints bool
	look   GitLook
	// worktree says that it depends on the files as they are, and not only on commits.
	worktree bool
	leaves   GitStore
	changes  bool // it changes files
}

// git reads a git command that runs in one of dirs.
func (r *gitReader) git(c gitCall, dirs []string) gitSays {
	args, globals, dirs, elsewhere := gitGlobals(c.args, dirs, r.e.paths)
	if c.fed {
		args = append(slices.Clone(args), oneWord)
	}
	if len(args) == 0 {
		return gitSays{}
	}
	says := r.subcommand(args[0], args[1:], dirs)
	if slices.Contains(c.args, anyWords) { // which may be options too
		says = gitSays{prints: true, look: GitLook{Stored: GitHistory}, leaves: max(says.leaves, GitAdded)}
	}
	r.renamed = r.renamed || args[0] == "tag" || args[0] == "update-ref"
	look := &says.look
	if !says.prints || look.Silent && !slices.ContainsFunc(look.Revs, func(rev string) bool { return !gitHead.Get().MatchString(rev) }) {
		says.prints = false
		return says
	}
	look.Dirs, look.Globals, look.Stored = dirs, globals, max(look.Stored, r.left)
	if elsewhere || c.elsewhere || dirs == nil {
		look.Stored = GitAnywhere
	}
	switch _, files := cutArgs(args); {
	case look.Stored == GitAnywhere && r.left < GitAnywhere, r.renamed && look.Silent:
		look.Names, look.Silent = nil, false
	case !look.Silent && (r.left > GitNow || r.others && says.worktree): // it is another repository by then
		// But a file that it names by its path is that one still, and no closed one.
		named := files
		look.Revs = slices.DeleteFunc(slices.Clone(look.Revs), func(o string) bool {
			isFile := look.Names != nil && r.e.areOpen([]string{o}, dirs)
			if isFile {
				named = append(slices.Clip(named), o)
			}
			return isFile
		})
		look.Silent = look.Names != nil && !r.renamed && r.e.areOpen(named, dirs)
		look.Names = nil
		if look.Silent && len(look.Revs) == 0 {
			says.prints = false
			return says
		}
	}
	if look.Names == nil && !look.Silent {
		look.Revs = slices.DeleteFunc(slices.Clone(args[1:]), func(a string) bool { return strings.HasPrefix(a, "-") || unreadableWord(a) })
	}
	return says
}

// gitHead is a commit in any case.
var gitHead = textutil.Lazily(`^(HEAD|@)([~^]\d*)*$`)

// gitQuietSettings are what "git -c" may set without a say in what is printed.
var gitQuietSettings = textutil.Lazily(`(?i)^(color\.|user\.|advice\.|http\.|safe\.directory|gc\.auto|(fetch|push|pull|rebase|protocol|column)\.|merge\.(conflictstyle|ff)|log\.(date|decorate|abbrevcommit)|diff\.(renames|algorithm|colormoved|mnemonicprefix|noprefix|context|interhunkcontext)|core\.(quotepath|autocrlf|filemode|fsmonitor=(false|0)$|pager=(cat)?$)|commit\.gpgsign|tag\.gpgsign|init\.defaultbranch)`)

// gitGlobals takes the options in front of the subcommand from args. They may lead to other
// directories, or elsewhere. kept are those that change what git finds.
func gitGlobals(args, dirs []string, paths *pathChecker) (rest, kept, in []string, elsewhere bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasSuffix(a, "-pathspecs"), a == "--no-replace-objects":
			kept = append(kept, a)
		case slices.Contains(gitSafeGlobal, a), a == "--version", a == "--help", a == "--git-dir="+ownGitDir, a == "--work-tree=.":
		case a == "-C" && i+1 < len(args) && !unreadableWord(args[i+1]) && paths != nil:
			i++
			to := paths.expandTilde(args[i])
			if filepath.IsAbs(to) {
				dirs = []string{to}
				continue
			}
			dirs = slices.Clone(dirs)
			for j, d := range dirs {
				dirs[j] = filepath.Join(d, to)
			}
		case a == "-C", a == "-c":
			i++
			elsewhere = elsewhere || a == "-C" || i >= len(args) || !gitQuietSettings.Get().MatchString(args[i])
		case strings.HasPrefix(a, "-"):
			elsewhere = true
		default:
			return args[i:], kept, dirs, elsewhere
		}
	}
	return nil, nil, dirs, elsewhere
}

func (r *gitReader) subcommand(sub string, rest, dirs []string) gitSays {
	all := gitSays{prints: true, look: GitLook{Stored: GitHistory}}
	unread := slices.ContainsFunc(rest, func(a string) bool { return unreadableWord(a) && a != someRange })
	first := ""
	if len(rest) > 0 {
		first = rest[0]
	}
	switch sub {
	case "log", "show", "diff", "reflog", "diff-tree", "diff-index", "diff-files":
		if unread {
			return all
		}
		return gitShows(sub, rest, dirs)
	case "grep":
		if unread {
			return all
		}
		return gitGrep(rest)
	case "blame":
		operands, _, ok := gitReadOnlySubs[sub].opts.parse(rest)
		return gitSays{prints: unread || !ok || len(operands) == 0, look: all.look}
	case "status":
		_, _, ok := gitTables().status.parse(rest)
		return gitSays{prints: !ok || unread, look: all.look}
	case "cat-file":
		return gitSays{prints: !slices.Contains([]string{"-t", "-s", "-e"}, first), look: all.look}
	case "worktree":
		return gitSays{prints: !slices.Contains([]string{"list", "remove", "prune", "lock", "unlock", "move", "repair"}, first), look: all.look}
	case "bisect":
		return gitSays{prints: !slices.Contains([]string{"start", "good", "bad", "new", "old", "reset", "skip", "log", "terms"}, first), look: all.look, leaves: GitHistory}
	case "notes":
		return gitSays{prints: !slices.Contains([]string{"", "add", "append", "copy", "list", "remove", "prune", "merge", "get-ref"}, first), look: all.look}
	case "lfs":
		return gitSays{prints: !slices.Contains([]string{"install", "uninstall", "track", "untrack", "ls-files", "status", "version", "env", "pull", "push", "fetch", "prune", "locks"}, first), look: all.look, changes: true}
	case "submodule":
		return r.submodule(rest, dirs)
	case "clone":
		from := slices.ContainsFunc(rest, func(a string) bool { return strings.Contains(a, "://") || strings.HasPrefix(a, "git@") })
		return gitSays{prints: !from, look: all.look, leaves: GitAnywhere}
	}
	if slices.Contains(gitTellsNames, sub) {
		return gitSays{prints: slices.ContainsFunc(rest, gitTellsMore.Get().MatchString), look: all.look, leaves: gitMoved(sub, rest)}
	}
	if sub == "stash" && first == "show" && !unread {
		return gitShows(sub, rest[1:], dirs)
	}
	if spec, ok := gitTables().changes[sub]; ok {
		operands, _, ok := spec.parse(rest)
		all.prints = !ok || sub == "stash" && !quietStash(operands)
		all.leaves, all.changes = r.after(sub, rest), sub != "push"
		return all
	}
	all.leaves, all.changes = GitHistory, true
	return all
}

// gitMoved is what a subcommand of gitTellsNames leaves behind when it is told to change
// something.
func gitMoved(sub string, rest []string) GitStore {
	operands := slices.DeleteFunc(slices.Clone(rest), func(a string) bool { return strings.HasPrefix(a, "-") })
	switch {
	case len(operands) == 0:
	case sub == "update-index":
		return GitAdded
	case sub == "config" && len(operands) > 1 && gitMoreSettings.Get().MatchString(operands[0]):
		return GitAnywhere
	case slices.Contains([]string{"branch", "tag", "symbolic-ref", "update-ref", "rm", "mv", "replace"}, sub), sub == "remote" && (operands[0] == "update" || operands[0] == "add"):
		return GitHistory
	}
	return GitNow
}

// gitMoreSettings are the settings that may have git show more than its options say.
var gitMoreSettings = textutil.Lazily(`(?i)^(diff|stash|alias|commit|core|include)`)

func quietStash(operands []string) bool {
	return len(operands) == 0 || slices.Contains([]string{"push", "save", "list", "pop", "apply", "drop", "clear", "branch"}, operands[0])
}

// after is what a subcommand of gitChanges leaves for those behind it.
func (r *gitReader) after(sub string, rest []string) GitStore {
	switch sub {
	case "push":
		return GitNow
	case "pull", "fetch":
		// ponytail: what comes from a remote of the project is taken for what it has had
		// before. A look between the parts of the command would tell, once that is a way in.
		if operands, _, _ := gitTables().changes[sub].parse(rest); len(operands) > 0 && strings.ContainsAny(operands[0], "/:") {
			return GitAnywhere
		}
	case "apply":
		if !givesOption(rest, "-3 --3way --index --cached") {
			return GitNow
		}
	case "stash":
		if givesOption(rest, "-u -a --include-untracked --all") {
			return GitAdded
		}
	case "add":
		files, _, ok := gitTables().changes[sub].parse(rest)
		switch {
		case !ok, givesOption(rest, "-f --force"):
			return GitAnywhere // also what is ignored
		case len(files) > 0 && r.e.areFiles(files):
			return GitNow
		case r.others: // which may have made a file
			return GitAnywhere
		}
		return GitAdded
	}
	return GitHistory
}

// areOpen reports whether each of files is a file in each of dirs, and none of them closed.
func (e *evaluation) areOpen(files, dirs []string) bool {
	return len(files) > 0 && len(dirs) > 0 && !slices.ContainsFunc(files, func(f string) bool {
		return unreadableWord(f) || strings.ContainsAny(f, `:*?[\`) || slices.ContainsFunc(dirs, func(dir string) bool {
			p := filepath.Join(dir, f)
			info, err := os.Lstat(p)
			return err != nil || !info.Mode().IsRegular() || e.covered(p) != ""
		})
	})
}

// areFiles reports whether each of names is a file, wherever the command runs.
func (e *evaluation) areFiles(names []string) bool {
	return !slices.ContainsFunc(names, func(f string) bool {
		return unreadableWord(f) || strings.ContainsAny(f, `:*?[\`) || !e.paths.everywhere(f, func(p string) bool {
			info, err := os.Lstat(e.paths.landsAt(p))
			return err == nil && info.Mode().IsRegular()
		})
	})
}

func (r *gitReader) submodule(rest, dirs []string) gitSays {
	i := slices.Index(rest, "foreach")
	if i < 0 {
		return gitSays{changes: true}
	}
	script := slices.DeleteFunc(slices.Clone(rest[i+1:]), func(a string) bool { return a == "--recursive" || a == "--quiet" })
	inner := gitReader{e: r.e, in: dirs, depth: r.depth + 1}
	if sub, err := parseShell(strings.Join(script, " ")); err == nil && r.depth < maxShellDepth && !slices.ContainsFunc(rest, unreadableWord) {
		inner.read(sub)
		if len(inner.looks) == 0 {
			return gitSays{leaves: inner.left, changes: true}
		}
	}
	return gitSays{prints: true, look: GitLook{Stored: GitAnywhere}, leaves: GitAnywhere}
}

// gitShows reads a command that shows commits, or what changed.
func gitShows(sub string, rest, dirs []string) gitSays {
	before, files := cutArgs(rest)
	says := gitSays{prints: true, look: GitLook{Stored: GitHistory}}
	look := &says.look
	if givesOption(before, "--submodule --recurse-submodules") {
		look.Stored = GitAnywhere
		return says
	}
	spec := gitTables().names
	if sub == "show" {
		spec = gitTables().showNames
	}
	operands, _, ok := spec.parse(before)
	revs, inThem := revsOf(operands)
	totals := givesOneOf(spec.given(before), gitTotals, "s")
	switch {
	case !ok:
	case sub == "show" && (inThem || totals):
		look.Revs, look.Silent = revs, true
		return says
	case sub != "show" && sub != "diff" && sub != "stash", (sub == "diff" || sub == "stash") && totals:
		return gitSays{}
	}
	// Options go first, as git takes none behind the name of a file. Those that it is told
	// later do not undo these.
	names := []string{sub, "--name-only", "--no-renames", "-z", "--no-relative"}
	switch sub {
	case "log", "show":
		names = append(names, "--format=")
	case "stash":
		names = slices.Insert(names, 1, "show")
	case "diff":
	default:
		return says
	}
	asked := listable(before)
	names = append(names, asked...)
	operands, _, ok = gitTables().listed.parse(asked)
	if sub == "diff" {
		says.worktree = !twoCommits(operands, dirs) && !givesOneOf(before, []string{"cached", "staged"}, "")
		if ok && (len(operands) == 0 || slices.Equal(operands, []string{"HEAD"})) {
			look.Stored = GitNow
		}
	}
	if !ok || slices.ContainsFunc(operands, func(o string) bool { return unreadableWord(o) || strings.Contains(o, ":") && !strings.Contains(o, "{") }) {
		return says
	}
	if sub != "log" { // which passes over what is no commit
		look.Revs = operands
	}
	if sub == "stash" && len(operands) == 0 {
		look.Revs = []string{"stash@{0}"}
	}
	look.Names = withFiles(names, files)
	return says
}

// listable is args without the options that only say how a change looks.
func listable(args []string) (out []string) {
	for _, a := range args {
		switch {
		case a == "--graph":
			out = append(out, "--topo-order") // which it comes with
		case !gitLooksOnly.Get().MatchString(a):
			out = append(out, a)
		}
	}
	return out
}

// twoCommits reports whether operands of git diff are two commits, or a range of them, so that
// the files as they are now have no part in it. What is there in one of dirs is a path.
func twoCommits(operands, dirs []string) bool {
	commits := slices.DeleteFunc(slices.Clone(operands), func(o string) bool {
		return slices.ContainsFunc(dirs, func(dir string) bool { _, err := os.Lstat(filepath.Join(dir, o)); return err == nil })
	})
	return len(commits) > 1 || slices.ContainsFunc(commits, gitRange.Get().MatchString)
}

// withFiles is args with files behind them. Without any an operand may be a file, and git
// finds that out.
func withFiles(args, files []string) []string {
	if len(files) == 0 {
		return args
	}
	return append(append(args, "--"), files...)
}

// revsOf returns the commits that operands name, and whether each names a file or directory
// in one, such as HEAD:main.go, whose path the rules have looked at.
func revsOf(operands []string) (revs []string, inThem bool) {
	inThem = len(operands) > 0
	for _, o := range operands {
		if o == someRange {
			inThem = false
			continue
		}
		rev, path, in := strings.Cut(o, ":")
		if in = in && rev != "" && path != "" && !strings.Contains(rev, "{"); !in {
			rev = o
		}
		inThem = inThem && in
		revs = append(revs, rev)
	}
	return revs, inThem
}

// gitGrepNames are the clusters of short options with which git grep prints no line.
var gitGrepNames = textutil.Lazily(`^-[nirwhHEFGPa]*[lLcq][nirwhHEFGPalLcq]*$|^--(files-with-matches|name-only|files-without-match|count|quiet)$`)

func gitGrep(rest []string) gitSays {
	before, files := cutArgs(rest)
	says := gitSays{prints: true, look: GitLook{Stored: GitHistory}, worktree: true}
	if givesOption(before, "--recurse-submodules") {
		says.look.Stored = GitAnywhere
		return says
	}
	spec := gitReadOnlySubs["grep"].opts
	operands, _, ok := spec.parse(before)
	given := spec.given(before)
	if !givesOption(given, "-e") {
		operands = operands[min(1, len(operands)):] // the first is what it looks for
	}
	switch {
	case !ok, slices.ContainsFunc(operands, func(o string) bool { return strings.Contains(o, ":") && !strings.Contains(o, "{") }):
	case slices.ContainsFunc(given, gitGrepNames.Get().MatchString):
		return gitSays{}
	default:
		says.look.Revs = operands
		plain := slices.DeleteFunc(slices.Clone(before), func(a string) bool { return strings.HasPrefix(a, "--color") })
		says.look.Names = withFiles(append([]string{"grep", "-l", "-z", "--full-name"}, plain...), files)
	}
	return says
}

// given returns the options among args, without the values that some have as a word of their own.
func (s optSpec) given(args []string) (options []string) {
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		if len(args[i]) < 2 || args[i][0] != '-' {
			continue
		}
		options = append(options, args[i])
		if n, ok := s.optionWords(args[i:]); ok {
			i += n - 1
		}
	}
	return options
}

// cutArgs parts args at the "--" behind which only paths stand.
func cutArgs(args []string) (before, after []string) {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i], args[i+1:]
	}
	return args, nil
}

// givesOneOf reports whether args hold one of the long options, or the short one.
func givesOneOf(args, long []string, short string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		name, _, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		return a == "-"+short || strings.HasPrefix(a, "--") && slices.ContainsFunc(long, func(l string) bool { return strings.TrimRight(l, ":") == name })
	})
}
