// Package tools implements kode's core coding tools (read_file, edit_file,
// write_file, glob, grep, bash), *os.Root filesystem confinement, 4-layer
// multi-agent write safety, native post-edit YAML hooks, and smart output truncation.
package tools

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// RiskLevel classifies the side-effect profile of a tool invocation.
type RiskLevel uint8

const (
	RiskReadOnly RiskLevel = iota
	RiskEditFile
	RiskExecShell
)

func (r RiskLevel) String() string {
	switch r {
	case RiskReadOnly:
		return "read_only"
	case RiskEditFile:
		return "edit_file"
	case RiskExecShell:
		return "exec_shell"
	default:
		return "unknown"
	}
}

// CallOutput holds the result returned to the model in tool_result along with
// compact UI status metadata and any validated images returned by MCP tools.
type CallOutput struct {
	Content string
	// Text says that Content is a text as useful in the middle as at its ends, such as a
	// file, and not a log: only its bytes are limited.
	Text bool
	// Rules are those of the directories that the call has come to. They go behind
	// Content once that is cut, so that neither takes the place of the other.
	Rules string
	// Printed is the end of what a command printed, for the user. Content has it
	// for the model, with notes of kode around it.
	Printed string
	// Screen says that Printed is what stands on the screen of a program.
	Screen bool
	// Changes are the files that the call changed, for the user.
	Changes      []ui.FileDiff
	Images       []llm.Image
	Summary      string
	IsError      bool
	UserRejected bool
	Feedback     string
	// HeldBy names what kept a call from its work or a part of it, such as the sandbox.
	HeldBy string
	// RewrittenArgs holds the arguments the call actually ran with when a
	// PreToolUse hook replaced the model's arguments; nil otherwise.
	RewrittenArgs json.RawMessage
}

// Tool is the core contract implemented by every built-in and extension tool.
type Tool interface {
	Spec() llm.ToolSpec
	Risk(args json.RawMessage) (RiskLevel, string)
	Execute(ctx context.Context, args json.RawMessage) (CallOutput, error)
}

// Denier is a tool with rules that refuse a call outright: the policy, the mode,
// who calls, or arguments it cannot work with. The Registry asks it before any
// PreToolUse hook sees the call, so that no hook runs for a call that is refused
// anyway, and again once a hook rewrote the arguments, so that none gets past a
// rule. Execute makes the same checks, as time has passed since.
type Denier interface {
	// Deny returns the refusal, or nil. It asks nobody and changes nothing.
	Deny(ctx context.Context, args json.RawMessage) *CallOutput
}

// denial is what t itself says against a call before it runs.
func denial(ctx context.Context, t Tool, args json.RawMessage) *CallOutput {
	if d, ok := t.(Denier); ok {
		return d.Deny(ctx, args)
	}
	return nil
}

// Provider supplies a group of tools (used for modular registration and future MCP adapters).
type Provider interface {
	Tools(ctx context.Context) ([]Tool, error)
}

// Approver is the consumer-side UI prompt contract (<= 5 methods, implemented by *ui.Prompter).
type Approver interface {
	// CanAnswer reports whether Approve* calls get a real answer: a person at a
	// terminal, or a headless policy that denies and reports what it denied.
	// When it is false, tools refuse without calling Approve*.
	CanAnswer() bool
	ApproveEdit(ctx context.Context, req ui.EditPrompt) (ui.ApprovalResult, error)
	ApproveShell(ctx context.Context, req ui.ShellPrompt) (ui.ApprovalResult, error)
	ApproveExternalRead(ctx context.Context, req ui.ExternalReadPrompt) (ui.ReadScope, error)
	ApproveProjectHooks(ctx context.Context, req ui.ProjectHooksPrompt) (bool, error)
}

// CommandRunner executes a subprocess (optionally wrapped in an OS sandbox policy).
type CommandRunner func(ctx context.Context, spec procgroup.Spec, sandboxPolicy *sandbox.Policy) (procgroup.Result, error)

// BackgroundStarter launches a background subprocess (optionally wrapped in an OS sandbox policy).
type BackgroundStarter func(ctx context.Context, spec procgroup.Spec, sandboxPolicy *sandbox.Policy, opts procgroup.BackgroundOptions) (*procgroup.Background, error)

// ReadTracker stores per-agent file SHA-256 digests observed by read_file (and updated
// atomically after approved writes/hooks) to enforce read-before-edit safety.
type ReadTracker struct {
	mu     sync.RWMutex
	hashes map[string][32]byte
	told   map[string]toldNews // what the language server said last of a file
	// known is what each file was like, for news of what others change; see FileNews.
	known  map[string]*knownFile
	places map[string]string // see placeOf
	// past is what was known before, by its sum, and changedKnown that known is not on
	// the disk as it is.
	past         map[[32]byte]*knownFile
	changedKnown bool
	labs         map[string]*lab // see labEdited
	ran          map[string]bool // by the code of a notebook
	// shown are the notebooks of the user of which the model has heard in this turn that an
	// editor still shows them as they were.
	shown map[string]bool
	// renumbered is of notebooks whose cells have no ids.
	renumbered map[string]renumbering
}

// NewReadTracker allocates an empty per-agent ReadTracker.
func NewReadTracker() *ReadTracker {
	return &ReadTracker{
		hashes: make(map[string][32]byte),
		told:   make(map[string]toldNews),
		known:  make(map[string]*knownFile),
		places: make(map[string]string),
		past:   make(map[[32]byte]*knownFile),
		shown:  make(map[string]bool),
		labs:   make(map[string]*lab),
		ran:    make(map[string]bool),

		renumbered: make(map[string]renumbering),
	}
}

type toldNews struct {
	said  string
	times int
}

// newsAgain is after how many edits the same news are listed again: what the agent was
// told may be gone from a long conversation. A list of up to shortNews bytes is no news to
// save.
const (
	newsAgain = 10
	shortNews = 400
)

// onlyNews is what the language server says of the file key after an edit, or its first
// line when the agent has been told the rest already: a file with old errors would have
// them all listed after every edit.
func (t *ReadTracker) onlyNews(key, said string) string {
	if t == nil {
		return said
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	last := t.told[key]
	same := last.said == said && last.times < newsAgain
	if !same {
		last = toldNews{said: said}
	}
	last.times++
	t.told[key] = last
	if head, list, ok := strings.Cut(said, "\n"); same && ok && len(list) > shortNews {
		return strings.TrimSuffix(head, ":") + ", the same as after the last edit of this file"
	}
	return said
}

// Record saves that the agent knows the file key as it is now, which is data.
func (t *ReadTracker) Record(key string, data []byte) { t.record(key, data, true) }

// record is Record also for an agent that has not seen the whole of data: it may change the
// file, and still has to hear what others changed in the rest.
func (t *ReadTracker) record(key string, data []byte, whole bool) {
	if t == nil {
		return
	}
	now := knownAs(key, data)
	t.mu.Lock()
	t.hashes[key] = now.sum
	t.keepKnown(key, now, whole)
	t.mu.Unlock()
}

// Seen reports whether this agent has read key at all.
func (t *ReadTracker) Seen(key string) bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	_, ok := t.hashes[key]
	t.mu.RUnlock()
	return ok
}

// Matching reports whether key has been read by this agent and matches diskSum.
func (t *ReadTracker) Matches(key string, diskSum [32]byte) bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	recorded, ok := t.hashes[key]
	t.mu.RUnlock()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare(recorded[:], diskSum[:]) == 1
}

// Forget removes key so the next edit requires reading the file again.
func (t *ReadTracker) Forget(key string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.hashes, key)
	t.setKnown(spelled(t, t.known, key), nil)
	t.mu.Unlock()
}

// Reset clears all recorded file hashes.
func (t *ReadTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.hashes)
	clear(t.told)
	clear(t.known)
	clear(t.past)
	t.changedKnown = false
	clear(t.labs)
	clear(t.ran)
	clear(t.renumbered)
	t.mu.Unlock()
}

// Snapshot returns a copy of all recorded file hashes.
func (t *ReadTracker) Snapshot() map[string][32]byte {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if len(t.hashes) == 0 {
		return nil
	}
	out := make(map[string][32]byte, len(t.hashes))
	for k, v := range t.hashes {
		out[k] = v
	}
	return out
}

// Restore replaces all recorded file hashes with snap.
func (t *ReadTracker) Restore(snap map[string][32]byte) {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.hashes)
	clear(t.told)
	for k, v := range snap {
		t.hashes[k] = v
	}
	t.known = t.knownAgain(snap)
	t.mu.Unlock()
}

// AgentContext carries per-agent identity, narrowed permissions, and isolated read-hashes.
type AgentContext struct {
	Name        string
	Parent      string
	IsSubagent  bool
	Authorizer  *agent.Authorizer
	ReadTracker *ReadTracker
	// OnFileChange, when set, is told each file the agent changed.
	OnFileChange func(path string)
}

func (ac AgentContext) changedFile(relPath string) {
	if ac.OnFileChange != nil {
		ac.OnFileChange(filepath.ToSlash(relPath))
	}
}

type agentCtxKey struct{}

// WithAgentContext attaches per-agent execution state to ctx.
func WithAgentContext(ctx context.Context, ac AgentContext) context.Context {
	return context.WithValue(ctx, agentCtxKey{}, ac)
}

// AgentFromContext extracts AgentContext from ctx, falling back to defaults when unset.
func AgentFromContext(ctx context.Context, defaultAuth *agent.Authorizer, defaultTracker *ReadTracker) AgentContext {
	if v, ok := ctx.Value(agentCtxKey{}).(AgentContext); ok {
		if v.Name == "" {
			v.Name = "main"
		}
		if v.IsSubagent && v.Parent == "" {
			v.Parent = "main"
		}
		if v.Authorizer == nil {
			v.Authorizer = defaultAuth
		}
		if v.ReadTracker == nil {
			v.ReadTracker = defaultTracker
		}
		return v
	}
	return AgentContext{
		Name:        "main",
		Authorizer:  defaultAuth,
		ReadTracker: defaultTracker,
	}
}

// CoreOptions configures the built-in Phase 3 coding tool suite.
type CoreOptions struct {
	Config             config.Config
	Workspace          config.WorkspacePaths
	WorkspaceRoot      *os.Root
	Authorizer         *agent.Authorizer
	ReadTracker        *ReadTracker
	Todos              *TodoStore
	Checkpoints        *CheckpointStore
	Selection          *Selection // which tools to offer; nil offers all
	Approver           Approver
	SandboxStatus      sandbox.Status
	SelfExecutable     string
	RipgrepPath        string
	LookPath           func(program string) (string, error) // nil looks on the PATH
	Sleep              func(time.Duration)                  // nil is time.Sleep
	Runner             CommandRunner
	BackgroundStarter  BackgroundStarter
	OnBackgroundChange func()
	WebClient          *httpclient.WebClient
	Truncator          TruncatorOptions
	SubdirRules        func(ctx context.Context, relDir string) string
	FileNotes          func(ctx context.Context, name string) string // what is known about a file that is read
	ScreenNote         string                                        // told once to an agent that makes something people see
	SessionID          func() string
	InitRepo           func(ctx context.Context, branch string) error // makes the worktree a git repository
	OnHookWarning      func(string)
	// PostEditDiagnostics receives the post-hook content of a written file after
	// the write locks are released. It returns text for the model and the number
	// of errors for the status line.
	PostEditDiagnostics func(ctx context.Context, relPath string, formattedContent string) (string, int, error)
}

type pathLockTable struct {
	locks sync.Map // map[string]*sync.Mutex
}

func (p *pathLockTable) Lock(key string) func() {
	actual, _ := p.locks.LoadOrStore(key, &sync.Mutex{})
	mu := actual.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// TryLock is Lock for who does without the file when somebody is at work on it.
func (p *pathLockTable) TryLock(key string) (unlock func(), ok bool) {
	actual, _ := p.locks.LoadOrStore(key, &sync.Mutex{})
	mu := actual.(*sync.Mutex)
	return mu.Unlock, mu.TryLock()
}

type sharedFSState struct {
	cfg           config.Config
	ws            config.WorkspacePaths
	wsRoot        *os.Root
	canonWorktree string
	added         []addedDir
	guards        []*pathguard.Guard // one per kode home; the first also answers worktree and .git
	wakes         atomic.Bool        // see Registry.WakesOnEnd
	userWrote     func() bool        // see Registry.EndWaitsWhen
	historyWait   time.Duration      // in place of the constant, 0 for that
	recall        atomic.Bool        // see recallKnown

	defaultAuth    *agent.Authorizer
	defaultTracker *ReadTracker
	todos          *TodoStore
	checkpoints    *CheckpointStore
	approver       Approver
	sandboxStatus  sandbox.Status
	selfExe        string
	rgPath         string
	lookPath       func(program string) (string, error)
	sleep          func(time.Duration)
	runner         CommandRunner
	usersRunner    CommandRunner // for the commands of the user, whose changes are news
	webClient      *httpclient.WebClient
	searchClient   *httpclient.WebClient

	subdirRules         func(ctx context.Context, relDir string) string
	fileNotes           func(ctx context.Context, name string) string
	initRepo            func(ctx context.Context, branch string) error
	postEditDiagnostics func(ctx context.Context, relPath string, formattedContent string) (string, int, error)

	pathLocks pathLockTable
	denied    deniedFiles
	ruleFiles sync.Map // by tracker key, see knowRuleFile
	// agreedSecrets has an agreement for each home secret that somebody let kode change, see openWritableDir.
	agreedSecrets sync.Map
	gitCopies     gitCopies
	hooks         *hookExecutor
	bg            *backgroundManager

	rootsMu       sync.Mutex
	tmpRoot       *os.Root
	externalRoots map[string]*os.Root

	// askBefore holds files whose replacement asks in every mode while set
	// (the root AGENTS.md during /init), matched by file identity.
	askBeforeMu sync.Mutex
	askBefore   []os.FileInfo
}

func newSharedFSState(opts CoreOptions) (*sharedFSState, error) {
	tracker := opts.ReadTracker
	if tracker == nil {
		tracker = NewReadTracker()
	}
	todos := opts.Todos
	if todos == nil {
		todos = NewTodoStore(nil)
	}
	guards, err := newPathGuards(opts.Workspace)
	if err != nil {
		return nil, err
	}
	added, err := openAddedDirs(opts.Workspace)
	if err != nil {
		return nil, err
	}

	runner := opts.Runner
	if runner == nil {
		runner = defaultCommandRunner(opts.SelfExecutable, opts.SandboxStatus)
	}
	bgStarter := opts.BackgroundStarter
	if bgStarter == nil {
		bgStarter = defaultBackgroundStarter(opts.SelfExecutable, opts.SandboxStatus)
	}
	webClient := opts.WebClient
	if webClient == nil {
		webClient = httpclient.NewWebClient(httpclient.WebOptions{
			AllowPrivate: opts.Config.Web.AllowPrivate,
		})
	}
	searchClient := opts.WebClient
	if searchClient == nil {
		searchClient = httpclient.NewWebClient(searchOptions(opts.Config.Web))
	}

	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}

	st := &sharedFSState{
		cfg:                 opts.Config,
		ws:                  opts.Workspace,
		wsRoot:              opts.WorkspaceRoot,
		canonWorktree:       sandbox.CanonicalOrClean(opts.Workspace.WorktreeRoot),
		guards:              guards,
		added:               added,
		defaultAuth:         opts.Authorizer,
		defaultTracker:      tracker,
		todos:               todos,
		checkpoints:         opts.Checkpoints,
		approver:            opts.Approver,
		sandboxStatus:       opts.SandboxStatus,
		selfExe:             opts.SelfExecutable,
		rgPath:              opts.RipgrepPath,
		lookPath:            lookPath,
		sleep:               sleep,
		usersRunner:         runner,
		webClient:           webClient,
		searchClient:        searchClient,
		subdirRules:         opts.SubdirRules,
		fileNotes:           opts.FileNotes,
		initRepo:            opts.InitRepo,
		postEditDiagnostics: opts.PostEditDiagnostics,
		externalRoots:       make(map[string]*os.Root),
	}
	st.runner = st.ownChanges(runner)
	st.hooks = newHookExecutor(st, opts.SessionID, opts.OnHookWarning)
	st.bg = newBackgroundManager(bgStarter, opts.OnBackgroundChange)
	return st, nil
}

func (s *sharedFSState) Close() error {
	var firstErr error
	if s.bg != nil {
		if err := s.bg.Close(); err != nil {
			firstErr = err
		}
	}

	s.rootsMu.Lock()
	defer s.rootsMu.Unlock()

	if s.tmpRoot != nil {
		if err := s.tmpRoot.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.tmpRoot = nil
	}
	for dir, r := range s.externalRoots {
		if err := r.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(s.externalRoots, dir)
	}
	for _, d := range s.added {
		if err := d.root.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.added = nil
	return firstErr
}

// trackerKeyForRel is the absolute path of the file called name.
func (s *sharedFSState) trackerKeyForRel(name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(s.canonWorktree, filepath.Clean(name))
}

func defaultCommandRunner(selfExe string, status sandbox.Status) CommandRunner {
	return func(ctx context.Context, spec procgroup.Spec, policy *sandbox.Policy) (procgroup.Result, error) {
		runSpec := spec
		if policy != nil && status.Available {
			wrapped, err := sandbox.Wrap(ctx, selfExe, spec, *policy)
			if err != nil {
				return procgroup.Result{}, err
			}
			runSpec = wrapped
		}
		return procgroup.Run(ctx, runSpec)
	}
}

func sha256Bytes(data []byte) [32]byte {
	return sha256.Sum256(data)
}

func DecodeToolArgs[T any](raw json.RawMessage, toolName string) (T, *CallOutput) {
	var parsed T
	if err := json.Unmarshal(inOurTypes[T](raw), &parsed); err != nil {
		return parsed, &CallOutput{
			Content: "invalid " + toolName + " arguments: " + err.Error(),
			IsError: true,
		}
	}
	return parsed, nil
}
