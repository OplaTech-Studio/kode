package agent

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Bounds narrow where one agent works, below what the session allows.
type Bounds struct {
	// Owns are the only paths its file tools may change, relative to its
	// worktree: a file, a directory with all below it, or a pattern in which *
	// stands for a part of a name and ** for any directories. An empty list
	// lets it change nothing, and nil everything there.
	Owns []string
	// Forbidden are paths, written like those of deny_paths, that it may
	// neither read nor change.
	Forbidden []string
}

// MayChange reports whether rel, a slash path, is one of the paths owned.
func (b Bounds) MayChange(rel string) bool {
	return b.Owns == nil || slices.ContainsFunc(b.Owns, func(owned string) bool {
		owned = path.Clean(owned)
		if _, ok := pathguard.LexicalRel(owned, path.Clean(rel)); ok {
			return true // also a name with brackets, as some web frameworks have
		}
		return textutil.MatchSegments(textutil.PathSegments(owned), textutil.PathSegments(rel), func(pat, name string) bool {
			ok, err := path.Match(pat, name)
			return pat == name || ok && err == nil
		})
	})
}

// WithBounds returns a copy of a sub-agent Authorizer that keeps to b too.
func (a *Authorizer) WithBounds(b Bounds) *Authorizer {
	if a == nil {
		return nil
	}
	c := *a
	c.bounds = b
	return &c
}

// OutOfBounds returns why the agent may not change rel, whatever the mode is, or
// "".
func (a *Authorizer) OutOfBounds(rel string) string {
	if a == nil {
		return ""
	}
	if dec, reason := a.CheckRead(rel); dec == DecisionDeny && len(a.bounds.Forbidden) > 0 {
		return reason
	}
	if a.bounds.MayChange(rel) {
		return ""
	}
	owned := strings.Join(a.bounds.Owns, ", ")
	return fmt.Sprintf("%s is not among the paths you own (%s); leave it to its owner or ask the lead of the team", rel, cmp.Or(owned, "none"))
}
