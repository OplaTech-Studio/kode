// Package agent implements permission enforcement, frozen prompt construction,
// context token budgeting, the ReAct tool loop, and sub-agent isolation.
package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/SangTran-127/kode/internal/config"
)

const maxPersistableSubcommands = 5

// ErrSubagentCannotWidenPolicy is returned when a narrowed child Authorizer attempts
// to persist allow rules or widen session permissions.
var ErrSubagentCannotWidenPolicy = errors.New("sub-agent policy is read-only and cannot widen permissions")

// Mode represents the active Claude Code-style approval mode cycled via Shift+Tab.
type Mode string

const (
	ModeDefault     Mode = "default"
	ModeAcceptEdits Mode = "acceptEdits"
	// ModeAuto approves edits and every command the OS sandbox can contain
	// (writes only inside the worktree, no network). It still asks for network
	// use, ask rules, risky options, privilege wrappers, paths outside the
	// worktree and the project tmp dir, environment dumps, background
	// processes, shell strings it cannot read, and, once any deny or ask rule
	// is configured, interpreters, scripts and recipe runners whose code those
	// rules cannot see. Without a sandbox it behaves like acceptEdits.
	ModeAuto Mode = "auto"
	ModePlan Mode = "plan"
)

// Decision is the outcome of a permission check.
type Decision uint8

const (
	DecisionAllow Decision = iota
	DecisionAsk
	DecisionDeny
)

func (d Decision) String() string {
	switch d {
	case DecisionAllow:
		return "allow"
	case DecisionAsk:
		return "ask"
	case DecisionDeny:
		return "deny"
	default:
		return "unknown"
	}
}

// ShellPlan describes how a shell command was classified and how it must execute.
type ShellPlan struct {
	Decision         Decision
	Reason           string
	DirectArgv       []string // non-nil only when a single simple CallExpr was auto-approved
	PersistPrefixes  []string // candidate argv prefixes when [p] is offered
	CanPersistPrefix bool
	NeedsNetwork     bool
}

// AuthorizerOptions configures a frozen session Authorizer.
type AuthorizerOptions struct {
	Config              config.PermissionsConfig
	WorktreeRoot        string
	HomeKodeDir         string
	PermissionsFilePath string
	SandboxAvailable    bool
}

// Authorizer enforces the frozen session permission policy (deny -> ask -> allow),
// shell AST splitting, safe-literal validation, and per-command flag allowlists.
type Authorizer struct {
	worktreeRoot     string
	homeKodeDir      string
	userHome         string // what "~" and $HOME expand to
	projectTmp       string // ~/.kode/projects/<id>/tmp, the sandbox's TMPDIR
	permissionsFile  string
	sandboxAvailable bool
	isSubagent       bool
	readOnly         bool

	mu         sync.RWMutex
	mode       Mode
	denyRules  [][]string
	askRules   [][]string
	allowRules [][]string
	savedRaw   []string
}

// NewAuthorizer loads repo-scoped permissions.yaml once and freezes the policy in memory.
func NewAuthorizer(opts AuthorizerOptions) (*Authorizer, error) {
	savedAllow, err := loadSavedPermissions(opts.PermissionsFilePath)
	if err != nil {
		return nil, err
	}

	mode := Mode(opts.Config.DefaultMode)
	switch mode {
	case ModeDefault, ModeAcceptEdits, ModeAuto, ModePlan:
	case "":
		mode = ModeDefault
	default:
		return nil, fmt.Errorf("invalid permission mode %q", opts.Config.DefaultMode)
	}

	var allowCombined []string
	allowCombined = append(allowCombined, opts.Config.AllowCommands...)
	allowCombined = append(allowCombined, savedAllow...)

	userHome, err := os.UserHomeDir()
	if err != nil {
		userHome = "/" // "~" then still lands outside the worktree
	}

	return &Authorizer{
		worktreeRoot:     absOrEmpty(opts.WorktreeRoot),
		homeKodeDir:      absOrEmpty(opts.HomeKodeDir),
		userHome:         userHome,
		projectTmp:       projectTmpDir(opts.PermissionsFilePath),
		permissionsFile:  opts.PermissionsFilePath,
		sandboxAvailable: opts.SandboxAvailable,
		mode:             mode,
		denyRules:        compilePrefixRules(opts.Config.DenyCommands),
		askRules:         compilePrefixRules(opts.Config.AskCommands),
		allowRules:       compilePrefixRules(allowCombined),
		savedRaw:         slices.Clone(savedAllow),
	}, nil
}

// projectTmpDir is the tmp dir that sits next to permissions.yaml in the
// project state dir (~/.kode/projects/<id>/tmp).
func projectTmpDir(permissionsFile string) string {
	if permissionsFile == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(absOrEmpty(permissionsFile)), "tmp")
}

func absOrEmpty(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// Mode returns the current session permission mode.
func (a *Authorizer) Mode() Mode {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.mode
}

// CycleMode transitions default -> acceptEdits -> auto -> plan -> default (bound to Shift+Tab).
func (a *Authorizer) CycleMode() Mode {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.isSubagent {
		return a.mode
	}
	switch a.mode {
	case ModeDefault:
		a.mode = ModeAcceptEdits
	case ModeAcceptEdits:
		a.mode = ModeAuto
	case ModeAuto:
		a.mode = ModePlan
	default:
		a.mode = ModeDefault
	}
	return a.mode
}

// EnableAcceptEdits switches the active session mode to acceptEdits (when [a] is chosen).
func (a *Authorizer) EnableAcceptEdits() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.isSubagent || a.readOnly {
		return ErrSubagentCannotWidenPolicy
	}
	a.mode = ModeAcceptEdits
	return nil
}

// NarrowChild derives an isolated sub-agent Authorizer that inherits all parent
// restrictions, optionally adds extraDeny rules or forces readOnly mode, and can
// never widen or persist permissions.
func (a *Authorizer) NarrowChild(readOnly bool, extraDeny []string) *Authorizer {
	a.mu.RLock()
	defer a.mu.RUnlock()

	childDeny := slices.Clone(a.denyRules)
	childDeny = append(childDeny, compilePrefixRules(extraDeny)...)

	childMode := a.mode
	if readOnly {
		childMode = ModePlan
	}

	return &Authorizer{
		worktreeRoot:     a.worktreeRoot,
		homeKodeDir:      a.homeKodeDir,
		userHome:         a.userHome,
		projectTmp:       a.projectTmp,
		sandboxAvailable: a.sandboxAvailable,
		isSubagent:       true,
		readOnly:         readOnly,
		mode:             childMode,
		denyRules:        childDeny,
		askRules:         slices.Clone(a.askRules),
		allowRules:       slices.Clone(a.allowRules),
	}
}

// WithWorktreeRoot returns a copy of a sub-agent Authorizer rooted at a task
// worktree: path checks, auto-mode "outside the workspace" asks and relative
// paths all refer to that worktree instead of the main checkout.
func (a *Authorizer) WithWorktreeRoot(root string) *Authorizer {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return &Authorizer{
		worktreeRoot:     absOrEmpty(root),
		homeKodeDir:      a.homeKodeDir,
		userHome:         a.userHome,
		projectTmp:       a.projectTmp,
		sandboxAvailable: a.sandboxAvailable,
		isSubagent:       a.isSubagent,
		readOnly:         a.readOnly,
		mode:             a.mode,
		denyRules:        slices.Clone(a.denyRules),
		askRules:         slices.Clone(a.askRules),
		allowRules:       slices.Clone(a.allowRules),
	}
}

// CheckEdit evaluates whether edit_file / write_file may proceed under the current mode.
func (a *Authorizer) CheckEdit(_ string) Decision {
	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.readOnly || a.mode == ModePlan {
		return DecisionDeny
	}
	if a.mode == ModeAcceptEdits || a.mode == ModeAuto {
		return DecisionAllow
	}
	return DecisionAsk
}

// SandboxAvailable reports whether shell commands run inside the OS sandbox,
// which auto mode relies on to run commands without asking.
func (a *Authorizer) SandboxAvailable() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.sandboxAvailable
}

// PersistShellPrefixes appends user-approved [p] command prefixes to the in-memory
// frozen allowlist and saves them to permissions.yaml without re-reading disk.
func (a *Authorizer) PersistShellPrefixes(prefixes []string) error {
	if len(prefixes) == 0 {
		return nil
	}

	a.mu.Lock()
	if a.isSubagent || a.readOnly {
		a.mu.Unlock()
		return ErrSubagentCannotWidenPolicy
	}
	added := false
	for _, raw := range prefixes {
		trimmed := strings.Join(strings.Fields(raw), " ")
		if trimmed == "" || slices.Contains(a.savedRaw, trimmed) {
			continue
		}
		tokens := strings.Fields(trimmed)
		if !persistable(tokens) {
			continue
		}
		a.savedRaw = append(a.savedRaw, trimmed)
		a.allowRules = append(a.allowRules, tokens)
		added = true
	}
	snapshot := slices.Clone(a.savedRaw)
	permPath := a.permissionsFile
	a.mu.Unlock()

	if !added || strings.TrimSpace(permPath) == "" {
		return nil
	}
	return savePermissionsFile(permPath, snapshot)
}
