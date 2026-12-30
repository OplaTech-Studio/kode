package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// oftenOutside are the programs whose commands a person can stop being asked about when
// they run outside the sandbox: clients of a service that run no code of the project. The
// number is how many words say what one does, such as 3 for "gh pr list". ssh takes commands
// for this machine in its options, docker run mounts all of it, and what make or npm do, the
// agent writes itself: those are asked about each time.
var oftenOutside = map[string]int{"kubectl": 2, "helm": 2, "gh": 3, "glab": 3, "aws": 3, "gcloud": 4, "az": 4, "docker": 2}

var (
	// dockerLooks are the commands of docker that only show something.
	dockerLooks = []string{"ps", "images", "logs", "inspect", "info", "version", "stats", "top", "port"}
	// plainOptions change what such a command shows, and neither where it sends the user's
	// key nor what it runs. With any other option it is asked about again.
	plainOptions = []string{
		"-A", "--all-namespaces", "-n", "--namespace", "-o", "--output", "-l", "--selector", "-w", "--watch", "--tail", "--since", "--follow",
		"-c", "--container", "--previous", "--no-headers", "--show-labels", "--sort-by", "--context", "-a", "--all", "--limit", "--state", "--json",
		"--region", "--profile", "--query", "--project", "--format",
	}
	// leadingOptions may stand before what a command does, each with its value.
	leadingOptions = []string{"-n", "--namespace", "--context", "--region", "--profile", "--project"}

	// What deletes is asked about each time, and so is what may print a key to the model.
	deletes    = regexp.MustCompile(`(?i)delete|remove|destroy|uninstall|terminate|purge|prune|drain|\brm\b`)
	printsKeys = regexp.MustCompile(`(?i)secret|token|credential|password`)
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
	if err != nil || plan.Decision != DecisionAsk || !plan.CanPersistPrefix || e == nil || e.asked != "" ||
		slices.ContainsFunc(plan.PersistPrefixes, func(p string) bool { return oftenOutside[strings.Fields(p)[0]] == 0 }) {
		return nil, false
	}
	plain := true
	syntax.Walk(prog, func(n syntax.Node) bool {
		if call, ok := n.(*syntax.CallExpr); ok && len(call.Args) > 0 {
			if words, literal := extractSafeArgv(call.Args); literal && oftenOutside[words[0]] > 0 {
				kind := kindOf(words)
				plain = plain && a.isPlain(words)
				kinds = append(kinds, kind)
			}
		}
		return true
	})
	if len(kinds) == 0 || slices.Contains(kinds, "") {
		return nil, false
	}
	slices.Sort(kinds)
	kinds = slices.Compact(kinds)
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return kinds, plain && !slices.ContainsFunc(kinds, func(k string) bool { return !slices.Contains(a.session.outside, k) })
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

// kindOf is what a command of a program in oftenOutside does, such as "kubectl get" for
// "kubectl -n web get pods", or "" when that cannot be told.
func kindOf(words []string) string {
	kind, rest := words[:1:1], words[1:]
	for len(rest) > 1 && slices.Contains(leadingOptions, rest[0]) {
		rest = rest[2:]
	}
	for len(rest) > 0 && len(kind) < oftenOutside[words[0]] && !strings.HasPrefix(rest[0], "-") {
		kind, rest = append(kind, rest[0]), rest[1:]
	}
	name := strings.Join(kind, " ")
	if len(kind) == 1 || deletes.MatchString(name) || words[0] == "docker" && !slices.Contains(dockerLooks, kind[1]) {
		return ""
	}
	return name
}

// isPlain reports whether words have only plain options, and name neither an address nor a
// place on this machine, nor a key: a file that such a command reads may be of the agent's
// making, and one that it writes may be anywhere.
func (a *Authorizer) isPlain(words []string) bool {
	return !slices.ContainsFunc(words[1:], func(word string) bool {
		if strings.HasPrefix(word, "-") {
			name, _, _ := strings.Cut(word, "=")
			return !slices.Contains(plainOptions, name)
		}
		return printsKeys.MatchString(word) || !filepath.IsLocal(word) || strings.HasPrefix(word, "~") || strings.HasPrefix(word, "@") || strings.Contains(word, "://") || a.leadsToFile(word)
	})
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
