package agent

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// Bounds narrow what one agent of several may do, below what the session
// allows. The zero value narrows nothing.
type Bounds struct {
	// Refuse says why the file tools may not change a path, which is relative to
	// the agent's worktree and has slashes, or returns "".
	Refuse func(rel string) string
	// Forbidden are paths, written like those of deny_paths, that the agent may
	// neither read nor change.
	Forbidden []string
	// Mode is a permission mode of its own, for work that the user has approved
	// in that mode and that goes on whatever the session is switched to. Without
	// one the agent works in the mode of the session.
	Mode *OwnMode
	// NoNetwork keeps its commands and tools from the network, whoever would
	// allow it.
	NoNetwork bool
	// Approved is what the user has approved for its work, in words. Said returns
	// it with what the user typed.
	Approved string
}

// OwnMode is the permission mode of agents that do not follow the session.
type OwnMode struct {
	mu   sync.RWMutex
	mode Mode
}

// NewOwnMode begins with mode. Only what the user has chosen belongs there.
func NewOwnMode(mode Mode) *OwnMode { return &OwnMode{mode: mode} }

// Mode is the one of now.
func (m *OwnMode) Mode() Mode { return m.get() }

func (m *OwnMode) get() Mode {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mode
}

func (m *OwnMode) acceptEdits() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mode == ModeDefault {
		m.mode = ModeAcceptEdits
	}
}

// OutOfBounds is part of every refusal that comes from the bounds of an agent.
const OutOfBounds = "outside of what this agent may touch"

// OwnedOnly refuses a change of any path that owns does not cover: a file, a
// directory with all below it, or a pattern in which * and ? stand for parts of
// a name and ** for any directories.
func OwnedOnly(owns []string) func(rel string) string {
	return func(rel string) string {
		if slices.ContainsFunc(owns, func(owned string) bool { return textutil.CoversPath(owned, rel) }) {
			return ""
		}
		return fmt.Sprintf("%s is not among the paths it owns (%s)", rel, cmp.Or(strings.Join(owns, ", "), "none"))
	}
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

// ChangeOutOfBounds returns why the agent may not change rel, whatever the mode
// is, or "".
func (a *Authorizer) ChangeOutOfBounds(rel string) string {
	if a == nil {
		return ""
	}
	if why := a.forbidden(rel); why != "" {
		return why
	}
	if a.bounds.Refuse == nil {
		return ""
	}
	if why := a.bounds.Refuse(rel); why != "" {
		return OutOfBounds + ": " + why
	}
	return ""
}

// forbidden returns why the agent may not touch a path at all, or "".
func (a *Authorizer) forbidden(target string) string {
	if len(a.bounds.Forbidden) == 0 || a.readDenial(target, a.bounds.Forbidden, nil) == "" {
		return ""
	}
	return fmt.Sprintf("%s: %s is forbidden", OutOfBounds, target)
}

// ForbiddenPaths are the forbidden paths of the agent, as they were given.
func (a *Authorizer) ForbiddenPaths() []string {
	if a == nil {
		return nil
	}
	return a.bounds.Forbidden
}

// keepInBounds denies what a person would be asked for although the bounds
// forbid it, whoever would allow it.
func (a *Authorizer) keepInBounds(plan *ShellPlan) {
	if why := a.offline(); plan.NeedsNetwork && why != "" {
		*plan = ShellPlan{Decision: DecisionDeny, Reason: why}
	} else if plan.Decision == DecisionAsk && strings.Contains(plan.Reason, OutOfBounds) {
		*plan = ShellPlan{Decision: DecisionDeny, Reason: plan.Reason}
	}
}

// WithNetwork is the plan for a command whose caller says that it needs the
// network, where the command does not show it. It is asked about, which may be
// the second model, so what deny_paths forbids stays hidden as it was.
func (a *Authorizer) WithNetwork(plan ShellPlan) ShellPlan {
	if plan.Decision == DecisionDeny || plan.NeedsNetwork {
		return plan
	}
	reason := "it asks for network access"
	if plan.Decision == DecisionAsk {
		reason = plan.Reason + "; " + reason
	}
	plan = ShellPlan{
		Decision: DecisionAsk, Reason: reason, NeedsNetwork: true,
		HideDenied: plan.HideDenied, Unseen: plan.Unseen, GitLooks: plan.GitLooks, GitAlone: plan.GitAlone, ChangesPrograms: plan.ChangesPrograms,
	}
	a.keepInBounds(&plan)
	return plan
}

// DeniedPaths are the paths that the user's rules keep all agents from reading.
func (a *Authorizer) DeniedPaths() []string {
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return slices.Clone(a.session.denyPaths)
}

// offline returns why the agent may not use the network, or "".
func (a *Authorizer) offline() string {
	if a.bounds.NoNetwork {
		return OutOfBounds + ": it has no network access"
	}
	return ""
}
