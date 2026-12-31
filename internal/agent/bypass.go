package agent

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// ModeBypass runs everything without asking anybody, a person or a model, and without the
// sandbox, as --dangerously-skip-permissions of Claude Code does. What the user forbids
// with a deny rule stays forbidden, and what they want to be asked about is asked. Only the
// user can turn it on: no project, no model and no hook.
const ModeBypass Mode = "bypassPermissions"

// GoesAlone reports whether the work goes on in mode m without a person who answers.
func (m Mode) GoesAlone() bool { return m == ModeAuto || m == ModeBypass }

// Bypasses reports whether nothing is asked about what this agent does, see ModeBypass.
func (a *Authorizer) Bypasses() bool {
	if a == nil {
		return false
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return a.modeLocked() == ModeBypass
}

// unasked is the plan for a command in ModeBypass that no rule forbids. near is why a deny
// rule may forbid it: a near match, and a path of deny_paths that it names, are asked
// about, but not each word that kode cannot read.
func (e *evaluation) unasked(prog *syntax.File, near, home string) ShellPlan {
	reason := e.asked
	if reason == "" && !pathsUnclear[near] && !unreadable[near] {
		reason = near
	}
	if reason == "" && e.nearAsk {
		reason = "it may match an ask rule"
	}
	if place := wipes(prog, home, 0); reason == "" && place != "" {
		reason = fmt.Sprintf("it deletes %s with all that is in it", place)
	}
	if reason != "" {
		return ShellPlan{Decision: DecisionAsk, Reason: reason, NeedsNetwork: true}
	}
	return ShellPlan{Decision: DecisionAllow, NeedsNetwork: true}
}

var (
	// homeWord is how a command names the home of the user at the start of a word, and
	// allBelow how it names all that is in a directory at the end of one.
	homeWord = regexp.MustCompile(`^(?:~|\$HOME|\$\{HOME[^}]*\})(/|$)`)
	allBelow = regexp.MustCompile(`(?:/+[*?.{},]*)+$`)
)

// wipes is the root, a directory right below it, or the home of the user, when a command of
// prog deletes that whole place: the one mistake after which nothing is left to ask about.
//
// ponytail: it reads the words as they stand, not another variable, a cd before them or what
// a pipe brings to a shell. Trace those once such a deletion has happened.
func wipes(prog *syntax.File, home string, depth int) (place string) {
	syntax.Walk(prog, func(n syntax.Node) bool {
		if place != "" {
			return false
		}
		if st, ok := n.(*syntax.Stmt); ok && depth < maxShellDepth {
			if script, _, found, _ := shellString(st); found {
				if sub, err := parseShell(script); err == nil {
					place = wipes(sub, home, depth+1)
				}
			}
		}
		if call, ok := n.(*syntax.CallExpr); ok && place == "" {
			place = wipedBy(call, home)
		}
		return place == ""
	})
	return place
}

func wipedBy(call *syntax.CallExpr, home string) string {
	words := make([]string, len(call.Args))
	for i, w := range call.Args {
		words[i] = asWritten(w)
	}
	deletes := func(words []string) bool {
		return deleters[normCmd(words[0])] || normCmd(words[0]) == "find" && slices.ContainsFunc(words, func(w string) bool { return w == "-delete" || deleters[normCmd(w)] })
	}
	for len(words) > 0 && !deletes(words) {
		words, _ = unwrapLiberal(words)
	}
	for _, word := range words[min(1, len(words)):] {
		if isWholePlace(word, home) {
			return word
		}
	}
	return ""
}

// isWholePlace reports whether a word names the root, a directory right below it, or the
// home of the user.
func isWholePlace(word, home string) bool {
	p := homeWord.ReplaceAllString(word, home+"$1")
	if !filepath.IsAbs(p) {
		return false
	}
	p = filepath.Clean("/" + allBelow.ReplaceAllString(p, ""))
	return filepath.Dir(p) == "/" || pathguard.LexicallyWithin(p, home)
}

// asWritten is the text of w without its quotes, with a variable as it stands there.
func asWritten(w *syntax.Word) string {
	if text, ok := literalText(w); ok {
		return text
	}
	var sb strings.Builder
	if syntax.NewPrinter().Print(&sb, w) != nil {
		return ""
	}
	return strings.NewReplacer(`"`, "", `'`, "").Replace(sb.String())
}
