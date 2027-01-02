// Package slash dispatches interactive "/" commands (/help, /clear, /model,
// /cost, /doctor, /init, /lsp, and standalone SKILL.md commands).
package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/lsp"
	"github.com/OplaTech-Studio/kode/internal/mcp"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// ModelController is the consumer-side interface required from llm.Router.
type ModelController interface {
	Main() (llm.Client, config.ModelSpec, error)
	Fast() (llm.Client, config.ModelSpec, error)
	RecordUsage(spec config.ModelSpec, usage llm.TokenUsage)
	ModelsSnapshot() config.ModelsConfig
	Chosen() config.ModelSpec
	SelectMain(modelName, effort string) (config.ModelSpec, bool, error)
	SetMain(spec config.ModelSpec) error
	SetChoices(choices []config.ModelSpec)
	SetTier(tier string, spec config.ModelSpec)
	SetFallbacks(names []string)
	ListModels(ctx context.Context, provider string) ([]llm.ModelInfo, error)
	Balance(ctx context.Context) (string, error)
	Summary() llm.UsageSummary
	Parts() []llm.Part
}

// SessionController manages conversation history mutations from slash commands.
type SessionController interface {
	// ClearHistory starts over and returns the id of the conversation that was left,
	// "" when there was none.
	ClearHistory(ctx context.Context) (left string)
}

// Compactor triggers an immediate structured checkpoint compaction (for /compact).
type Compactor interface {
	// Compact has the summary keep above all what focus names, when it is not "".
	Compact(ctx context.Context, focus string) (string, error)
}

// PinnedMemoryStore manages ~/.kode/projects/<repo-id>/MEMORY.md (<= 150 lines).
type PinnedMemoryStore interface {
	Path() string
	Load() (content string, lineCount int, err error)
	Append(entry string) (lineCount int, err error)
	Clear() error
}

// SessionResumer lists, searches, restores and deletes cwd-scoped conversation
// sessions (/resume).
type SessionResumer interface {
	List(ctx context.Context) ([]memory.SessionSummary, error)
	Search(ctx context.Context, words string) ([]memory.SessionMatch, error)
	Resume(ctx context.Context, selector string) (string, error)
	Find(ctx context.Context, selector string) (memory.SessionSummary, error)
	Remove(ctx context.Context, id string) error
}

// SessionPicker asks the user through the terminal: arrow-key lists for
// /resume, /model and /provider, a yes/no question, a line of text and a
// masked API key (implemented by *ui.Prompter). CanAnswer is false without a
// terminal.
type SessionPicker interface {
	CanAnswer() bool
	Pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error)
	PickKey(ctx context.Context, title string, items []ui.PickItem) (idx int, key rune, ok bool, err error)
	Confirm(ctx context.Context, question string) (bool, error)
	AskLine(ctx context.Context, label, def string) (val string, ok bool, err error)
	AskSecret(ctx context.Context, label string) (key config.Secret, ok bool, err error)
}

// LSPController inspects or restarts opportunistic workspace language servers (/lsp).
type LSPController interface {
	Status() []lsp.ServerStatus
	Restart() error
}

// TUIController reports and switches the terminal renderer for /tui:
// "fullscreen" or "classic".
type TUIController interface {
	Renderer() string
	// SetRenderer switches to name and returns the line to show.
	SetRenderer(ctx context.Context, name string) (string, error)
}

// CommandSpec describes a registered slash command for /help and editor autocomplete.
type CommandSpec struct {
	Name        string
	ArgHint     string
	Description string
	// Project marks a skill loaded from the repository.
	Project bool
	// InConfig leaves a command out of the lists, as /config does the same.
	InConfig bool
}

// Result reports whether an input line was handled as a slash command and any text to render
// or expanded skill prompt to run as an agent turn.
type Result struct {
	Handled     bool
	Quit        bool
	Output      string
	AgentPrompt string
	// Lay lays Output out for another width; nil when it is the same for each.
	Lay func(width int) string
	// Markdown says that Output is written in it, for who draws it.
	Markdown bool
	// Skill names the skill whose expanded prompt AgentPrompt holds.
	Skill string
}

// Options wires dependencies into the slash command Router.
type Options struct {
	Models       ModelController
	Session      SessionController
	Compactor    Compactor
	Config       config.Config
	Workspace    config.WorkspacePaths
	CheckSQLite  func(context.Context) error
	IndexStatus  func(context.Context) (codeindex.IndexStatus, error)
	MemoryStatus func(context.Context) (string, error)
	ContextUse   func() (string, error)
	// Terminal says for /doctor what the terminal is and draws, and TerminalGap what it
	// keeps from kode, or "".
	Terminal    func() string
	TerminalGap func(context.Context) string
	LookPath    func(string) (string, error)
	Permissions PermissionController
	// RemoteTrust shows and revokes this checkout's remote memory trust in
	// /permissions; nil leaves the row out.
	RemoteTrust  RemoteTrustController
	PinnedMemory PinnedMemoryStore
	Resumer      SessionResumer
	// Picker, when it can answer, turns a bare /resume into an arrow-key list.
	Picker SessionPicker
	// TermWidth returns the terminal width command output is laid out for;
	// nil or <= 0 does not wrap.
	TermWidth     func() int
	LSP           LSPController
	Debug         DebugController
	MCP           MCPController
	Background    BackgroundController
	Skills        *Catalog
	Agents        *agent.CustomAgentsCatalog
	ApproveAgents func(ctx context.Context, req ui.ProjectAgentsPrompt) (bool, error)
	EditAgentFile func(ctx context.Context, path string) (opened bool, notice string, err error)
	SandboxStatus *sandbox.Status
	// AgreeToMode asks the user whether they mean it before a mode that asks nothing any more
	// begins, which is named as /permissions lists it; nil never asks.
	AgreeToMode func(ctx context.Context, mode string) (bool, error)
	// SecretEnv is what startup did with the secrets exported in kode's
	// environment; nil leaves the line out.
	SecretEnv *config.SecretEnvStatus
	// ToolPacks says which tools the session offers; empty leaves the line out.
	ToolPacks string
	Setup     func(context.Context) (string, error)
	// CheckKey asks a provider for its models once, to see whether it accepts
	// its key; nil skips the check.
	CheckKey func(ctx context.Context, p config.ProviderConfig) ui.KeyCheck
	// ConnectProject asks about the project of this folder where that has to be, and
	// says why it is not connected to the memory-zone server, "" when it is.
	ConnectProject func(ctx context.Context) string
	// ProjectWaits reports whether the server is set up and only the word of the user
	// about the project of this folder is missing, as after its address has changed.
	ProjectWaits func(ctx context.Context) bool
	// CheckRemote probes a memory-zone server once with key; nil skips the check.
	CheckRemote func(ctx context.Context, baseURL string, key config.Secret) ui.KeyCheck
	// ChatGPT is the sign-in with ChatGPT, whose page OpenSignIn shows; nil where
	// nobody can sign in.
	ChatGPT    ChatGPTSignIn
	OpenSignIn func(ctx context.Context, address string)
	// Reload re-reads ~/.kode/config.yaml and ~/.kode/.env after /provider
	// saved a change and rebuilds the provider clients behind Models, keeping
	// the session's model choices; nil leaves the change to the next start.
	Reload func() (config.Config, error)
	// TUI switches the renderer; nil when output is not a terminal.
	TUI TUIController
	// Settings are what /config shows; none without a terminal.
	Settings []Setting
	// MemoryGraph reads the temporal memory graph for /memory; nil when it
	// is off.
	MemoryGraph memory.GraphReader
	// TellNote gives a note that the user pins to the conversation under way, which
	// has read MEMORY.md already.
	TellNote func(note string)
	// ShareNote saves a note that the user pins as a fact too, which the memory
	// server brings to their other machines.
	ShareNote func(ctx context.Context, note string) error
	// SyncFails reports whether the last try to reach the memory server has failed.
	SyncFails func(ctx context.Context) bool
	// ForgetFact ends the fact with this id; nil when memory is off.
	ForgetFact func(ctx context.Context, id string) error
	// SyncMemory syncs with the memory server now and says why it did not work;
	// nil when nothing is connected.
	SyncMemory func(context.Context) error
	// UserMemory is what the user wants in every project; OnUserMemory is told when it
	// changed.
	UserMemory   PinnedMemoryStore
	OnUserMemory func()
	// SharesWork reports whether the conversations and plans of this repository go to
	// the memory server, and ShareWork changes it.
	SharesWork func(context.Context) bool
	ShareWork  func(ctx context.Context, on bool) error
	// MemoryKey returns the workspace's remote_repo_key ("" when unknown)
	// from local git metadata only, for /memory sync.
	MemoryKey func(context.Context) string
	// MemoryProject is the id of that project on the server, "" when unknown.
	MemoryProject func(context.Context) string
	// GraphView shows the memory graph (*ui.Prompter); nil prints a plain
	// still frame.
	GraphView MemoryGraphViewer
	// GitStatus reads the worktree's branch and changed files for /cwd; ok
	// is false outside a git repository. Nil leaves the git line out.
	GitStatus func(ctx context.Context) (st GitStatus, ok bool, err error)
	// CopyText puts text on the clipboard for /copy and /cwd copy; nil without a
	// terminal. sure is false when only the terminal was asked, which may not do it.
	CopyText func(text string) (sure bool, err error)
	// Artifacts runs /artifacts with its argument (an artifact name or "");
	// nil when artifacts are not set up.
	Artifacts func(ctx context.Context, name string) (string, error)
	// Tasks is the whole task list as text, or that there is none.
	Tasks func() string
	// Conversation acts on the session the user is in.
	Conversation ConversationCommands
}

// ConversationCommands run the commands that need the session the user is in,
// each with the argument typed after it: /rewind and /fork with an optional
// turn, /rename with the new name, /export with an optional file, /worktrees
// with what to do to which, /diff with "session" or nothing, /loop with an
// interval and a prompt, /btw with a question. One that is nil is not available.
type ConversationCommands struct {
	Rewind, Rename, Fork, Export, Worktrees, Diff, Loop, Aside func(ctx context.Context, arg string) (string, error)
	Swarm, Teamwork, Goal, Recap, Study                        func(ctx context.Context, arg string) (Result, error)
	// Background moves the session to the background, with an optional
	// instruction. Stop and Limits are for a session that is there.
	Background, Stop, Limits func(ctx context.Context, arg string) (string, error)
	// Answers are those of the conversation for /copy, the last one first.
	Answers func() []Answer
	// MayExport says for RuleFor whether the model may have the conversation written to file, and
	// LoosensLimits whether a change of /limits lets the session use more.
	MayExport     func(ctx context.Context, file string) Ruling
	LoosensLimits func(args string) bool
	// RemoteControl shows the session on the page of kode web, for the phone.
	RemoteControl func(ctx context.Context, arg string) (string, error)
}

// artifactAlias is the second name of /artifacts.
const artifactAlias = "artifact"

func (r *Router) handleArtifacts(ctx context.Context, args string) (string, error) {
	if r.opts.Artifacts == nil {
		return "", errors.New("artifacts are not available in this session")
	}
	return r.opts.Artifacts(ctx, strings.TrimSpace(args))
}

func (r *Router) handleRewind(ctx context.Context, args string) (string, error) {
	return runOnSession(ctx, r.opts.Conversation.Rewind, args)
}

// onSession is a command that needs the session of the REPL.
func onSession(run func(context.Context, string) (string, error)) func(context.Context, string) (string, error) {
	return func(ctx context.Context, args string) (string, error) { return runOnSession(ctx, run, args) }
}

// runOnSession runs a command that needs the session of the REPL.
func runOnSession(ctx context.Context, run func(context.Context, string) (string, error), args string) (string, error) {
	if run == nil {
		return "", errors.New("not available in this session")
	}
	return run(ctx, strings.TrimSpace(args))
}

// MemoryGraphViewer shows the memory graph: the interactive view in the
// fullscreen renderer (interactive true once it is closed), one still frame
// otherwise.
type MemoryGraphViewer interface {
	ShowMemoryGraph(ctx context.Context, src ui.MemoryGraphSource, q ui.MemoryGraphQuery) (interactive bool, err error)
}

type handlerFunc func(ctx context.Context, args string) (string, error)

// turnHandlerFunc is a command that answers with a prompt to run as an agent
// turn (Result.AgentPrompt) instead of only printing output.
type turnHandlerFunc func(ctx context.Context, args string) (Result, error)

type commandEntry struct {
	spec    CommandSpec
	handler handlerFunc
	turn    turnHandlerFunc
}

// Router parses and dispatches "/..." commands.
type Router struct {
	opts Options // its Config is that of the start, see config
	live *liveConfig
	// besideTurn says that a turn runs, so that nothing it works with may change.
	besideTurn bool
	commands   map[string]commandEntry
}

// NewRouter constructs a Router with all built-in slash commands registered.
func NewRouter(opts Options) *Router {
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	r := &Router{opts: opts, live: &liveConfig{now: opts.Config}}
	r.registerBuiltins()
	return r
}

// exitAlias is the second name of /quit, handled directly by Dispatch.
const exitAlias = "exit"

// builtins has every built-in command name once builtinNames has run. It has no
// initializer, as /import, one of them, loads skills and so asks for the names.
var builtins struct {
	once  sync.Once
	names map[string]bool
}

// builtinNames takes the names from registerBuiltins itself, so a new built-in can never be
// shadowed by a skill of the same name.
func builtinNames() map[string]bool {
	builtins.once.Do(func() {
		r := &Router{}
		r.registerBuiltins()
		builtins.names = map[string]bool{exitAlias: true, permissionAlias: true, artifactAlias: true, agentAlias: true, backgroundAlias: true}
		for name := range r.commands {
			builtins.names[name] = true
		}
	})
	return builtins.names
}

// IsBuiltin says whether /name is a command of kode itself.
func IsBuiltin(name string) bool {
	return builtinNames()[canonicalName(name)]
}

// liveConfig is the config as the session has it, which a command beside a turn reads and changes
// like one between two turns.
type liveConfig struct {
	mu  sync.Mutex
	now config.Config
}

// config is the config as it is now. Its maps and lists are never changed in place.
func (r *Router) config() config.Config {
	r.live.mu.Lock()
	defer r.live.mu.Unlock()
	return r.live.now
}

func (r *Router) changeConfig(change func(c *config.Config)) {
	r.live.mu.Lock()
	defer r.live.mu.Unlock()
	change(&r.live.now)
}

// SetConfig has the commands go on with cfg, as after a live /setup reload.
func (r *Router) SetConfig(cfg config.Config) {
	r.changeConfig(func(c *config.Config) { *c = cfg })
}

// registerBuiltins is the single list of built-in commands. Handlers are bound
// but not called, so it also serves builtinNames on a zero Router.
func (r *Router) registerBuiltins() {
	r.commands = make(map[string]commandEntry)
	r.registerTurn(CommandSpec{
		Name:        "help",
		Description: "show commands and keys",
	}, r.handleHelp)
	r.register(CommandSpec{
		Name:        "clear",
		Description: "start over with an empty conversation",
	}, r.handleClear)
	r.register(CommandSpec{
		Name:        "compact",
		ArgHint:     "[focus]",
		Description: "summarize to free up context; focus says what to keep",
	}, r.handleCompact)
	r.register(CommandSpec{
		Name:        "model",
		ArgHint:     "[name [level]]",
		Description: "pick, add or switch models",
	}, r.handleModel)
	r.register(CommandSpec{
		Name:        "effort",
		ArgHint:     "[level]",
		Description: "how much the model thinks before it answers",
	}, r.handleEffort)
	r.register(CommandSpec{
		Name:        "context",
		Description: "show what fills the context of the model",
	}, r.handleContext)
	r.register(CommandSpec{
		Name:        "cost",
		Description: "show tokens and cost for this session",
	}, r.handleCost)
	r.register(CommandSpec{
		Name:        "doctor",
		Description: "check the setup: provider, sandbox, tools",
	}, r.handleDoctor)
	r.register(CommandSpec{
		Name:        "permissions",
		ArgHint:     "[cycle]",
		Description: "mode, allow/ask/deny rules, remote trust (also /permission)",
	}, r.handlePermissions)
	r.register(CommandSpec{
		Name:        "cwd",
		ArgHint:     "[copy]",
		Description: "show the working directory, git branch and project",
	}, r.handleCwd)
	r.registerTurn(CommandSpec{
		Name:        "init",
		ArgHint:     "[focus]",
		Description: "write or improve AGENTS.md for this repository",
	}, r.handleInit)
	r.registerTurn(CommandSpec{Name: "challenge", ArgHint: "[what]", Description: "a review: a sub-agent tries to break what was changed"}, handleChallenge)
	r.register(CommandSpec{
		Name:        "memory",
		ArgHint:     "[graph [entity]|facts [query]|sync|connect [url]|disconnect|add <note>|clear]",
		Description: "pinned notes, facts, memory graph and Memory Zone sync",
	}, r.handleMemory)
	r.register(CommandSpec{
		Name:        "artifacts",
		ArgHint:     "[name]",
		Description: "read, comment on and approve plans (also /artifact)",
	}, r.handleArtifacts)
	r.register(CommandSpec{
		Name:        "agents",
		ArgHint:     "[show <name>|create <name>|edit <name>|trust|untrust]",
		Description: "list, preview, create or trust sub-agents (also /agent)",
	}, r.handleAgents)
	r.register(CommandSpec{
		Name:        "resume",
		ArgHint:     "[id|name|latest|search <words>|delete]",
		Description: "continue a saved session, or find or delete one",
	}, r.handleResume)
	r.register(CommandSpec{
		Name:        "rename",
		ArgHint:     "<name>",
		Description: "name this session for /resume",
	}, r.handleRename)
	r.register(CommandSpec{
		Name:        "fork",
		ArgHint:     "[turn]",
		Description: "go on in a new session, from here or from before a turn",
	}, onSession(r.opts.Conversation.Fork))
	r.register(CommandSpec{
		Name:        "export",
		ArgHint:     "[file.md|file.json]",
		Description: "write this conversation to a file, secrets left out",
	}, onSession(r.opts.Conversation.Export))
	r.register(CommandSpec{
		Name:        "copy",
		ArgHint:     "[2 for the answer before the last]",
		Description: "copy the last answer, or a block of its code",
	}, r.handleCopy)
	r.register(CommandSpec{
		Name:        ui.TasksCommand,
		Description: "show all todos and what runs in the background",
	}, r.handleTasks)
	r.register(CommandSpec{
		Name:        "bashes",
		ArgHint:     "[id|kill <id>]",
		Description: "list, inspect or kill background shell processes",
	}, r.handleBashes)
	r.register(CommandSpec{
		Name:        "diff",
		ArgHint:     "[session]",
		Description: "see the uncommitted changes, or this session's, and comment",
	}, onSession(r.opts.Conversation.Diff))
	r.register(CommandSpec{
		Name:        "loop",
		ArgHint:     "<interval> [x<runs>] <prompt>|stop|resume",
		Description: "send a prompt again and again while this session is open",
	}, onSession(r.opts.Conversation.Loop))
	r.register(CommandSpec{
		Name:        ui.AsideCommand,
		ArgHint:     "[question]",
		Description: "ask something beside the work, in a panel of its own",
	}, onSession(r.opts.Conversation.Aside))
	r.register(CommandSpec{
		Name:        "worktrees",
		ArgHint:     "[name|apply <name>|commits <name>|remove <name>]",
		Description: "see and apply what sessions and tasks did in their copies",
	}, onSession(r.opts.Conversation.Worktrees))
	r.register(CommandSpec{
		Name:        "rewind",
		ArgHint:     "[turn]",
		Description: "undo file edits or rewind conversation (also esc esc)",
	}, r.handleRewind)
	r.register(CommandSpec{
		Name:        "lsp",
		ArgHint:     "[restart]",
		Description: "show language servers · restart them",
	}, r.handleLSP)
	r.register(CommandSpec{
		Name:        "debug",
		ArgHint:     "[status|stop]",
		Description: "show debugger session, breakpoints and locals · stop it",
	}, r.handleDebug)
	r.register(CommandSpec{
		Name:        "mcp",
		ArgHint:     "[tools|reconnect|enable|disable|trust|untrust|login|logout]",
		Description: "show, trust, reconnect or toggle MCP servers",
	}, r.handleMCP)
	r.registerSettings()
	r.registerTeams()
	r.registerFleet()
	r.register(CommandSpec{
		Name:        "quit",
		Description: "exit kode (also /exit)",
	}, nil)
}

// registerSettings adds the commands that change config.yaml.
func (r *Router) registerSettings() {
	r.register(CommandSpec{
		Name:        "config",
		ArgHint:     "[key=value]",
		Description: "settings for good, such as bell=off or tools.browser=on",
	}, r.handleConfig)
	r.register(CommandSpec{
		Name:        "tui",
		ArgHint:     "[fullscreen|classic]",
		Description: "show or switch the screen: fullscreen or classic",
		InConfig:    true,
	}, r.handleTUI)
	r.register(CommandSpec{
		Name:        "provider",
		Description: "add, edit or remove model providers",
	}, r.handleProvider)
	r.register(CommandSpec{
		Name:        "setup",
		Description: "set up the default provider; /provider adds more",
	}, r.handleSetup)
	r.register(CommandSpec{
		Name:        "import",
		Description: "take over skills and MCP servers from Claude Code",
	}, r.handleImport)
}

func (r *Router) register(spec CommandSpec, fn handlerFunc) {
	r.commands[spec.Name] = commandEntry{spec: spec, handler: fn}
}

func (r *Router) registerTurn(spec CommandSpec, fn turnHandlerFunc) {
	r.commands[spec.Name] = commandEntry{spec: spec, turn: fn}
}

// Commands returns all registered built-in commands, discovered SKILL.md commands
// and prompts of MCP servers, sorted deterministically by name.
func (r *Router) Commands() []CommandSpec {
	skillSpecs := r.mcpPromptSpecs()
	if r.opts.Skills != nil {
		skillSpecs = append(skillSpecs, r.opts.Skills.SlashSpecs()...)
	}
	out := make([]CommandSpec, 0, len(r.commands)+len(skillSpecs))
	for _, entry := range r.commands {
		if !entry.spec.InConfig && r.available(entry.spec.Name) {
			out = append(out, entry.spec)
		}
	}
	for _, sk := range skillSpecs {
		if _, collision := r.commands[sk.Name]; collision {
			continue
		}
		out = append(out, sk)
	}
	slices.SortFunc(out, func(a, b CommandSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// ParseSlash splits a "/name args" line, as textutil.SplitCommand.
func ParseSlash(line string) (name, args string, ok bool) { return textutil.SplitCommand(line) }

// IsLocal reports whether line is a command that works on the session it is typed in and
// asks no model, so that it is no task for another session.
func IsLocal(line string) bool {
	name, args, _ := ParseSlash(line)
	entry, known := NewRouter(Options{}).commands[canonicalName(name)]
	return known && (entry.turn == nil || name == "help" && args == "")
}

// DispatchBeside runs such a command beside a turn.
func (r *Router) DispatchBeside(ctx context.Context, line string) (Result, error) {
	if w, args := wayOf(line); w.asks == nil || !w.asks(args) {
		return r.DispatchAfar(ctx, line)
	}
	return r.beside(r.opts.Picker).Dispatch(context.WithValue(ctx, besideKey{}, true), line)
}

// DispatchAfar runs a command for somebody who is not at the terminal: it says as text what it
// would ask there.
func (r *Router) DispatchAfar(ctx context.Context, line string) (Result, error) {
	return r.beside(nil).Dispatch(context.WithValue(ctx, besideKey{}, true), line)
}

type besideKey struct{}

// IsBeside reports whether a command runs beside a turn, which must not see what it decides.
func IsBeside(ctx context.Context) bool { return ctx.Value(besideKey{}) != nil }

// beside is r with picker to ask the user.
func (r *Router) beside(picker SessionPicker) *Router {
	other := &Router{opts: r.opts, live: r.live, besideTurn: true}
	if other.opts.Picker = picker; picker == nil {
		other.opts.GraphView = nil
	}
	other.registerBuiltins()
	return other
}

// canonicalName is the name of the command that name is a second name of, or name.
func canonicalName(name string) string {
	switch name {
	case permissionAlias:
		return "permissions"
	case artifactAlias:
		return "artifacts"
	case agentAlias:
		return "agents"
	case backgroundAlias:
		return "bg"
	case exitAlias:
		return "quit"
	case remoteAliases[0], remoteAliases[1]:
		return "remote-control"
	}
	return name
}

// Dispatch executes line if it starts with "/". Normal chat lines return Handled=false.
func (r *Router) Dispatch(ctx context.Context, line string) (Result, error) {
	ctx = ui.OpenedByUser(ctx)
	name, args, ok := ParseSlash(line)
	if !ok {
		return Result{Handled: false}, nil
	}
	if name == "" {
		return r.handleHelp(ctx, "")
	}
	if name == "quit" || name == exitAlias {
		return Result{Handled: true, Quit: true}, nil
	}
	name = canonicalName(name)
	entry, ok := r.commands[name]
	if !ok {
		if r.opts.MCP != nil && strings.HasPrefix(name, mcpPromptPrefix) {
			return r.runMCPPrompt(ctx, name, args)
		}
		if r.opts.Skills != nil {
			builtin := r.opts.Skills.isBuiltin(name)
			if builtin && r.outsideGit(ctx) && !strings.Contains(args, "/pull/") {
				return Result{Handled: true}, fmt.Errorf("this is not a git repository, which /%s works on", name)
			}
			prompt, matched, err := r.opts.Skills.InvokeSlash(ctx, name, args)
			if matched {
				if err != nil {
					return Result{Handled: true}, err
				}
				res := Result{Handled: true, AgentPrompt: prompt}
				if !builtin { // a command of kode does what its name says
					res.Skill = name
				}
				return res, nil
			}
		}
		return Result{
			Handled: true,
			Output:  r.unknownCommand(name),
		}, nil
	}

	if entry.turn != nil {
		return entry.turn(ctx, args)
	}
	out, err := entry.handler(ctx, args)
	if err != nil {
		return Result{Handled: true}, err
	}
	return Result{Handled: true, Output: out}, nil
}

// outsideGit reports that the folder is in no git repository; what is not known is no
// reason to refuse.
func (r *Router) outsideGit(ctx context.Context) bool {
	if r.opts.GitStatus == nil {
		return false
	}
	_, ok, err := r.opts.GitStatus(ctx)
	return err == nil && !ok
}

func (r *Router) handleHelp(_ context.Context, args string) (Result, error) {
	if said, one, err := r.helpOn(args); one || err != nil {
		return Result{Handled: true, Output: said}, err
	}
	lay := r.helpPage(args)
	return Result{Handled: true, Output: lay(r.resultWidth()), Lay: lay}, nil
}

// helpOn is what /help says of one command, whose name or other name is asked. one is false for the
// pages of helpPage.
func (r *Router) helpOn(asked string) (said string, one bool, err error) {
	name := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(asked)), "/")
	if name == "" || slices.Contains([]string{"graph", "memory graph", "guide", "artifacts", artifactAlias}, name) {
		return "", false, nil
	}
	for _, s := range r.Commands() {
		if s.Name == canonicalName(name) {
			return strings.TrimSpace("/"+s.Name+" "+s.ArgHint) + "\n" + s.Description, true, nil
		}
	}
	return "", false, fmt.Errorf("there is no command /%s · /help lists them, /help guide tells how kode works", ui.TermSafe(name))
}

// helpPage is what /help shows about topic, for any width.
func (r *Router) helpPage(topic string) func(width int) string {
	switch strings.TrimPrefix(strings.ToLower(strings.TrimSpace(topic)), "/") {
	case "graph", "memory graph":
		return func(width int) string {
			return "memory graph keys (/memory graph):\n" + ui.FormatMemoryGraphKeys(width)
		}
	case "guide":
		return func(int) string { return strings.TrimSpace(guide) }
	case "artifacts", artifactAlias:
		return func(width int) string { return "artifact keys (/artifacts):\n" + ui.FormatArtifactKeys(width) }
	}
	specs := r.Commands()
	items := make([]ui.SlashItem, len(specs))
	for i, s := range specs {
		items[i] = ui.SlashItem{Name: s.Name, ArgHint: s.ArgHint, Description: s.Description, Project: s.Project}
	}
	keys := ui.HelpKeys
	if r.opts.TUI != nil && r.opts.TUI.Renderer() == config.TUIFullscreen {
		keys = slices.Concat(keys, ui.FullscreenHelpKeys)
	}
	return func(width int) string {
		return "commands:\n" + ui.FormatHelp(items, keys, width) +
			"\n\nhow kode works: /help guide\nkeys in the views: /help artifacts · /help graph"
	}
}

func (r *Router) handleTUI(ctx context.Context, args string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(args))
	if r.opts.TUI == nil {
		if name == "" {
			return "screen: classic (fullscreen needs a terminal)", nil
		}
		return "", errors.New("the screen can only be switched on a terminal")
	}
	switch name {
	case "":
		cur := r.opts.TUI.Renderer()
		other := config.TUIClassic
		if cur == config.TUIClassic {
			other = config.TUIFullscreen
		}
		return "screen: " + cur + "\n/tui " + other + " switches to " + other, nil
	case config.TUIFullscreen, config.TUIClassic:
		return r.opts.TUI.SetRenderer(ctx, name)
	}
	return "", errors.New("usage: /tui [fullscreen|classic]")
}

// resultWidth is the width output laid out in columns may use, so the
// renderer prints it under "└" unchanged; 0 means unknown (no wrapping).
func (r *Router) resultWidth() int {
	if r.opts.TermWidth == nil {
		return 0
	}
	return ui.CommandResultWidth(r.opts.TermWidth())
}

// shortPath shows p with the home directory as "~".
func (r *Router) shortPath(p string) string {
	return ui.TermSafe(ui.ShortenPath(p, r.opts.Workspace.UserHomeDir, 0))
}

func (r *Router) handleClear(ctx context.Context, _ string) (string, error) {
	const cleared = "conversation history cleared"
	if r.opts.Session != nil {
		if left := r.opts.Session.ClearHistory(ctx); left != "" {
			return cleared + " · /resume " + left + " goes back to it", nil
		}
	}
	return cleared, nil
}

func (r *Router) handleCompact(ctx context.Context, focus string) (string, error) {
	if r.opts.Compactor == nil {
		return "", errors.New("compaction controller is not initialized")
	}
	return r.opts.Compactor.Compact(ctx, strings.TrimSpace(focus))
}

// pickCancelled is the result of a picker closed with esc or ctrl+c.
const pickCancelled = "cancelled"

// pick runs the picker; ok is false when it was closed without a choice.
// Ctrl+C there cancels the picker, not the session, so it is no error.
func (r *Router) pick(ctx context.Context, title string, items []ui.PickItem) (int, bool, error) {
	idx, _, ok, err := r.pickKey(ctx, title, items)
	return idx, ok, err
}

// pickKey is pick that also reports which of the row's keys chose it.
func (r *Router) pickKey(ctx context.Context, title string, items []ui.PickItem) (int, rune, bool, error) {
	idx, key, ok, err := r.opts.Picker.PickKey(ctx, title, items)
	if cancelledByUser(err) {
		return 0, 0, false, nil
	}
	return idx, key, ok && err == nil, err
}

// cancelledByUser reports an error that only means the user pressed Ctrl+C
// in a dialog.
func cancelledByUser(err error) bool {
	return errors.Is(err, ui.ErrInputInterrupted) || errors.Is(err, context.Canceled)
}

func (r *Router) handleContext(context.Context, string) (string, error) {
	if r.opts.ContextUse == nil {
		return "", errors.New("there is no conversation here")
	}
	return r.opts.ContextUse()
}

func (r *Router) handleCost(ctx context.Context, _ string) (string, error) {
	if r.opts.Models == nil {
		return "", errors.New("model router is not initialized")
	}
	sum := r.opts.Models.Summary()
	cachePct := int(math.Round(sum.CacheHitRatio()))

	var b strings.Builder
	b.WriteString("session usage:")
	row := func(label, value string) { _, _ = fmt.Fprintf(&b, "\n  %-17s%s", label, value) }
	row("requests", ui.FormatInt(sum.Turns))
	row("input tokens", fmt.Sprintf("%s (cached %s · %d%%)", ui.FormatInt(sum.InputTokens), ui.FormatInt(sum.CachedInputTokens), cachePct))
	row("output tokens", ui.FormatInt(sum.OutputTokens))
	if speed := sum.TokensPerSecond(); speed > 0 {
		row("speed", fmt.Sprintf("%.0f tokens a second while the model writes", speed))
	}
	if sum.EmbeddingTokens > 0 {
		row("embedding tokens", ui.FormatInt(sum.EmbeddingTokens))
	}
	if sum.HasCostUSD {
		row("cost", fmt.Sprintf("$%.4f (estimated)", sum.TotalCostUSD))
	}
	head := "of that"
	for _, p := range r.opts.Models.Parts() { // which no line under an answer counts, or not by name
		cost := fmt.Sprintf("%s input tokens", ui.FormatInt(p.Used.InputTokens))
		if sum.HasCostUSD {
			cost = fmt.Sprintf("$%.4f", p.Used.TotalCostUSD)
		}
		row(head, fmt.Sprintf("%s for %s, in %d %s", cost, p.What, p.Used.Turns, textutil.Plural(p.Used.Turns, "request", "requests")))
		head = ""
	}
	switch left, err := r.opts.Models.Balance(ctx); {
	case err != nil:
		row("balance", "not known: "+ui.TermSafe(err.Error()))
	case left != "":
		row("balance", ui.TermSafe(left))
	}
	return b.String(), nil
}

func (r *Router) handleDoctor(ctx context.Context, _ string) (string, error) {
	var lines []string
	lines = append(lines, "kode diagnostics:")

	if r.opts.Workspace.ProjectRoot != "" {
		lines = append(lines, fmt.Sprintf("  [ok] workspace: %s (sessions and memory of it: ~/.kode/projects/%s)", r.shortPath(r.opts.Workspace.WorktreeRoot), r.opts.Workspace.RepoID))
	}
	if r.opts.Workspace.HomeDir != "" {
		shortHome := r.shortPath(r.opts.Workspace.HomeDir)
		info, err := os.Stat(r.opts.Workspace.HomeDir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			lines = append(lines, fmt.Sprintf("  [ok] home directory: %s (created with mode 0700 on first use)", shortHome))
		case err != nil:
			lines = append(lines, fmt.Sprintf("  [warn] home directory %s: %v", shortHome, err))
		case info.Mode().Perm()&0o077 != 0:
			lines = append(lines, fmt.Sprintf("  [warn] home permissions: %s has mode %04o, run chmod 700 on it", shortHome, info.Mode().Perm()))
		default:
			lines = append(lines, fmt.Sprintf("  [ok] home permissions: %s (%04o)", shortHome, info.Mode().Perm()))
		}
	}

	lines = append(lines, r.providerDoctorLines()...)

	if r.opts.CheckSQLite != nil {
		shortDB := r.shortPath(r.opts.Workspace.StateDBPath)
		if err := r.opts.CheckSQLite(ctx); err != nil {
			lines = append(lines, fmt.Sprintf("  [fail] sqlite: %s: %v", shortDB, err))
		} else {
			lines = append(lines, fmt.Sprintf("  [ok] sqlite: %s", shortDB))
		}
	}

	if r.opts.IndexStatus != nil {
		lines = append(lines, indexDoctorLine(ctx, r.opts.IndexStatus))
	}
	if r.opts.MemoryStatus != nil {
		if line, err := r.opts.MemoryStatus(ctx); err != nil {
			lines = append(lines, fmt.Sprintf("  [warn] memory: %v", err))
		} else if line != "" {
			lines = append(lines, "  [ok] memory: "+line)
		}
	}

	lines = append(lines, r.terminalDoctorLines(ctx)...)
	if r.opts.SandboxStatus != nil {
		sb := *r.opts.SandboxStatus
		switch {
		case r.sandboxOff():
			lines = append(lines, "  [warn] sandbox: "+r.whySandboxOff()+": commands run with all your rights")
		case sb.Available && sb.Coverage != "":
			lines = append(lines, "  [ok] sandbox: "+sb.Coverage)
		case sb.Available:
			lines = append(lines, fmt.Sprintf("  [ok] sandbox: %s (%s)", sb.Backend, sb.Detail))
		default:
			line := fmt.Sprintf("  [warn] sandbox: unavailable (%s)", sb.Detail)
			if sb.Coverage != "" {
				// Partial kernel support is not used: running "sandboxed" without the
				// network isolation the permission rules assume would be a false promise.
				line += "; kernel offers only " + sb.Coverage
			}
			lines = append(lines, line+"; every shell command will ask and project hooks are skipped")
		}
		if sb.Available && sb.Gap != nil {
			if gap := sb.Gap(ctx); gap != "" {
				lines = append(lines, "  [warn] sandbox: "+gap)
			}
		}
	}

	if line := secretEnvDoctorLine(r.opts.SecretEnv); line != "" {
		lines = append(lines, line)
	}

	lines = append(lines, r.toolDoctorLines()...)
	_ = r.opts.Skills.SlashSpecs() // has all of them read
	for _, notice := range r.opts.Skills.Notices() {
		lines = append(lines, "  [warn] skills: "+ui.TermSafe(notice))
	}
	for _, notice := range r.opts.Agents.Notices() {
		lines = append(lines, "  [warn] agents: "+ui.TermSafe(notice))
	}
	lines = append(lines, r.mcpDoctorLines()...)

	return strings.Join(lines, "\n"), nil
}

func (r *Router) terminalDoctorLines(ctx context.Context) []string {
	var lines []string
	if r.opts.Terminal != nil {
		lines = append(lines, "  [ok] terminal: "+ui.TermSafe(r.opts.Terminal()))
	}
	if r.opts.TerminalGap != nil {
		if gap := r.opts.TerminalGap(ctx); gap != "" {
			lines = append(lines, "  [warn] terminal: "+gap)
		}
	}
	return lines
}

// providerDoctorLines reports each model provider and the search provider.
func (r *Router) providerDoctorLines() []string {
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(r.config().Providers)) {
		p := r.config().Providers[name]
		switch {
		case p.SignIn != "":
			mark := "[ok]"
			if r.opts.ChatGPT == nil || !r.opts.ChatGPT.SignedIn() {
				mark = "[warn]"
			}
			lines = append(lines, fmt.Sprintf("  %s provider %s: %s, %s", mark, name, redactURL(p.BaseURL), r.signInStatus()))
		case !p.AWS.AccessKeyID.IsEmpty():
			lines = append(lines, fmt.Sprintf("  [ok] provider %s: %s, AWS access key, cache %s", name, redactURL(p.BaseURL), p.CacheMode))
		case p.APIKey.IsEmpty() && r.providerUsage(name) == "":
			lines = append(lines, fmt.Sprintf("  [info] provider %s: %s, unused, no key", name, redactURL(p.BaseURL)))
		case p.APIKey.IsEmpty() && config.IsLoopbackURL(p.BaseURL):
			lines = append(lines, fmt.Sprintf("  [ok] provider %s: %s, no key, which a server on this machine seldom wants", name, redactURL(p.BaseURL)))
		case p.APIKey.IsEmpty():
			lines = append(lines, fmt.Sprintf("  [warn] provider %s: %s, API key %s is not set · /provider", name, redactURL(p.BaseURL), p.KeySource()))
		default:
			lines = append(lines, fmt.Sprintf("  [ok] provider %s: %s, API key from %s, cache %s", name, redactURL(p.BaseURL), p.KeySource(), p.CacheMode))
		}
	}
	lines = append(lines, r.backupDoctorLines()...)
	if ws := r.config().Web.Search; ws.Enabled() {
		switch {
		case ws.Provider != "searxng" && ws.APIKey.IsEmpty():
			lines = append(lines, fmt.Sprintf("  [warn] web search %s: %s, API key %s is not set · /config", ws.Provider, redactURL(ws.URL), ws.APIKeyEnv))
		case ws.APIKeyEnv != "" && !ws.APIKey.IsEmpty():
			lines = append(lines, fmt.Sprintf("  [ok] web search %s: %s, API key from %s", ws.Provider, redactURL(ws.URL), ws.APIKeyEnv))
		default:
			lines = append(lines, fmt.Sprintf("  [ok] web search %s: %s", ws.Provider, redactURL(ws.URL)))
		}
	} else if slices.Contains(r.config().Tools.Packs, config.PackWeb) {
		lines = append(lines, "  [info] web search: off, so the agent opens pages but cannot look for them · /config")
	}
	return lines
}

// toolDoctorLines reports the tools offered to the model and the programs they use.
func (r *Router) toolDoctorLines() []string {
	var lines []string
	if r.opts.ToolPacks != "" {
		lines = append(lines, "  [ok] tool packs: "+r.opts.ToolPacks)
	}
	switch sh := procgroup.FindShell(r.opts.LookPath); {
	case sh.Path == "":
		lines = append(lines, "  [warn] shell: none of zsh, bash and sh found in PATH; commands cannot run")
	case sh.Name == "zsh":
		lines = append(lines, "  [ok] shell zsh: "+r.shortPath(sh.Path))
	default:
		lines = append(lines, fmt.Sprintf("  [info] shell %s: %s (zsh not found in PATH)", sh.Name, r.shortPath(sh.Path)))
	}
	for _, bin := range []string{"rg", "gofmt"} {
		if path, err := r.opts.LookPath(bin); err == nil {
			lines = append(lines, fmt.Sprintf("  [ok] tool %s: %s", bin, r.shortPath(path)))
		} else {
			lines = append(lines, fmt.Sprintf("  [info] tool %s: not installed", bin))
		}
	}
	if r.opts.LSP != nil {
		for _, st := range r.opts.LSP.Status() {
			if st.Installed {
				lines = append(lines, fmt.Sprintf("  [ok] language server %s: %s", st.Binary, r.shortPath(st.BinaryPath)))
			} else {
				lines = append(lines, fmt.Sprintf("  [info] language server %s: not installed", st.Binary))
			}
		}
	}
	return lines
}

// mcpDoctorLines reports every configured MCP server.
func (r *Router) mcpDoctorLines() []string {
	var lines []string
	if r.opts.MCP != nil {
		for _, st := range r.opts.MCP.Status() {
			switch {
			case !st.Enabled:
				lines = append(lines, fmt.Sprintf("  [info] mcp %s (%s): disabled", ui.TermSafe(st.Name), ui.TermSafe(string(st.Source))))
			case st.Trust != mcp.TrustTrusted:
				lines = append(lines, fmt.Sprintf("  [warn] mcp %s (%s): %s", ui.TermSafe(st.Name), ui.TermSafe(string(st.Source)), ui.TermSafe(string(st.Trust))))
			case st.State == mcp.ConnConnected:
				lines = append(lines, fmt.Sprintf("  [ok] mcp %s (%s): connected (%d %s)", ui.TermSafe(st.Name), ui.TermSafe(string(st.Source)), len(st.Tools), textutil.Plural(len(st.Tools), "tool", "tools")))
			case st.Error != "":
				lines = append(lines, fmt.Sprintf("  [warn] mcp %s (%s): %s", ui.TermSafe(st.Name), ui.TermSafe(string(st.Source)), ui.TermSafe(st.Error)))
			default:
				lines = append(lines, fmt.Sprintf("  [info] mcp %s (%s): %s", ui.TermSafe(st.Name), ui.TermSafe(string(st.Source)), ui.TermSafe(string(st.State))))
			}
		}
	}
	return lines
}

// secretEnvDoctorLine says whether API keys are still in kode's environment.
func secretEnvDoctorLine(st *config.SecretEnvStatus) string {
	switch {
	case st == nil:
		return ""
	case st.Exposed > 0:
		return fmt.Sprintf("  [warn] secrets: API keys exported in your shell are visible to commands kode runs on this machine; keep them in ~/.kode/.env (%d vars; %v)", st.Exposed, st.Err)
	case st.Err != nil:
		return fmt.Sprintf("  [warn] secrets: removed from kode's environment, but restoring them failed after %d vars: %v", st.Removed, st.Err)
	case st.Removed == 1:
		return "  [ok] secrets: removed from kode's environment (1 var)"
	case st.Removed > 0:
		return fmt.Sprintf("  [ok] secrets: removed from kode's environment (%d vars)", st.Removed)
	default:
		return "  [ok] secrets: none in kode's environment"
	}
}

// indexDoctorLine summarizes the code index of the current worktree.
func indexDoctorLine(ctx context.Context, status func(context.Context) (codeindex.IndexStatus, error)) string {
	st, err := status(ctx)
	if err != nil {
		return fmt.Sprintf("  [warn] index: %v", err)
	}
	emb := "embeddings off"
	if st.EmbeddingModel != "" {
		emb = fmt.Sprintf("embeddings %s (%d embedded, %d pending)", st.EmbeddingModel, st.EmbeddedChunks, st.PendingEmbeddings)
	}
	line := "  [info] index: not made yet; kode makes it when it first looks for code by its meaning, " + emb
	if st.Files > 0 || !st.LastSync.IsZero() {
		line = fmt.Sprintf("  [ok] index: %d %s in %d %s, %s",
			st.Files, textutil.Plural(st.Files, "file", "files"),
			st.Chunks, textutil.Plural(st.Chunks, "piece", "pieces"), emb)
	}
	if !st.LastSync.IsZero() {
		line += ", last looked at " + st.LastSync.Local().Format(time.DateTime)
	}
	if st.RemoteUpload != "" {
		line += "\n  [warn] " + ui.TermSafe(st.RemoteUpload)
	}
	return line
}

func defaultProviderName(p string) string {
	if p == "" {
		return "default"
	}
	return p
}

// redactURL hides a password in a base_url such as https://user:pass@proxy/v1,
// since /doctor output is easily shared on screen or pasted into an issue.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable base_url)"
	}
	return u.Redacted()
}

// relativeTime says how long ago t was: "just now", "5m ago", "3h ago",
// "yesterday", then the date.
func relativeTime(t, now time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	switch d := now.Sub(t); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d < 48*time.Hour:
		return "yesterday"
	}
	if t.Local().Year() == now.Local().Year() {
		return t.Local().Format("Jan 02")
	}
	return t.Local().Format(time.DateOnly)
}

func (r *Router) handleLSP(_ context.Context, args string) (string, error) {
	if r.opts.LSP == nil {
		return "lsp manager is not initialized", nil
	}
	trimmed := strings.TrimSpace(args)
	switch {
	case trimmed == "":
		statuses := r.opts.LSP.Status()
		if len(statuses) == 0 {
			return "no language servers configured", nil
		}
		var b strings.Builder
		b.WriteString("language servers:")
		down, missing := false, false
		for _, st := range statuses {
			switch {
			case st.Error != "":
				down = true
				_, _ = fmt.Fprintf(&b, "\n  [down]      %-11s %s · %s",
					st.Language, st.Binary, ui.TermSafe(st.Error))
			case st.Running:
				_, _ = fmt.Fprintf(&b, "\n  [running]   %-11s %s · %d open %s",
					st.Language, r.shortPath(st.BinaryPath), st.OpenDocuments, textutil.Plural(st.OpenDocuments, "file", "files"))
			case st.Installed:
				_, _ = fmt.Fprintf(&b, "\n  [installed] %-11s %s · starts on first use",
					st.Language, r.shortPath(st.BinaryPath))
			default:
				missing = true
				_, _ = fmt.Fprintf(&b, "\n  [missing]   %-11s %s · not installed",
					st.Language, st.Binary)
			}
		}
		if missing {
			b.WriteString("\nkode works without them; one that is installed shows it the mistakes in what it writes")
		}
		if down {
			b.WriteString("\n/lsp restart starts the servers that are down again")
		}
		return b.String(), nil

	case strings.EqualFold(trimmed, "restart"):
		if err := r.opts.LSP.Restart(); err != nil {
			return "", err
		}
		return "language servers stopped; they start again on the next edit or query", nil

	default:
		return "", errors.New("usage: /lsp [restart]")
	}
}

func (r *Router) handleSetup(ctx context.Context, args string) (string, error) {
	if strings.TrimSpace(args) != "" {
		return "", errors.New("usage: /setup")
	}
	if r.opts.Setup == nil {
		return "", errors.New("/setup is not available in this session")
	}
	out, err := r.opts.Setup(ctx)
	if err != nil {
		return out, err
	}
	return strings.Join(append([]string{out}, r.signOutOfUnused(ctx)...), "\n"), nil
}
