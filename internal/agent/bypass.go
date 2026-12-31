package agent

import (
	"fmt"
	"path/filepath"
	"regexp"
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

// unasked is the plan for a command in ModeBypass that no rule forbids.
func (e *evaluation) unasked(prog *syntax.File, home string) ShellPlan {
	reason := e.asked
	if place := wipes(prog, home); reason == "" && place != "" {
		reason = fmt.Sprintf("it deletes %s with all that is in it", place)
	}
	if reason != "" {
		return ShellPlan{Decision: DecisionAsk, Reason: reason, NeedsNetwork: true}
	}
	return ShellPlan{Decision: DecisionAllow, NeedsNetwork: true}
}

// homeWord is how a command names the home of the user at the start of a word.
var homeWord = regexp.MustCompile(`^(?:~|\$HOME|\$\{HOME\})(/|$)`)

// wipes is the root, a directory right below it, or the home of the user, when a command of
// prog deletes that whole place: the one mistake after which nothing is left to ask about.
//
// ponytail: it reads the words of rm as they stand, not a variable or a cd before it. Trace
// those once such a deletion has happened.
func wipes(prog *syntax.File, home string) (place string) {
	syntax.Walk(prog, func(n syntax.Node) bool {
		call, ok := n.(*syntax.CallExpr)
		if !ok || place != "" {
			return place == ""
		}
		words := make([]string, len(call.Args))
		for i, w := range call.Args {
			words[i] = asWritten(w)
		}
		for len(words) > 0 && !deleters[normCmd(words[0])] {
			words, _ = unwrapLiberal(words)
		}
		for _, word := range words[min(1, len(words)):] {
			if p := strings.TrimSuffix(homeWord.ReplaceAllString(word, home+"$1"), "/*"); filepath.IsAbs(p) || strings.HasSuffix(word, "/*") && p == "" {
				p = filepath.Clean("/" + p)
				if filepath.Dir(p) == "/" || pathguard.LexicallyWithin(p, home) {
					place = word
				}
			}
		}
		return place == ""
	})
	return place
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
