package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// look is what a person can stop being asked about when it runs outside the sandbox: the
// commands of one client that only show something, and the options that change neither what
// it runs, nor which files it reads, nor where it sends the user's key.
type look struct {
	lead  optSpec // the options that may stand before the command
	words int     // how many words name a command, such as 2 for "pr list"
	kinds []string
	opts  optSpec
}

// looks is closed: what is not in it, or is written in another way, is asked about each time.
//
// ponytail: no aws, gcloud or az, whose commands are too many to list. Add those that only
// show something once someone needs them.
var looks = map[string]look{
	"kubectl": {opts("n:", "namespace:", "context:"), 1, []string{"get", "describe", "logs", "top"}, opts("Awpn:o:l:c:", "all-namespaces", "watch", "previous", "no-headers", "show-labels",
		"timestamps", "all-containers", "namespace:", "output:", "selector:", "container:", "context:", "tail:", "since:", "sort-by:", "field-selector:")},
	// Other forms of its output hold the values of a release, and so its keys.
	"helm": {opts("n:", "namespace:", "kube-context:"), 1, []string{"list", "status", "history"}, opts("Aan:", "all-namespaces", "all", "namespace:", "kube-context:", "max:")},
	"gh": {opts(""), 2, []string{
		"pr list", "pr view", "pr diff", "pr checks", "pr status", "issue list", "issue view", "issue status",
		"run list", "run view", "release list", "release view", // not repo view, which takes the name of a server
	}, opts("cL:s:l:", "comments", "log", "log-failed", "verbose", "limit:", "state:", "label:", "json:")},
	"docker": {
		opts(""), 1,
		[]string{"ps", "images", "logs", "stats", "top", "port", "version", "info"},
		opts("aqtn:", "all", "quiet", "no-trunc", "no-stream", "timestamps", "tail:", "since:", "until:", "format:"),
	},
}

var (
	// filters are commands behind such a one that read what it prints, and no file.
	filters = regexp.MustCompile(`^(?:(?:head|tail)(?:\x00-(?:\d+|[nc]\x00?\d+))*|wc(?:\x00-[clmw]+)*|grep(?:\x00-[EFcinovwx]+)*\x00[^\x00-][^\x00]*)$`)
	// outputForms are how kubectl may write; the others can read a file.
	outputForms = []string{"wide", "name", "json", "yaml"}
	printsKeys  = regexp.MustCompile(`(?i)secret|token|credential|password`)
)

// Outside tells of a command that is to run outside the OS sandbox. kinds are those, such as
// "kubectl get", for which the user can say once that all such commands may in this session,
// and agreed is that they have and that this one is as plain as they expect. Only what a
// person said counts for it, never a rule that allows: those were written for commands that
// the sandbox holds. A rule that asks, and plan mode, have the person asked each time.
func (a *Authorizer) Outside(command string) (kinds []string, agreed bool) {
	if a.readOnly || a.Mode() == ModePlan {
		return nil, false
	}
	var e *evaluation
	plan := a.evaluate(command, func(own *evaluation) { own.mode, own.allow, e = ModeDefault, nil, own })
	prog, err := parseShell(command)
	if err != nil || plan.Decision != DecisionAsk || !plan.CanPersistPrefix || e == nil || e.asked != "" {
		return nil, false
	}
	leaves, compound := splitLeaves(prog)
	if compound {
		return nil, false
	}
	plain := true
	for i, leaf := range leaves {
		words, ok := plainWords(leaf)
		if ok && i > 0 && filters.MatchString(strings.Join(words, "\x00")) {
			continue
		}
		kind, asExpected := "", false
		if ok {
			kind, asExpected = a.look(words)
		}
		if kind == "" {
			return nil, false
		}
		plain = plain && asExpected
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	kinds = slices.Compact(kinds)
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return kinds, plain && !slices.ContainsFunc(kinds, func(k string) bool { return !slices.Contains(a.session.outside, k) })
}

// plainWords are the words of a leaf that is one simple command and nothing else.
func plainWords(leaf *syntax.Stmt) ([]string, bool) {
	call, ok := leaf.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) > 0 || len(call.Args) == 0 || leaf.Background || leaf.Negated || leaf.Coprocess || !safeRedirs(leaf) {
		return nil, false
	}
	return extractSafeArgv(call.Args)
}

// AllowOutside lets commands of these kinds run outside the sandbox until the session ends,
// because a person said so. It is written nowhere.
func (a *Authorizer) AllowOutside(kinds []string) error {
	if a.readOnly {
		return ErrSubagentCannotWidenPolicy
	}
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	a.session.outside = append(slices.Clip(a.session.outside), kinds...)
	return nil
}

// OutsideKinds are the kinds that a person has agreed to, in order.
func (a *Authorizer) OutsideKinds() []string {
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return slices.Compact(slices.Sorted(slices.Values(a.session.outside)))
}

// TakeBackOutside has kode ask again about commands of kind.
func (a *Authorizer) TakeBackOutside(kind string) {
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	a.session.outside = slices.DeleteFunc(slices.Clone(a.session.outside), func(k string) bool { return k == kind })
}

// StaysInside reports whether the sandbox holds the commands of this agent whatever the user
// says of others: its bounds promise that it reaches no network or no forbidden path.
func (a *Authorizer) StaysInside() bool {
	return a.bounds.NoNetwork || len(a.bounds.Forbidden) > 0
}

// look is the kind of the command that words are, such as "kubectl get" for "kubectl -n web
// get pods", or "" when it is none of looks. What the command is has to come first: a
// client that does not know an option in front of it takes the next word for its value, so
// "gh pr -c list close 5" closes. plain says that the words name neither an address nor a
// place on this machine, nor a key: a file that the command reads may be of the agent's
// making.
func (a *Authorizer) look(words []string) (kind string, plain bool) {
	l, known := looks[words[0]]
	lead, ok := l.lead.leading(words[1:])
	rest := words[min(len(words), 1+lead):]
	if !known || !ok || len(rest) < l.words {
		return "", false
	}
	kind = strings.Join(rest[:l.words], " ")
	if _, _, ok = l.opts.parse(rest[l.words:]); !ok || !slices.Contains(l.kinds, kind) {
		return "", false
	}
	plain = words[0] != "gh" || a.hasRepo() // it asks git here which repository this is
	for i, word := range words[1:] {
		plain = plain && a.isPlain(words[i], word)
	}
	return words[0] + " " + kind, plain
}

// isPlain reports whether word, behind before, is an option without a value, or says nothing
// but a name.
func (a *Authorizer) isPlain(before, word string) bool {
	name, value, joined := strings.Cut(word, "=")
	switch {
	case !strings.HasPrefix(word, "-"):
		name, value = before, word
	case !strings.HasPrefix(word, "--"):
		return len(word) == 2 // its value stands alone, where it is looked at
	case !joined:
		return word != "--"
	}
	if (name == "-o" || name == "--output") && !slices.Contains(outputForms, value) {
		return false
	}
	return !printsKeys.MatchString(value) && filepath.IsLocal(value) && !strings.HasPrefix(value, "~") && !strings.HasPrefix(value, "@") &&
		!strings.Contains(value, "://") && !strings.Contains(value, "=/") && !a.leadsToFile(value)
}

// leadsToFile reports whether word, as a path from the root of the worktree, is something
// there or goes through a link.
func (a *Authorizer) leadsToFile(word string) bool {
	at := a.worktreeRoot
	for part := range strings.SplitSeq(word, "/") {
		at = filepath.Join(at, part)
		info, err := os.Lstat(at)
		if err != nil {
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return true
}

// hasRepo reports whether the worktree has a .git of its own, which no tool of the agent can
// write. In a directory without one, or with an empty one, git would take files of the agent
// for a repository.
func (a *Authorizer) hasRepo() bool {
	git := filepath.Join(a.worktreeRoot, ".git")
	if info, err := os.Lstat(git); err == nil && info.Mode().IsRegular() {
		return info.Size() > 0 // of a linked worktree
	}
	_, err := os.Lstat(filepath.Join(git, "HEAD"))
	return err == nil
}

// unlessUnheld is v, which allows a command, unless the user has turned the sandbox off and
// only that made it harmless. A repository of the agent's making could have git run a
// program, and what deny_paths names is hidden from no one then.
func (e *evaluation) unlessUnheld(cmd string, args []string, v leafVerdict) leafVerdict {
	switch {
	case !e.unheld:
		return v
	case (cmd == "git" || cmd == "go") && (e.elsewhere || e.strayGit): // go asks git for the version
		return unsafeVerdict("without the sandbox, " + cmd + " may run a program that the files there name")
	case len(e.denyPaths) > 0 && (readsUnseen(cmd, args) || pathMutators[cmd]), e.paths.reachesSecrets(cmd, args):
		return unsafeVerdict("without the sandbox, it may print files that the user keeps closed, or give them another name")
	}
	return v
}

// readsUnseen reports whether a command that only reads prints files that it does not name.
func readsUnseen(cmd string, args []string) bool {
	switch cmd {
	case "rg":
		return true
	case "grep", "egrep", "fgrep":
		return slices.ContainsFunc(args, func(a string) bool {
			long := strings.HasPrefix(a, "--")
			return long && (strings.HasPrefix(a, "--r") || strings.HasPrefix(a, "--d")) || !long && strings.HasPrefix(a, "-") && strings.ContainsAny(a, "rRd")
		})
	case "git":
		verb := gitVerb(args)
		return slices.Contains([]string{"show", "log", "diff", "grep", "blame", "stash", "whatchanged"}, verb) ||
			verb == "status" && slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") && strings.Contains(a, "v") })
	}
	return false
}

// clients are programs that do nothing without a sign-in or a service of the user.
var clients = []string{"gh", "glab", "ssh", "scp", "sftp", "kubectl", "helm", "docker", "aws", "gcloud", "az"}

// SignsIn reports whether a command of command needs a sign-in or a service of the user,
// which the sandbox hides. It goes by what would run, not by the text: the message of a
// commit may well begin a line with docker.
func SignsIn(command string) bool {
	prog, err := parseShell(command)
	if err != nil {
		return false
	}
	return anyCommand(prog, func(name string, args []string) bool {
		return slices.Contains(clients, name) || name == "git" && gitVerb(args) == "push"
	})
}

// anyCommand reports whether is holds for one of the calls of prog, or for a command that one
// of them wraps. A word that kode cannot read is "".
func anyCommand(prog *syntax.File, is func(name string, args []string) bool) bool {
	return anyCall(prog, func(call *syntax.CallExpr) (found bool) {
		words := make([]string, len(call.Args))
		for i, w := range call.Args {
			words[i], _ = safeArgvWord(w)
		}
		for len(words) > 0 && !found {
			found = is(normCmd(words[0]), words[1:])
			words, _ = unwrapLiberal(words) // none when it wraps no other command
		}
		return found
	})
}

// gitVerb is what git is to do, behind any options that come before it.
func gitVerb(args []string) string {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-C" || args[i] == "-c":
			i++ // its value
		case !strings.HasPrefix(args[i], "-"):
			return args[i]
		}
	}
	return ""
}
