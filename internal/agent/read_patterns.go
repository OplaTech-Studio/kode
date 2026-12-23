package agent

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

// maxReadPatterns bounds what one rule, which a repository can write, expands
// to.
const maxReadPatterns = 128

// braceListRe matches an innermost brace list; braces without a comma are part
// of a name.
var braceListRe = regexp.MustCompile(`\{([^{}]*,[^{}]*)\}`)

// expandBraces gives the alternatives pat lists in braces. ok is false, and pat
// is returned as written, when there are too many.
func expandBraces(pat string) (out []string, ok bool) {
	queue := []string{pat}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		m := braceListRe.FindStringSubmatchIndex(p)
		if m == nil {
			out = append(out, p)
			continue
		}
		alternatives := strings.Split(p[m[2]:m[3]], ",")
		if len(out)+len(queue)+len(alternatives) > maxReadPatterns {
			return []string{pat}, false
		}
		for _, alt := range alternatives {
			queue = append(queue, p[:m[0]]+alt+p[m[1]:])
		}
	}
	return out, true
}

// readPatterns gives the patterns a read rule stands for: braces list
// alternatives, "[!" opens a negated class, and brackets can be part of a name,
// as in "pages/[id].tsx".
func readPatterns(pat string) []string {
	if !strings.ContainsAny(pat, "{[") {
		return []string{pat}
	}
	alternatives, _ := expandBraces(pat)
	if len(alternatives) > 1 {
		alternatives = append(alternatives, pat) // braces can be part of a name
	}
	var out []string
	for _, p := range alternatives {
		// "[!a]" is read negated: Go takes its "!" for a letter.
		out = append(out, strings.ReplaceAll(p, "[!", "[^"))
		if strings.Contains(p, "[") {
			out = append(out, strings.ReplaceAll(p, "[", `\[`))
		}
	}
	return out
}

// expandHome replaces a rule's leading "~" or "$HOME" with the home directory.
func (a *Authorizer) expandHome(rule string) string {
	p := strings.Trim(strings.TrimSpace(rule), `"'`)
	for _, prefix := range []string{"~", "$HOME", "${HOME}"} {
		if rest, ok := strings.CutPrefix(p, prefix); ok && (rest == "" || rest[0] == '/') {
			return a.userHome + rest
		}
	}
	return rule
}

// RuleWarnings names the read rules that cover less than they seem to, for the
// user to see at startup.
func (a *Authorizer) RuleWarnings() []string {
	a.session.mu.RLock()
	patterns := slices.Clone(a.session.denyPaths)
	denyRules := a.session.denyRules
	a.session.mu.RUnlock()
	matchReadDenyCommandRules("", denyRules, func(pat string) bool {
		patterns = append(patterns, pat)
		return false
	})

	var out []string
	for _, rule := range patterns {
		if why := a.readRuleFault(rule); why != "" {
			warning := fmt.Sprintf("deny rule %q %s", rule, why)
			if !slices.Contains(out, warning) {
				out = append(out, warning)
			}
		}
	}
	return out
}

// readRuleFault says why rule covers less than it seems to, or "".
func (a *Authorizer) readRuleFault(rule string) string {
	p := filepath.ToSlash(strings.Trim(strings.TrimSpace(a.expandHome(rule)), `"'`))
	if _, ok := expandBraces(p); !ok {
		return "has too many brace alternatives: it only covers a file of exactly that name"
	}
	for _, seg := range strings.Split(p, "/") {
		// Brackets that pair up can be a name, as in "[user-]".
		if _, err := path.Match(seg, ""); err != nil && strings.Count(seg, "[") != strings.Count(seg, "]") {
			return "is not a valid glob: it only covers a file of exactly that name"
		}
	}
	for _, suffix := range []string{"/**", "/*"} {
		p = strings.TrimSuffix(p, suffix)
	}
	if strings.HasPrefix(rule, "/") && p == "" {
		p = "/"
	}
	// A rule such as <root>/** is anchored to the root and covers it.
	if filepath.IsAbs(p) && a.session.anchor(a.expandHome(rule)) == "" && a.atOrAboveRoot(p) {
		return "names the workspace or a directory above it, so it covers no file in the workspace: write paths relative to the workspace root"
	}
	return ""
}

// atOrAboveRoot reports that the directory p is the workspace root or holds it.
func (a *Authorizer) atOrAboveRoot(p string) bool {
	info, err := os.Stat(p)
	if err != nil || a.session.root == nil {
		return false
	}
	if os.SameFile(info, a.session.root) {
		return true
	}
	_, below := pathguard.BelowByIdentity(info, a.worktreeRoot)
	return below
}
