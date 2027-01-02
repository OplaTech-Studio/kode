// Package agent implements permission enforcement, frozen prompt construction,
// context token budgeting, the ReAct tool loop, and sub-agent isolation.
package agent

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

const maxPersistableSubcommands = 5

// ErrSubagentCannotWidenPolicy is returned when a read-only sub-agent's
// Authorizer is asked to persist allow rules or widen the session mode.
var ErrSubagentCannotWidenPolicy = errors.New("read-only sub-agent policy cannot widen permissions")

// Mode represents the active Claude Code-style approval mode cycled via Shift+Tab.
type Mode string

const (
	ModeDefault     Mode = "default"
	ModeAcceptEdits Mode = "acceptEdits"
	// ModeAuto approves edits and every command the OS sandbox can contain
	// (writes only inside the worktree, no network). It still asks for network
	// use, ask rules, risky options, privilege wrappers, writes to paths
	// outside the worktree and the project tmp dir, reads there except of
	// system files that hold no secrets (see systemReadOK), changing to a
	// directory outside the worktree, environment dumps, background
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
	// AllowReadDir is a non-secret directory outside the workspace that the
	// user may grant read-only access to for this session when auto mode asks
	// for an external read the user named.
	AllowReadDir string
	NeedsNetwork bool
	// HideDenied says that nobody has looked at the command, so it runs with what
	// deny_paths forbids hidden from it (DeniedPlaces). Unseen says that it may
	// not run without that, as kode cannot see what it reads.
	HideDenied, Unseen bool
	// GitLooks are the git commands of it that may print the content of files which they do
	// not name. A person or the second model decides when a denied one is among them.
	GitLooks []GitLook
	// GitAlone says that git runs in it, and beside it nothing that may read files which it does
	// not name: git then gets its own files, also those that deny_paths forbids.
	GitAlone bool
	// ChangesPrograms says that it is asked about as it changes one of config.HomePrograms.
	ChangesPrograms bool
	// Unsure says that a person is asked only because kode cannot tell whether a rule is
	// meant, so that they can say so for all that comes (EvaluateTyped).
	Unsure bool
}

// AuthorizerOptions configures a frozen session Authorizer.
type AuthorizerOptions struct {
	Config       config.PermissionsConfig
	WorktreeRoot string
	OwnWorktree  bool     // kode made it for this session, beside the checkout of the user
	AddedDirs    []string // config.WorkspacePaths.AddedDirs
	HomeKodeDir  string
	// PackageDirs hold the downloaded source of dependencies, which auto mode lets
	// a command read (config.PackageDirs).
	PackageDirs         []string
	PermissionsFilePath string
	SandboxTmpDir       string // config.WorkspacePaths.SandboxTmpDir
	SandboxAvailable    bool
	// SandboxOff says that the user has turned the sandbox off: what the rules allow runs
	// without it, and is not asked about for that.
	SandboxOff bool
	Shell      string // what runs the commands; "" is procgroup.DefaultShell
	// GlobalConfigPath is ~/.kode/config.yaml, where /permissions saves rules
	// for every project; empty leaves those rules read-only.
	GlobalConfigPath string
	// RepoRules are the ask and deny rules of the project .kode.yaml and
	// SessionAllow the --allow prefixes. Config already holds both, appended
	// after the user's own rules as config.Load and --allow add them; they
	// are named here so each rule can be shown with its source.
	RepoRules    config.PermissionsConfig
	SessionAllow []string
}

// Authorizer enforces the session permission policy (deny -> ask -> allow),
// shell AST splitting, safe-literal validation, and per-command flag allowlists.
//
// The mode and the allow, ask and deny rules (configured, saved, granted with
// "don't ask again" or edited in /permissions) live in a sessionPolicy that
// the main agent and every sub-agent derived from it share, so a mode switch
// or a rule change made through any of them applies to all at once.
// Everything else is per agent and immutable after construction: the
// worktree root, read-only narrowing, and a child's extra deny rules.
type Authorizer struct {
	walk         *sync.Map // the spellings of rules, see Walking
	worktreeRoot string
	addedDirs    []string // inside the workspace like the worktree
	homeKodeDir  string
	userHome     string // what "~" and $HOME expand to
	packageDirs  []string
	projectTmp   string // ~/.kode/projects/<id>/tmp, with the logs
	sandboxTmp   string // the sandbox's TMPDIR
	hasSandbox   bool
	pinnedOff    *bool // see PinSandbox; nil follows the session
	isSubagent   bool
	readOnly     bool
	ownWorktree  bool // kode made the worktree, beside the checkout of the user
	shell        string
	extraDeny    [][]string // a sub-agent's own deny rules
	bounds       Bounds     // of a member of a team
	session      *sessionPolicy
}

// sessionPolicy is the live permission state of one session.
//
// Lock order: saveMu before mu. mu is held only to read or update the fields
// below and never while acquiring another lock or doing I/O; saveMu
// serialises writes of permissions.yaml and config.yaml so that the last
// snapshot written is the newest. Authorizer has no other locks.
type sessionPolicy struct {
	saveMu           sync.Mutex
	permissionsFile  string
	globalConfigPath string

	mu   sync.RWMutex
	mode Mode
	// sandboxOff says that the user has turned the sandbox off for commands, and bypass that
	// they have agreed to ModeBypass (SetMode), which shift+tab offers from then on.
	sandboxOff, bypass bool
	sources            ruleSources
	// The compiled rules are replaced as a whole on every change, never
	// written in place, so readers may keep a snapshot of the slices.
	allowRules    [][]string
	askRules      [][]string
	denyRules     [][]string
	allowDomains  []string
	denyDomains   []string
	allowMCPTools []string
	denyMCPTools  []string
	denyPaths     []string
	allowReadDirs []string // session-only external directories approved for reading
	outside       []string // prefixes of commands that may run outside the sandbox in this session
	said          string   // what the user typed, in lower case
	skillDirs     func() []string

	rootDir  string
	root     os.FileInfo // of rootDir; nil when there is none
	anchored sync.Map    // absolute read rule -> its form relative to root, "" when outside
	followed sync.Map    // absolute read rule -> its ruleForms
}

// ruleSources holds the rule lists by where they are kept.
type ruleSources struct {
	global, project, repo, session config.PermissionsConfig
}

var ruleSourceOrder = []config.RuleSource{config.SourceGlobal, config.SourceProject, config.SourceRepo, config.SourceSession}

func (r *ruleSources) of(src config.RuleSource) *config.PermissionsConfig {
	switch src {
	case config.SourceGlobal:
		return &r.global
	case config.SourceProject:
		return &r.project
	case config.SourceRepo:
		return &r.repo
	default:
		return &r.session
	}
}

// compileLocked rebuilds the compiled rules from the sources; s.mu is held.
func (s *sessionPolicy) compileLocked() {
	var allow, ask, deny, denyPaths []string
	var allowDom, denyDom []string
	var allowMCP, denyMCP []string
	for _, src := range ruleSourceOrder {
		p := s.sources.of(src)
		allow = append(allow, p.AllowCommands...)
		ask = append(ask, p.AskCommands...)
		deny = append(deny, p.DenyCommands...)
		for _, d := range p.AllowDomains {
			if norm, err := config.NormalizeDomain(d); err == nil && !slices.Contains(allowDom, norm) {
				allowDom = append(allowDom, norm)
			}
		}
		for _, d := range p.DenyDomains {
			if norm, err := config.NormalizeDomain(d); err == nil && !slices.Contains(denyDom, norm) {
				denyDom = append(denyDom, norm)
			}
		}
		for _, t := range p.AllowMCPTools {
			if norm, err := config.NormalizeMCPToolRule(t); err == nil && !slices.Contains(allowMCP, norm) {
				allowMCP = append(allowMCP, norm)
			}
		}
		for _, t := range p.DenyMCPTools {
			if norm, err := config.NormalizeMCPToolRule(t); err == nil && !slices.Contains(denyMCP, norm) {
				denyMCP = append(denyMCP, norm)
			}
		}
		for _, dp := range p.DenyPaths {
			if trimmed := strings.TrimSpace(dp); trimmed != "" {
				denyPaths = append(denyPaths, trimmed)
			}
		}
	}
	s.allowRules, s.askRules, s.denyRules = compilePrefixRules(allow), compilePrefixRules(ask), compilePrefixRules(deny)
	s.allowDomains, s.denyDomains = allowDom, denyDom
	s.allowMCPTools, s.denyMCPTools = allowMCP, denyMCP
	s.denyPaths = denyPaths
}

// trimTail drops tail from the end of all when all ends with it.
func trimTail(all, tail []string) []string {
	n := len(all) - len(tail)
	if n >= 0 && slices.Equal(all[n:], tail) {
		return slices.Clip(all[:n])
	}
	return slices.Clip(all)
}

// NewAuthorizer loads repo-scoped permissions.yaml once and freezes the policy in memory.
func NewAuthorizer(opts AuthorizerOptions) (*Authorizer, error) {
	project, err := config.LoadProjectPermissions(opts.PermissionsFilePath)
	if err != nil {
		return nil, err
	}

	mode := Mode(opts.Config.DefaultMode)
	switch mode {
	case ModeDefault, ModeAcceptEdits, ModeAuto, ModePlan, ModeBypass:
	case "":
		mode = ModeDefault
	default:
		return nil, fmt.Errorf("invalid permission mode %q", opts.Config.DefaultMode)
	}

	userHome, err := os.UserHomeDir()
	if err != nil {
		userHome = "/" // "~" then still lands outside the worktree
	}

	session := &sessionPolicy{
		permissionsFile:  opts.PermissionsFilePath,
		globalConfigPath: opts.GlobalConfigPath,
		mode:             mode,
		sources: ruleSources{
			global: config.PermissionsConfig{
				AllowCommands: trimTail(opts.Config.AllowCommands, opts.SessionAllow),
				AskCommands:   trimTail(opts.Config.AskCommands, opts.RepoRules.AskCommands),
				DenyCommands:  trimTail(opts.Config.DenyCommands, opts.RepoRules.DenyCommands),
				AllowDomains:  slices.Clone(opts.Config.AllowDomains),
				DenyDomains:   slices.Clone(opts.Config.DenyDomains),
				AllowMCPTools: slices.Clone(opts.Config.AllowMCPTools),
				DenyMCPTools:  trimTail(opts.Config.DenyMCPTools, opts.RepoRules.DenyMCPTools),
				DenyPaths:     trimTail(opts.Config.DenyPaths, opts.RepoRules.DenyPaths),
			},
			project: project,
			repo: config.PermissionsConfig{
				AskCommands:  slices.Clone(opts.RepoRules.AskCommands),
				DenyCommands: slices.Clone(opts.RepoRules.DenyCommands),
				DenyMCPTools: slices.Clone(opts.RepoRules.DenyMCPTools),
				DenyPaths:    slices.Clone(opts.RepoRules.DenyPaths),
			},
			session: config.PermissionsConfig{AllowCommands: slices.Clone(opts.SessionAllow)},
		},
	}
	session.sandboxOff = opts.SandboxOff
	session.compileLocked()
	// A root that cannot be read leaves absolute rules matching as written.
	session.rootDir = absOrEmpty(opts.WorktreeRoot)
	session.root, _ = os.Stat(opts.WorktreeRoot)

	return &Authorizer{
		worktreeRoot: session.rootDir,
		ownWorktree:  opts.OwnWorktree,
		addedDirs:    slices.Clone(opts.AddedDirs),
		homeKodeDir:  absOrEmpty(opts.HomeKodeDir),
		userHome:     userHome,
		packageDirs:  opts.PackageDirs,
		projectTmp:   projectTmpDir(opts.PermissionsFilePath),
		sandboxTmp:   absOrEmpty(opts.SandboxTmpDir),
		hasSandbox:   opts.SandboxAvailable,
		shell:        cmp.Or(opts.Shell, procgroup.DefaultShell().Name),
		session:      session,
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

// AddedDirs are the directories that belong to the workspace next to the
// worktree.
func (a *Authorizer) AddedDirs() []string {
	if a == nil {
		return nil
	}
	return slices.Clone(a.addedDirs)
}

// Mode returns the mode this agent runs under: the session's current mode,
// or plan for a read-only sub-agent.
func (a *Authorizer) Mode() Mode {
	if a.readOnly {
		return ModePlan
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return a.modeLocked()
}

// Unattended reports whether the session is in a mode in which nobody may be
// there to answer. That holds for a read-only sub-agent too, whose own Mode is
// plan: its questions must not wait for a person either.
func (a *Authorizer) Unattended() bool {
	if a == nil {
		return false
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return a.modeLocked().GoesAlone()
}

func (a *Authorizer) modeLocked() Mode {
	mode := a.session.mode
	if a.bounds.Mode != nil {
		mode = a.bounds.Mode.get()
	}
	if mode == ModeBypass && a.StaysInside() {
		return ModeAuto // its bounds promise more than that mode keeps
	}
	return mode
}

// CycleMode transitions default -> acceptEdits -> auto -> plan -> default (bound to Shift+Tab),
// with ModeBypass at the end once the user has been in it.
// Only the main agent cycles; running sub-agents see the new mode at their
// next permission check.
func (a *Authorizer) CycleMode() Mode {
	if a.isSubagent {
		return a.Mode()
	}
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	switch a.session.mode {
	case ModeDefault:
		a.session.mode = ModeAcceptEdits
	case ModeAcceptEdits:
		a.session.mode = ModeAuto
	case ModeAuto:
		a.session.mode = ModePlan
	case ModePlan:
		if a.session.mode = ModeDefault; a.session.bypass {
			a.session.mode = ModeBypass
		}
	default:
		a.session.mode = ModeDefault
	}
	return a.session.mode
}

// EnableAcceptEdits switches the session from default to acceptEdits when the
// person answers an edit prompt of any agent with "accept edits". A prompt
// answered after the mode already changed (to auto or plan) leaves it alone.
func (a *Authorizer) EnableAcceptEdits() error {
	if a.readOnly {
		return ErrSubagentCannotWidenPolicy
	}
	if a.bounds.Mode != nil {
		a.bounds.Mode.acceptEdits()
		return nil
	}
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	if a.session.mode == ModeDefault {
		a.session.mode = ModeAcceptEdits
	}
	return nil
}

// NarrowChild derives a sub-agent Authorizer. It follows the session's live
// mode and allow rules, adds extraDeny rules of its own, and with readOnly
// runs in plan mode and can neither edit, run shell commands nor grant
// anything. Read-only narrowing is kept by children of a read-only child.
func (a *Authorizer) NarrowChild(readOnly bool, extraDeny []string) *Authorizer {
	c := *a
	c.isSubagent = true
	c.readOnly = a.readOnly || readOnly
	c.extraDeny = append(slices.Clone(a.extraDeny), compilePrefixRules(extraDeny)...)
	return &c
}

// WithWorktreeRoot returns a copy of a sub-agent Authorizer rooted at a task
// worktree: path checks, auto-mode "outside the workspace" asks and relative
// paths all refer to that worktree instead of the main checkout. The copy
// still shares the session's mode and grants.
func (a *Authorizer) WithWorktreeRoot(root string) *Authorizer {
	if a == nil {
		return nil
	}
	c := *a
	c.worktreeRoot, c.ownWorktree = absOrEmpty(root), true
	return &c
}

// CheckRead evaluates whether reading targetPath is blocked by the session's
// deny_paths or read-command deny rules (including a sub-agent's extraDeny).
func (a *Authorizer) CheckRead(targetPath string) (Decision, string) {
	if a == nil {
		return DecisionAllow, ""
	}
	a.session.mu.RLock()
	denyPaths := a.session.denyPaths
	denyRules := a.session.denyRules
	a.session.mu.RUnlock()
	if len(a.extraDeny) > 0 {
		denyRules = slices.Concat(denyRules, a.extraDeny)
	}

	if reason := cmp.Or(a.forbidden(targetPath), a.readDenial(targetPath, denyPaths, denyRules)); reason != "" {
		return DecisionDeny, reason
	}
	return DecisionAllow, ""
}

// readDenial returns why reading targetPath is blocked, or "". File tools and
// the shell policy share it. A relative rule also counts from each added
// directory.
func (a *Authorizer) readDenial(targetPath string, denyPaths []string, denyRules [][]string) string {
	rel := a.normalizeReadTarget(targetPath)
	if rel == "" {
		return ""
	}
	if why := a.readDenialOf(rel, denyPaths, denyRules); why != "" || !filepath.IsAbs(rel) {
		return why
	}
	if strings.HasPrefix(rel, "/.vol/") && len(denyPaths)+len(denyRules) > 0 {
		return fmt.Sprintf("reading %q is blocked, as a file named by its number may be one that deny_paths forbids", rel)
	}
	// An agent in a worktree of its own reaches the checkout of the session from there.
	for _, dir := range append(slices.Clone(a.addedDirs), a.session.rootDir) {
		if below, ok := pathguard.LexicalRel(dir, rel); ok {
			return a.readDenialOf(filepath.ToSlash(below), denyPaths, denyRules)
		}
	}
	return ""
}

func (a *Authorizer) readDenialOf(rel string, denyPaths []string, denyRules [][]string) string {
	covers := func(pat string) bool {
		return slices.ContainsFunc(a.spellings(a.expandHome(pat)), func(p string) bool { return matchesReadPathRule(rel, p) })
	}
	for _, pat := range denyPaths {
		if covers(pat) {
			return fmt.Sprintf("reading %q is blocked by deny_paths rule %q", rel, pat)
		}
	}
	return matchReadDenyCommandRules(rel, denyRules, covers)
}

// DeniesBelow reports whether a read rule names something in dir, a directory of the workspace's
// root that is not there yet: CheckRead has nothing against dir itself then. A rule for a name
// that may be anywhere, as **/.env, does not count.
func (a *Authorizer) DeniesBelow(dir string) bool {
	if a == nil {
		return false
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	names := func(pat string) bool {
		pat = filepath.ToSlash(strings.Trim(strings.TrimSpace(pat), `"'`))
		first, _, deeper := strings.Cut(strings.TrimPrefix(pat, "./"), "/")
		return deeper && strings.EqualFold(first, dir)
	}
	return slices.ContainsFunc(a.session.denyPaths, names) || matchReadDenyCommandRules(dir, a.session.denyRules, names) != ""
}

// Walking returns a copy for a look at many files, which works out only once what the read
// rules lead to. It is not for longer: a link may come to lead somewhere else.
func (a *Authorizer) Walking() *Authorizer {
	if a == nil {
		return nil
	}
	c := *a
	c.walk = &sync.Map{}
	return &c
}

func (a *Authorizer) spellings(rule string) []string {
	if a.walk == nil {
		return a.session.spellings(rule)
	}
	if known, ok := a.walk.Load(rule); ok {
		return known.([]string)
	}
	forms := a.session.spellings(rule)
	a.walk.Store(rule, forms)
	return forms
}

// ruleForms are the spellings of a read rule, as long as what it names, or the nearest
// directory above it that is there, is still the one at place.
type ruleForms struct {
	forms []string
	place string
	at    os.FileInfo
}

// nearest is the first of p and the directories above it that is there.
func nearest(p string) (place string, at os.FileInfo) {
	for {
		if info, err := os.Stat(p); err == nil || p == filepath.Dir(p) {
			return p, info
		}
		p = filepath.Dir(p)
	}
}

// spellings returns a read rule in every form in which it can name a file: as it is
// written, with its links followed, as a file is checked by where it lands too, and relative
// to the root of the workspace where it leads there.
func (s *sessionPolicy) spellings(rule string) []string {
	p := strings.Trim(strings.TrimSpace(rule), `"'`)
	if strings.Contains(p, "{") && strings.Contains(p, "/") {
		if alternatives, _ := expandBraces(p); len(alternatives) > 1 {
			out := []string{p}
			for _, one := range alternatives {
				out = append(out, s.spellings(one)...)
			}
			return out
		}
	}
	at := p
	if !filepath.IsAbs(p) {
		if !strings.Contains(strings.TrimPrefix(p, "./"), "/") || s.rootDir == "" {
			return []string{rule} // a name, which counts everywhere
		}
		at = s.rootDir + "/" + p
	}
	named, pattern := namedPart(at)
	place, now := nearest(named)
	if known, ok := s.followed.Load(p); ok {
		if was := known.(ruleForms); was.place == place && os.SameFile(was.at, now) {
			return was.forms
		}
	}
	out := []string{p}
	if real, err := pathguard.Resolve(named); err == nil && (real != named || filepath.IsAbs(p) && filepath.Join(real, pattern) != p) {
		out = append(out, filepath.Join(real, pattern))
	}
	for _, p := range out {
		if inside := s.anchor(p); inside != "" {
			out = append(out, inside)
		}
	}
	s.followed.Store(p, ruleForms{out, place, now})
	return out
}

// namedPart parts an absolute rule into the directory or file that it names and the pattern
// for what is below, if it has one.
func namedPart(p string) (named, pattern string) {
	at := strings.IndexAny(p, `*?[{\`)
	if at < 0 {
		return filepath.Clean(p), ""
	}
	slash := strings.LastIndexByte(p[:at], '/')
	return filepath.Clean(p[:slash+1]), p[slash+1:]
}

// anchor returns a read rule that names an absolute path inside the workspace
// in its form relative to the root, "./...", and "" for any other rule.
func (s *sessionPolicy) anchor(rule string) string {
	p := strings.Trim(strings.TrimSpace(rule), `"'`)
	if !filepath.IsAbs(p) {
		return ""
	}
	if inside, ok := s.anchored.Load(p); ok {
		return inside.(string)
	}
	inside := ""
	if rel, ok := pathguard.BelowByIdentity(s.root, p); ok {
		inside = "./" + filepath.ToSlash(rel)
	}
	s.anchored.Store(p, inside)
	return inside
}

// CheckReadThroughLinks is CheckRead for slashRel below root, a canonical
// directory, both as named and where its links lead. It is for what asks nobody, so a
// HomeSecret is refused.
func (a *Authorizer) CheckReadThroughLinks(root, slashRel string) (Decision, string) {
	if a.HomeSecret(filepath.Join(root, slashRel)) {
		return DecisionDeny, slashRel + homeSecretSuffix + "; only read_file asks them for it"
	}
	if dec, reason := a.CheckRead(slashRel); dec == DecisionDeny {
		return dec, reason
	}
	target, err := filepath.EvalSymlinks(filepath.Join(root, slashRel))
	if err != nil {
		return DecisionAllow, "" // nothing there to read
	}
	if rel, ok := pathguard.LexicalRel(root, target); ok {
		return a.CheckRead(filepath.ToSlash(rel))
	}
	return DecisionAllow, ""
}

const dataVolume = "/System/Volumes/Data"

func (a *Authorizer) normalizeReadTarget(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	// Under this name macOS has the volume with the files of the users once more.
	if n := len(dataVolume); len(p) > n && p[n] == '/' && strings.EqualFold(p[:n], dataVolume) {
		p = p[n:]
	}
	if filepath.IsAbs(p) && a.worktreeRoot != "" {
		if rel, ok := pathguard.LexicalRel(a.worktreeRoot, filepath.Clean(p)); ok {
			p = rel
		}
	}
	slash := filepath.ToSlash(p)
	for strings.HasPrefix(slash, "./") {
		slash = strings.TrimPrefix(slash, "./")
	}
	slash = strings.TrimSuffix(slash, "/")
	if slash == "" {
		return "."
	}
	return slash
}

// CheckEdit evaluates whether a file tool may change a file under the
// current mode. It reads the live session state, so calling it again right
// before showing a queued edit prompt tells whether that prompt is still
// needed.
func (a *Authorizer) CheckEdit(_ string) Decision {
	switch a.Mode() {
	case ModePlan:
		return DecisionDeny
	case ModeAcceptEdits, ModeAuto, ModeBypass:
		return DecisionAllow
	default:
		return DecisionAsk
	}
}

// SandboxAvailable reports whether shell commands run inside the OS sandbox,
// which auto mode relies on to run commands without asking.
func (a *Authorizer) SandboxAvailable() bool {
	return a.hasSandbox
}

// SandboxOff reports whether the user has turned the sandbox off for commands.
// It is false for an agent that the sandbox holds all the same.
func (a *Authorizer) SandboxOff() bool {
	if a.StaysInside() {
		return false
	}
	if a.pinnedOff != nil {
		return *a.pinnedOff
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	return a.session.sandboxOff || a.modeLocked() == ModeBypass
}

// SetSandboxOff turns the sandbox off or on for all commands that start from now on.
func (a *Authorizer) SetSandboxOff(off bool) {
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	a.session.sandboxOff = off
}

// PinSandbox is a that stays with what SandboxOff says now. A command is judged and run with
// one, as it would otherwise run without the sandbox that it was allowed for when the user
// turns that off in between.
func (a *Authorizer) PinSandbox() *Authorizer {
	c, off := *a, a.SandboxOff()
	c.pinnedOff = &off
	return &c
}

// Reevaluate checks a shell command that is waiting for approval against the
// live session state. The prompt layer calls it right before showing a queued
// prompt: when several agents asked for the same command and the person
// answered one of them with "don't ask again" (or switched mode), the others
// now come back DecisionAllow and need no prompt. It is EvaluateShell under a
// name that states this contract.
func (a *Authorizer) Reevaluate(cmd string) ShellPlan {
	return a.EvaluateShell(cmd)
}

// PersistPreview returns the command prefixes PersistShellPrefixes would
// save for plan, normalised and in order, for the "don't ask again for ..."
// option of an approval prompt. It is empty when the plan offers no such
// option, and when one of them would let something be deleted for good: that
// is approved each time.
func (a *Authorizer) PersistPreview(plan ShellPlan) []string {
	if !plan.CanPersistPrefix || a.readOnly {
		return nil
	}
	var out []string
	for _, raw := range plan.PersistPrefixes {
		p, ok := normalizePrefix(raw)
		if ok && coversDeletion(p) {
			return nil
		}
		if ok && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// normalizePrefix collapses whitespace and rejects an empty prefix or one
// that would allow any command (a wrapper or an interpreter).
func normalizePrefix(raw string) (string, bool) {
	trimmed := strings.Join(strings.Fields(raw), " ")
	if trimmed == "" || !persistable(strings.Fields(trimmed)) {
		return "", false
	}
	return trimmed, true
}

// PersistShellPrefixes adds user-approved "don't ask again" command prefixes
// to the project's allow rules, which every agent of the session sees at its
// next check, and saves them to permissions.yaml. Any agent but a read-only
// sub-agent may record the person's answer.
func (a *Authorizer) PersistShellPrefixes(prefixes []string) error {
	if len(prefixes) == 0 {
		return nil
	}
	if a.readOnly {
		return ErrSubagentCannotWidenPolicy
	}
	s := a.session
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	var added []string
	for _, raw := range prefixes {
		p, ok := normalizePrefix(raw)
		if !ok || slices.Contains(s.sources.project.AllowCommands, p) || slices.Contains(added, p) {
			continue
		}
		added = append(added, p)
	}
	s.sources.project.AllowCommands = append(slices.Clip(s.sources.project.AllowCommands), added...)
	if len(added) > 0 {
		s.compileLocked()
	}
	s.mu.Unlock()

	if len(added) == 0 || strings.TrimSpace(s.permissionsFile) == "" {
		return nil
	}
	return config.EditPermissionRules(s.permissionsFile, config.SourceProject, "", config.RuleAllow, added)
}

// SetMode switches the session to mode (the /permissions picker). Only the
// main agent changes the mode.
func (a *Authorizer) SetMode(mode Mode) error {
	switch mode {
	case ModeDefault, ModeAcceptEdits, ModeAuto, ModePlan, ModeBypass:
	default:
		return fmt.Errorf("invalid permission mode %q", mode)
	}
	if a.isSubagent {
		return ErrSubagentCannotWidenPolicy
	}
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	a.session.mode, a.session.bypass = mode, a.session.bypass || mode == ModeBypass
	return nil
}

// Rules lists every command-prefix rule of the session with its source:
// config.yaml, the project's permissions.yaml, the repository's .kode.yaml
// and this session only, each in allow, ask, deny order.
func (a *Authorizer) Rules() []config.PermissionRule {
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	var out []config.PermissionRule
	for _, src := range ruleSourceOrder {
		p := a.session.sources.of(src)
		for _, list := range config.RuleLists {
			for _, prefix := range *p.List(list) {
				out = append(out, config.PermissionRule{List: list, Prefix: prefix, Source: src})
			}
		}
	}
	return out
}

// RuleFile is the file rules of src are saved in, empty for rules that live
// only in this session or cannot be edited.
func (a *Authorizer) RuleFile(src config.RuleSource) string {
	switch src {
	case config.SourceGlobal:
		return a.session.globalConfigPath
	case config.SourceProject:
		return a.session.permissionsFile
	}
	return ""
}

// EditRule adds prefix to list to of src (from empty), removes it from list
// from (to empty) or moves it between lists, saves the change to the source's
// file and applies it to every agent of the session at once. The
// repository's .kode.yaml is read-only, and an allow rule that would allow
// any command (a wrapper or an interpreter) is refused.
func (a *Authorizer) EditRule(src config.RuleSource, from, to config.RuleList, prefix string) error {
	if a.isSubagent {
		return ErrSubagentCannotWidenPolicy
	}
	if from == "" && to == "" || from == to {
		return errors.New("nothing to change")
	}
	p, err := config.NormalizeRulePrefix(prefix)
	if err != nil {
		return err
	}
	if to == config.RuleAllow && !persistable(strings.Fields(p)) {
		return fmt.Errorf("an allow rule for %q would allow any command; add it to config.yaml by hand if you mean it", p)
	}
	s := a.session
	path := a.RuleFile(src)
	switch src {
	case config.SourceGlobal:
		if path == "" {
			return errors.New("this session has no config.yaml to save rules in")
		}
	case config.SourceProject, config.SourceSession:
	default:
		return errors.New("rules from the repository's .kode.yaml are read-only; edit the file itself")
	}

	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if path != "" {
		if err := config.EditPermissionRule(path, src, from, to, p); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sources.of(src).EditRule(from, to, p); err != nil && path == "" {
		return err
	}
	s.compileLocked()
	return nil
}

// CanPersistDomain reports whether this agent may record a "don't ask again"
// web domain grant (read-only sub-agents cannot).
func (a *Authorizer) CanPersistDomain() bool {
	return !a.readOnly
}

// EvaluateDomain checks whether outbound network access to rawDomain is
// allowed, asked for, or denied. Network is a critical capability: deny rules
// always win, and auto mode still asks unless the domain is explicitly in
// allow_domains.
func (a *Authorizer) EvaluateDomain(rawDomain string) (Decision, string) {
	if a != nil && a.offline() != "" {
		return DecisionDeny, a.offline()
	}
	if a.readOnly {
		return DecisionDeny, "network access is disabled for read-only sub-agent"
	}
	domain, err := config.NormalizeDomain(rawDomain)
	if err != nil {
		return DecisionDeny, "invalid domain: " + err.Error()
	}
	a.session.mu.RLock()
	allow := a.session.allowDomains
	deny := a.session.denyDomains
	a.session.mu.RUnlock()

	if slices.Contains(deny, domain) {
		return DecisionDeny, fmt.Sprintf("domain %q is blocked by deny_domains", domain)
	}
	if slices.Contains(allow, domain) || a.Bypasses() {
		return DecisionAllow, ""
	}
	return DecisionAsk, fmt.Sprintf("network access to %q requires approval", domain)
}

// PersistWebDomain records a user-approved "don't ask again for <domain> in
// this project" grant in memory and saves it to permissions.yaml.
func (a *Authorizer) PersistWebDomain(rawDomain string) error {
	if a.readOnly {
		return ErrSubagentCannotWidenPolicy
	}
	domain, err := config.NormalizeDomain(rawDomain)
	if err != nil {
		return err
	}
	s := a.session
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	already := slices.ContainsFunc(s.sources.project.AllowDomains, func(existing string) bool {
		norm, nErr := config.NormalizeDomain(existing)
		return nErr == nil && norm == domain
	})
	if !already {
		s.sources.project.AllowDomains = append(slices.Clip(s.sources.project.AllowDomains), domain)
		s.compileLocked()
	}
	s.mu.Unlock()

	if already || strings.TrimSpace(s.permissionsFile) == "" {
		return nil
	}
	return config.EditDomainRule(s.permissionsFile, config.SourceProject, "", config.RuleAllow, domain)
}

// Domains lists every web domain rule of the session with its source, in
// allow, deny order.
func (a *Authorizer) Domains() []config.DomainRule {
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	var out []config.DomainRule
	for _, src := range ruleSourceOrder {
		p := a.session.sources.of(src)
		for _, list := range config.DomainLists {
			for _, domain := range *p.DomainList(list) {
				if norm, err := config.NormalizeDomain(domain); err == nil {
					out = append(out, config.DomainRule{List: list, Domain: norm, Source: src})
				}
			}
		}
	}
	return out
}

// EditDomain adds domain to list to of src (from empty), removes it from list
// from (to empty), or moves it between allow and deny, saving the change and
// applying it to the live session at once.
func (a *Authorizer) EditDomain(src config.RuleSource, from, to config.RuleList, rawDomain string) error {
	if a.isSubagent {
		return ErrSubagentCannotWidenPolicy
	}
	if (from == "" && to == "") || from == to {
		return errors.New("nothing to change")
	}
	domain, err := config.NormalizeDomain(rawDomain)
	if err != nil {
		return err
	}
	s := a.session
	path := a.RuleFile(src)
	switch src {
	case config.SourceGlobal:
		if path == "" {
			return errors.New("this session has no config.yaml to save domain rules in")
		}
	case config.SourceProject, config.SourceSession:
	default:
		return errors.New("rules from the repository's .kode.yaml are read-only")
	}

	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if path != "" {
		if err := config.EditDomainRule(path, src, from, to, domain); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sources.of(src).EditDomain(from, to, domain); err != nil && path == "" {
		return err
	}
	s.compileLocked()
	return nil
}

// CanPersistMCPTool reports whether this agent may record a "don't ask again"
// MCP tool grant (read-only sub-agents and plan mode cannot).
func (a *Authorizer) CanPersistMCPTool() bool {
	return a != nil && !a.readOnly && a.Mode() != ModePlan
}

// EvaluateMCPTool checks whether invoking rawTool (mcp__<server>__<tool>) is
// allowed, asked for, or denied. External MCP tools are critical capabilities:
// deny rules and plan/read-only mode always deny, and default, acceptEdits, and
// auto modes all ask unless the tool is explicitly in allow_mcp_tools. own is rawTool
// with the name that the tool has at its server, which a rule may give as well.
func (a *Authorizer) EvaluateMCPTool(rawTool, own string) (Decision, string) {
	if a != nil && a.offline() != "" {
		return DecisionDeny, a.offline()
	}
	if a == nil {
		return DecisionDeny, "permission authorizer is not configured"
	}
	tool, err := config.NormalizeMCPToolName(rawTool)
	if err == nil && tool != rawTool { // the name of its server belongs into own
		err = fmt.Errorf("%q is no name of a tool in kode", rawTool)
	}
	if err != nil {
		return DecisionDeny, "invalid MCP tool: " + err.Error()
	}
	if a.readOnly {
		return DecisionDeny, "MCP tools are disabled for read-only sub-agent"
	}

	a.session.mu.RLock()
	mode := a.modeLocked()
	allow := a.session.allowMCPTools
	deny := a.session.denyMCPTools
	a.session.mu.RUnlock()

	named := func(rule string) bool { return config.MCPToolRuleCovers(rule, tool, own) }
	mayMean := func(rule string) bool { return config.MCPToolRuleMayMean(rule, tool, own) }
	if slices.ContainsFunc(deny, mayMean) {
		return DecisionDeny, fmt.Sprintf("MCP tool %q is blocked by deny_mcp_tools", tool)
	}
	if mode == ModePlan {
		return DecisionDeny, "MCP tools are disabled in plan mode"
	}
	if slices.ContainsFunc(allow, named) || mode == ModeBypass {
		return DecisionAllow, ""
	}
	if i := slices.IndexFunc(allow, mayMean); i >= 0 {
		return DecisionAsk, fmt.Sprintf("the rule %q allows another tool: this one is %s at its server, and %s in kode, by which a rule can allow it", allow[i], own, tool)
	}
	return DecisionAsk, fmt.Sprintf("MCP tool %q requires approval", tool)
}

// PersistMCPTool records a user-approved "don't ask again for mcp__<server>__<tool>
// in this project" grant in memory and saves it to permissions.yaml.
func (a *Authorizer) PersistMCPTool(rawTool string) error {
	if a == nil || a.readOnly {
		return ErrSubagentCannotWidenPolicy
	}
	tool, err := config.NormalizeMCPToolName(rawTool)
	if err != nil {
		return err
	}
	s := a.session
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	already := slices.ContainsFunc(s.sources.project.AllowMCPTools, func(existing string) bool { return strings.TrimSpace(existing) == tool })
	if !already {
		s.sources.project.AllowMCPTools = append(slices.Clip(s.sources.project.AllowMCPTools), tool)
		s.compileLocked()
	}
	s.mu.Unlock()

	if already || strings.TrimSpace(s.permissionsFile) == "" {
		return nil
	}
	return config.EditMCPToolRule(s.permissionsFile, config.SourceProject, "", config.RuleAllow, tool)
}

// MCPTools lists every MCP tool rule of the session with its source, in allow, deny order.
func (a *Authorizer) MCPTools() []config.MCPToolRule {
	if a == nil {
		return nil
	}
	a.session.mu.RLock()
	defer a.session.mu.RUnlock()
	var out []config.MCPToolRule
	for _, src := range ruleSourceOrder {
		p := a.session.sources.of(src)
		for _, list := range config.MCPToolLists {
			for _, tool := range *p.MCPToolList(list) {
				if norm, err := config.NormalizeMCPToolRule(tool); err == nil {
					out = append(out, config.MCPToolRule{List: list, Tool: norm, Source: src})
				}
			}
		}
	}
	return out
}

// EditMCPTool adds tool to list to of src (from empty), removes it from list
// from (to empty), or moves it between allow and deny, saving the change and
// applying it to the live session at once.
func (a *Authorizer) EditMCPTool(src config.RuleSource, from, to config.RuleList, rawTool string) error {
	if a == nil || a.isSubagent {
		return ErrSubagentCannotWidenPolicy
	}
	if (from == "" && to == "") || from == to {
		return errors.New("nothing to change")
	}
	tool, err := config.NormalizeMCPToolRule(rawTool)
	if err != nil {
		return err
	}
	s := a.session
	path := a.RuleFile(src)
	switch src {
	case config.SourceGlobal:
		if path == "" {
			return errors.New("this session has no config.yaml to save MCP tool rules in")
		}
	case config.SourceProject, config.SourceSession:
	default:
		return errors.New("rules from the repository's .kode.yaml are read-only")
	}

	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if path != "" {
		if err := config.EditMCPToolRule(path, src, from, to, tool); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sources.of(src).EditMCPTool(from, to, tool); err != nil && path == "" {
		return err
	}
	s.compileLocked()
	return nil
}
