package agent

import (
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// gitDanger lists long options that run another program, read files outside
// the repository, write files, or point git at other metadata. git accepts
// unique abbreviations, so "--upload-pac" or "--ext" reaches them too.
var gitDanger = []string{
	"exec", "exec-path", "upload-pack", "receive-pack", "config", "config-env", "extcmd",
	"open-files-in-pager", "ext-diff", "textconv", "output", "output-directory", "no-index",
	"template", "separate-git-dir", "git-dir", "work-tree",
}

func gitOpts(short string, long ...string) optSpec {
	s := opts(short, long...)
	s.danger = gitDanger
	return s
}

var (
	gitDiffShort = "pubwRWzaM::C::U::S:G:"
	gitDiffLong  = []string{
		"stat::", "numstat", "shortstat", "dirstat::", "compact-summary", "summary", "name-only", "name-status",
		"cached", "staged", "color::", "no-color", "patch", "no-patch", "unified::", "raw", "text",
		"ignore-space-change", "ignore-all-space", "ignore-blank-lines", "ignore-space-at-eol",
		"word-diff::", "color-words::", "no-ext-diff", "no-textconv", "check", "find-renames::",
		"find-copies::", "no-renames", "minimal", "patience", "histogram", "exit-code", "quiet",
		"diff-filter:", "abbrev::", "full-index", "binary", "no-prefix", "function-context", "merge-base",
	}
	gitLogShort = gitDiffShort + "n:#ig"
	gitLogLong  = slices.Concat(gitDiffLong, gitLogWalk)
	// gitLogWalk are the options of git log that pick commits and say how one is written.
	gitLogWalk = append([]string{"follow"}, gitLogWalkHere...)
	// gitLogWalkHere are those that leave a file its name.
	gitLogWalkHere = []string{
		"oneline", "graph", "decorate::", "no-decorate", "all", "branches::", "tags::", "remotes::",
		"max-count:", "skip:", "since:", "until:", "after:", "before:", "author:", "committer:", "grep:",
		"regexp-ignore-case", "all-match", "invert-grep", "reverse", "first-parent", "merges", "no-merges",
		"format:", "pretty::", "abbrev-commit", "no-abbrev-commit", "date:", "relative-date",
		"topo-order", "date-order", "author-date-order", "left-right", "cherry-pick", "cherry-mark",
		"boundary", "full-history", "simplify-by-decoration", "source", "walk-reflogs", "parents",
		"children", "max-parents:", "min-parents:", "no-walk::", "ancestry-path",
	}
)

// gitReadOnlySubs are the git subcommands that run without asking. Their
// operands (revisions or paths) are all checked as readable paths, which also
// stops "git diff /dev/null /etc/passwd" from turning into --no-index.
var gitReadOnlySubs = map[string]cmdSpec{
	"status": {opts: gitOpts("sbvzu::", "short", "branch", "porcelain::", "long", "verbose", "untracked-files::",
		"ignored::", "ignore-submodules::", "column::", "no-column", "ahead-behind", "no-ahead-behind",
		"renames", "no-renames", "find-renames::", "show-stash")},
	"diff": {opts: gitOpts(gitDiffShort, gitDiffLong...)},
	"log":  {opts: gitOpts(gitLogShort, gitLogLong...)},
	"show": {opts: gitOpts(gitLogShort, gitLogLong...)},
	"rev-parse": {opts: gitOpts("q", "show-toplevel", "abbrev-ref::", "short::", "verify", "git-common-dir",
		"is-inside-work-tree", "is-inside-git-dir", "is-bare-repository", "show-prefix", "show-cdup",
		"symbolic-full-name", "symbolic", "quiet")},
	"ls-files": {opts: gitOpts("cdmoskuzt", "cached", "deleted", "modified", "others", "stage", "killed",
		"unmerged", "exclude-standard", "full-name", "error-unmatch", "directory", "no-empty-directory",
		"deduplicate", "abbrev::", "eol")},
	"branch": {opts: gitOpts("arv", "all", "remotes", "verbose", "show-current", "list", "no-color", "color::",
		"contains::", "merged::", "no-merged::"), noOperands: true},
	"remote": {opts: gitOpts("v", "verbose"), noOperands: true},
	"tag":    {opts: gitOpts("ln::", "list", "sort:", "contains::", "merged::", "no-merged::", "column::", "no-column"), noOperands: true},
	"blame": {opts: gitOpts("bceflMnpstw"+"L:C::", "porcelain", "line-porcelain", "show-email", "show-name", "show-number",
		"date:", "abbrev::", "root")},
	"describe": {opts: gitOpts("", "all", "tags", "always", "long", "dirty::", "broken::", "abbrev::", "exact-match", "first-parent", "match:")},
	"ls-tree":  {opts: gitOpts("drtlz", "name-only", "name-status", "long", "full-name", "full-tree", "abbrev::")},
	"grep": {opts: gitOpts("acEFGhHiIlLnopPqvwW"+"e:m:A:B:C:#", "cached", "untracked", "no-color", "color::", "count", "line-number", "column",
		"ignore-case", "word-regexp", "invert-match", "extended-regexp", "fixed-strings", "perl-regexp", "files-with-matches",
		"name-only", "files-without-match", "only-matching", "show-function", "function-context", "heading", "break", "and", "or", "not",
		"max-count:", "max-depth:", "context:", "after-context:", "before-context:", "all-match", "quiet"), texts: 1, textIn: "-e"},
}

// gitSafeGlobal are the options before the subcommand that an allow rule for
// git covers. -c, -C, --git-dir and the like are not among them.
var gitSafeGlobal = []string{
	"--no-pager", "-P", "--no-optional-locks", "--literal-pathspecs", "--glob-pathspecs",
	"--noglob-pathspecs", "--icase-pathspecs", "--no-replace-objects", "--no-advice",
}

// stashIsShared is why an agent in a worktree that kode made may not use git stash. Agents run
// "git stash; test; git stash pop" to see whether a test failed before their change. Without a
// change the first does nothing, and the last took what the user had put away, which went with
// the worktree.
const stashIsShared = "all worktrees of a repository have one git stash, and this could take away what the user has put there. Put your changes aside with git diff > \"$TMPDIR/mine.patch\" and git checkout -- ., and take them back with git apply \"$TMPDIR/mine.patch\""

// changesStash reports whether a command of prog, or of a script that it gives to a shell, puts
// something into the stash or takes something out.
func changesStash(prog *syntax.File, depth int) bool {
	found := anyCommand(prog, func(name string, args []string) bool {
		at := slices.Index(args, "stash")
		return name == "git" && gitVerb(args) == "stash" && (at+1 == len(args) || !slices.Contains([]string{"list", "show", "create"}, args[at+1]))
	})
	syntax.Walk(prog, func(n syntax.Node) bool {
		if st, ok := n.(*syntax.Stmt); ok && !found && depth < maxShellDepth {
			if script, _, is, readable := shellString(st); is && readable {
				inner, err := parseShell(script)
				found = err == nil && changesStash(inner, depth+1)
			}
		}
		return !found
	})
	return found
}

// gitRunHere is argv without "-C ." after git, which changes nothing.
func gitRunHere(argv []string) []string {
	if len(argv) > 3 && normCmd(argv[0]) == "git" && argv[1] == "-C" && argv[2] == "." {
		return slices.Concat(argv[:1], argv[3:])
	}
	return argv
}

func gitSubcommand(args []string) (int, bool) {
	i := 0
	for i < len(args) && slices.Contains(gitSafeGlobal, args[i]) {
		i++
	}
	return i, i < len(args) && !strings.HasPrefix(args[i], "-")
}

func isGitReadOnly(args []string) bool {
	i, ok := gitSubcommand(args)
	if !ok {
		return len(args) == i
	}
	_, ro := gitReadOnlySubs[args[i]]
	return ro
}

func (e *evaluation) gitReadOnlyOK(args []string) (int, bool) {
	i, ok := gitSubcommand(args)
	if !ok {
		return 0, false
	}
	spec, ok := gitReadOnlySubs[args[i]]
	if !ok {
		return 0, false
	}
	return e.specOK(spec, args[i+1:])
}

// gitDangerShort maps subcommands to short options that run a program or read
// a file: -O opens a pager or reads an order file, -x runs a command, -u names
// the remote upload-pack program, and clone -c sets configuration.
var gitDangerShort = map[string]string{
	"diff": "O", "log": "O", "show": "O", "whatchanged": "O", "grep": "O", "format-patch": "O",
	"diff-tree": "O", "diff-index": "O", "diff-files": "O",
	"rebase": "x", "difftool": "x",
	"clone": "uc", "fetch": "u", "ls-remote": "u", "pull": "u", "push": "u", "archive": "u",
}

// requiresApprovalSuffix ends the reason of gitRisk: the use is one that an
// allow rule for git must not cover, so it asks.
const requiresApprovalSuffix = " requires approval"

// gitRisk names a git use that an allow rule for git must not cover.
func gitRisk(args []string) string {
	i, ok := gitSubcommand(args)
	if i < len(args) && !ok {
		return "git option " + args[i] + requiresApprovalSuffix
	}
	if !ok {
		return ""
	}
	sub, rest := args[i], args[i+1:]
	positional := func(word string) bool {
		return slices.ContainsFunc(rest, func(a string) bool { return a == word })
	}
	switch {
	case sub == "mergetool" || sub == "filter-branch":
		return "git " + sub + " runs configured programs"
	case sub == "config" && !gitConfigReadOnly(rest):
		return "git config changes configuration"
	case sub == "submodule" && positional("foreach"):
		return "git submodule foreach runs a command"
	case sub == "bisect" && positional("run"):
		return "git bisect run runs a command"
	}
	for j, a := range rest {
		switch {
		case a == "--":
			return ""
		case strings.HasPrefix(a, "--"):
			name, _, _ := strings.Cut(a[2:], "=")
			if name != "" && name != "text" && hasLongPrefix(gitDanger, name) ||
				sub == "archive" && name != "" && strings.HasPrefix("remote", name) {
				return "git " + sub + " " + a + requiresApprovalSuffix
			}
		case len(a) > 1 && a[0] == '-':
			if strings.ContainsAny(a[1:], gitDangerShort[sub]) {
				return "git " + sub + " " + a + requiresApprovalSuffix
			}
			if a == "-c" && j+1 < len(rest) && strings.Contains(rest[j+1], "=") ||
				strings.HasPrefix(a, "-c") && strings.Contains(a, "=") {
				return "git -c sets configuration"
			}
		}
	}
	return ""
}

// gitConfigReadOnly accepts only reads: --get, --get-all, --get-regexp,
// --list, or the get and list subcommands, with output modifiers.
func gitConfigReadOnly(args []string) bool {
	read := false
	positionals := 0
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			switch a {
			case "--get", "--get-all", "--get-regexp", "--list", "-l":
				read = true
			case "--show-origin", "--show-scope", "--local", "--global", "--system", "-z", "--null",
				"--name-only", "--includes", "--no-includes", "--all", "--regexp":
			default:
				return false
			}
			continue
		}
		if positionals == 0 && (a == "get" || a == "list") {
			read = true
		}
		positionals++
	}
	return read && positionals <= 3
}
