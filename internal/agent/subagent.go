package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultExploreMaxSteps = 40  // with 10, two of eleven explorations ended without an answer
	defaultTaskMaxSteps    = 300 // its tokens are limited too; one that wrote a chapter took 50, a reviewer was cut off at 25
	maxExploreSummaryBytes = 16 << 10
	maxToldBytes           = 2 << 10

	exploreSystemPrompt = `You are kode's read-only codebase explorer running in an isolated sub-agent context.
Investigate the user's query using read-only search and file tools, then return a concise, high-density technical summary citing exact file paths, line numbers, and symbol names.
Do not propose conversational filler and never use emojis.`

	taskSystemPrompt = `You are a focused kode task sub-agent operating with an isolated read-hash table and narrowed permissions.
Read every target file before editing it, complete the assigned task accurately, and return a concise plain-text summary of changes and verification results without emojis.`
)

// SubagentScope describes the isolated runtime identity and narrowed Authorizer
// bound to a spawned sub-agent's execution context.
type SubagentScope struct {
	Name       string
	Parent     string
	IsSubagent bool
	ReadOnly   bool
	Authorizer *Authorizer
	// OnFileChange is told each file its file tools changed; it may be nil.
	OnFileChange func(path string)
	// Carry keeps what ScopeBinder wants back when the same sub-agent is
	// resumed; nil when it cannot be.
	Carry *any
}

// WorktreeFactory provisions an isolated workspace ToolExecutor (e.g. a detached
// git worktree with its own *os.Root and ReadTracker) when task is called with worktree=true.
// reopen is "", or the worktreePath of a finished task that is resumed.
// cleanup runs when the task ends, with the files its file tools changed there
// in all its turns; a non-nil error (for example a worktree kept
// because it has uncommitted changes) is appended to the task result.
// Wrap the executor with InWorktree so the task lists the worktree's own skills.
type WorktreeFactory func(ctx context.Context, agentName string, childAuth *Authorizer, reopen string) (executor ToolExecutor, worktreePath string, cleanup func(changed []string) error, err error)

// InWorktree attaches to the executor of a worktree what is not that of the
// session there: the skill summaries, which a task running in it lists in
// <available_skills> instead of SubagentOptions.SkillsLoader, so that the list
// matches what its skill tool reads, and the keeper. note comes with the first
// that an agent is asked there.
func InWorktree(exec ToolExecutor, loader func() []SkillSummary, keeper Keeper, note string) ToolExecutor {
	return worktreeExecutor{ToolExecutor: exec, loader: loader, keeper: keeper, note: note}
}

type worktreeExecutor struct {
	ToolExecutor
	loader func() []SkillSummary
	keeper Keeper
	note   string
}

// DeferredSpecs passes on what the wrapped executor defers.
func (e worktreeExecutor) DeferredSpecs() []llm.ToolSpec {
	return deferredSpecs(e.ToolExecutor)
}

// skillToolName is the tool that loads a skill's instructions; explore sub-agents do not get it.
const skillToolName = "skill"

// SubagentOptions configures the built-in explore_codebase and task sub-agent tools.
type SubagentOptions struct {
	Router             LoopModelRouter
	ParentAuthorizer   *Authorizer
	HomeKodeDir        string
	UserHomeDir        string
	WorktreeRoot       string
	ProjectStateDir    string
	SkillsLoader       func() []SkillSummary
	CustomAgents       []CustomAgent
	CustomAgentsLoader func() []CustomAgent
	ExploreMaxSteps    int
	TaskMaxSteps       int
	// MaxTurnInputTokens caps the input tokens of one sub-agent, as
	// LoopOptions.MaxTurnInputTokens does.
	MaxTurnInputTokens int
	ScopeBinder        func(ctx context.Context, scope SubagentScope) context.Context
	WorktreeFactory    WorktreeFactory
	Keeper             Keeper // for those that work where the session does
	Hooks              TurnHooks
	LifecycleHooks     LifecycleHooks
	// ConfirmHookAsk asks the person about a task or explore_codebase call a
	// PreToolUse hook answered "ask" for. It returns the refusal, or nil when
	// the call may run; without it the call is refused.
	ConfirmHookAsk func(ctx context.Context, name, label, reason string) (*ToolResult, error)
	// Background lets task start work that goes on while the main agent does
	// other things. Now stamps when it did, and OnBackgroundTask, when set,
	// is told that a background task started or ended.
	Background       bool
	Now              func() time.Time
	OnBackgroundTask func(BackgroundTask)
	// Tiers lets task name the tier whose model does the work.
	Tiers bool
	// Offers reports whether the session has explore_codebase or task; nil
	// offers both.
	Offers func(name string) bool
}

func (o SubagentOptions) offers(name string) bool {
	return o.Offers == nil || o.Offers(name)
}

type exploreArgs struct {
	Query string   `json:"query"`
	Paths []string `json:"paths,omitempty"`
}

type taskArgs struct {
	Agent       string `json:"agent,omitempty"`
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
	Worktree    bool   `json:"worktree,omitempty"`
	Resume      string `json:"resume,omitempty"`
	Background  bool   `json:"background,omitempty"`
	Model       string `json:"model,omitempty"`
}

// SubagentExecutor wraps a base ToolExecutor, adding explore_codebase (read-only,
// fast_model) and task (write-capable or custom sub-agent, isolated ReadTracker &
// narrowed Authorizer).
type SubagentExecutor struct {
	base    ToolExecutor
	opts    SubagentOptions
	expSeq  atomic.Uint64
	taskSeq atomic.Uint64
	kept    keptTasks

	background backgroundTasks
	running    runningAgents

	agentsMu     sync.RWMutex
	frozenAgents []CustomAgent
	agentsByName map[string]CustomAgent

	snapMu      sync.Mutex
	exploreSnap *PrefixSnapshot
	taskSnap    *PrefixSnapshot
	customSnaps map[string]PrefixSnapshot
}

// NewExecutorWithSubagents decorates base with explore_codebase and task tools,
// capturing the active custom agents once for frozen session prefix invariance.
func NewExecutorWithSubagents(base ToolExecutor, opts SubagentOptions) *SubagentExecutor {
	if opts.ExploreMaxSteps <= 0 {
		opts.ExploreMaxSteps = defaultExploreMaxSteps
	}
	if opts.TaskMaxSteps <= 0 {
		opts.TaskMaxSteps = defaultTaskMaxSteps
	}
	s := &SubagentExecutor{
		base: base,
		opts: opts,
	}
	s.ReloadCustomAgents()
	return s
}

// ReloadCustomAgents refreshes the frozen custom-agent list and clears cached
// sub-agent prefix snapshots. Call only when starting a fresh session (/clear),
// never mid-session.
func (s *SubagentExecutor) ReloadCustomAgents() {
	var raw []CustomAgent
	if s.opts.CustomAgentsLoader != nil {
		raw = s.opts.CustomAgentsLoader()
	} else {
		raw = s.opts.CustomAgents
	}
	normalized, byName := normalizeFrozenAgents(raw)

	s.agentsMu.Lock()
	s.frozenAgents = normalized
	s.agentsByName = byName
	s.agentsMu.Unlock()

	s.snapMu.Lock()
	s.exploreSnap = nil
	s.taskSnap = nil
	s.customSnaps = nil
	s.snapMu.Unlock()
}

func normalizeFrozenAgents(in []CustomAgent) ([]CustomAgent, map[string]CustomAgent) {
	if len(in) == 0 {
		return nil, nil
	}
	byName := make(map[string]CustomAgent, len(in))
	out := make([]CustomAgent, 0, len(in))
	for _, item := range in {
		if item.Trust == AgentTrustUntrusted || item.Trust == AgentTrustModified || item.ShadowedBy != "" {
			continue
		}
		if ValidateAgentName(item.Name) != nil {
			continue
		}
		desc := descLine(item.Description)
		if desc == "" || strings.TrimSpace(item.Body) == "" {
			continue
		}
		if _, exists := byName[item.Name]; exists {
			continue
		}
		cp := cloneCustomAgent(item)
		cp.Description = desc
		if cp.MaxSteps > MaxCustomAgentSteps {
			cp.MaxSteps = MaxCustomAgentSteps
		}
		if cp.Trust == "" {
			cp.Trust = AgentTrustTrusted
		}
		byName[cp.Name] = cp
		out = append(out, cp)
	}
	slices.SortFunc(out, func(a, b CustomAgent) int {
		return cmp.Compare(a.Name, b.Name)
	})
	if len(out) > MaxCustomAgents {
		for _, dropped := range out[MaxCustomAgents:] {
			delete(byName, dropped.Name)
		}
		out = out[:MaxCustomAgents]
	}
	return out, byName
}

func (s *SubagentExecutor) snapshotCustomAgents() []CustomAgent {
	s.agentsMu.RLock()
	defer s.agentsMu.RUnlock()
	return cloneCustomAgents(s.frozenAgents)
}

func (s *SubagentExecutor) lookupCustomAgent(name string) (CustomAgent, bool) {
	s.agentsMu.RLock()
	defer s.agentsMu.RUnlock()
	if s.agentsByName == nil {
		return CustomAgent{}, false
	}
	a, ok := s.agentsByName[name]
	if !ok {
		return CustomAgent{}, false
	}
	return cloneCustomAgent(a), true
}

func exploreToolSpec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "explore_codebase",
		Description: "Have a fast model search and read the code in a context of its own, and get a short synthesis back.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {
      "type": "string",
      "description": "Specific technical question, symbol, or subsystem flow to locate and summarize."
    },
    "paths": {
      "type": "array",
      "items": { "type": "string" },
      "description": "Optional starting directories or file paths to prioritize."
    }
  },
  "required": ["query"]
}`),
	}
}

// tierParam is the parameter of the task tool that picks a tier; the tool has it
// only where the user has a strong model.
const tierParam = `
    "model": {
      "type": "string",
      "enum": ["main", "strong", "fast"],
      "description": "Whose work this is: strong for plans, hard decisions and reviews, fast for small chores; main without it."
    },`

func taskToolSpec(agents []CustomAgent, background, tiers bool) llm.ToolSpec {
	var desc strings.Builder
	desc.WriteString("Delegate a self-contained coding or verification sub-task to an isolated sub-agent with narrowed permissions. " +
		"Delegate only when you would have to read many files and still have several steps left; do small lookups yourself.")
	extraParams := ""
	if len(agents) > 0 {
		names := make([]string, len(agents))
		desc.WriteString("\nAvailable custom agents (omit agent for the default general task sub-agent):")
		for i, a := range agents {
			names[i] = a.Name
			desc.WriteString("\n- ")
			desc.WriteString(a.Name)
			desc.WriteString(": ")
			desc.WriteString(ui.TermSafe(a.Description))
		}
		enumJSON, _ := json.Marshal(names)
		extraParams = fmt.Sprintf(`
    "agent": {
      "type": "string",
      "enum": %s,
      "description": "Optional custom sub-agent name; omit to run the default general task sub-agent."
    },`, enumJSON)
	}
	if background {
		extraParams += backgroundParam
	}
	if tiers {
		extraParams += tierParam
	}
	return llm.ToolSpec{
		Name:        "task",
		Description: desc.String(),
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {` + extraParams + `
    "description": {
      "type": "string",
      "description": "Short 3-6 word label shown in UI prompts and status lines."
    },
    "prompt": {
      "type": "string",
      "description": "Complete task instructions, target files, and verification criteria."
    },
    "resume": {
      "type": "string",
      "description": "A task to send this prompt to, e.g. task-3, running or finished; it remembers its work."
    },
    "worktree": {
      "type": "boolean",
      "description": "When true, execute inside an isolated git worktree so parallel tasks do not collide logically."
    }
  },
  "required": ["description", "prompt"]
}`),
	}
}

// Specs returns all base tools plus explore_codebase and task sorted strictly by Name.
func (s *SubagentExecutor) Specs() []llm.ToolSpec {
	baseSpecs := s.base.Specs()
	out := make([]llm.ToolSpec, 0, len(baseSpecs)+2)
	out = append(out, baseSpecs...)
	if s.opts.offers("explore_codebase") {
		out = append(out, exploreToolSpec())
	}
	if s.opts.offers("task") {
		out = append(out, taskToolSpec(s.snapshotCustomAgents(), s.opts.Background, s.opts.Tiers))
	}
	slices.SortFunc(out, func(a, b llm.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// Risk classifies explore_codebase as ToolRiskReadOnly and task as ToolRiskSubagent,
// but for a message to a task that runs.
func (s *SubagentExecutor) Risk(name string, args json.RawMessage) (ToolRisk, string) {
	switch name {
	case "explore_codebase":
		var a exploreArgs
		_ = json.Unmarshal(args, &a)
		q := truncateStringBytes(strings.TrimSpace(a.Query), 72)
		return ToolRiskReadOnly, "explore_codebase: " + q
	case "task":
		var a taskArgs
		_ = json.Unmarshal(args, &a)
		desc := truncateStringBytes(strings.TrimSpace(a.Description), 72)
		resume := strings.TrimSpace(a.Resume)
		if ag := cmp.Or(resume, strings.TrimSpace(a.Agent)); ag != "" {
			risk := ToolRiskSubagent
			if s.background.isRunning(resume) {
				risk = ToolRiskEditFile // messages arrive in the order the model wrote them
			}
			return risk, fmt.Sprintf("task(%s): %s", ui.TermSafe(truncateStringBytes(ag, 32)), desc)
		}
		return ToolRiskSubagent, "task: " + desc
	default:
		return s.base.Risk(name, args)
	}
}

// Execute dispatches explore_codebase, task, or underlying workspace tools.
func (s *SubagentExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	switch name {
	case "explore_codebase":
		return s.executeSubagentTool(ctx, name, args, func(c context.Context, a json.RawMessage) (ToolResult, error) {
			return s.runExplore(c, a)
		})
	case "task":
		return s.executeSubagentTool(ctx, name, args, s.runTask)
	default:
		return s.base.Execute(ctx, name, args)
	}
}

func (s *SubagentExecutor) executeSubagentTool(
	ctx context.Context,
	name string,
	args json.RawMessage,
	run func(context.Context, json.RawMessage) (ToolResult, error),
) (ToolResult, error) {
	if !s.opts.offers(name) {
		return ToolResult{Content: fmt.Sprintf("unknown tool %q", name), IsError: true}, nil
	}
	if note := sharedSpend(ctx).stopNote(); note != "" {
		return ToolResult{Content: name + ": " + note + " Do the rest yourself.", Summary: "over the token cap", IsError: true}, nil
	}
	if s.opts.LifecycleHooks == nil {
		return run(ctx, args)
	}
	ev, _ := toolEventFrom(ctx)
	agentName := ev.AgentName
	if agentName == "" {
		agentName = "main"
	}
	dec, err := s.opts.LifecycleHooks.PreToolUse(ctx, agentName, name, ev.CallID, args)
	if err != nil {
		return ToolResult{}, err
	}
	if dec.Blocked {
		return ToolResult{
			Content: dec.Reason,
			Summary: dec.Summary,
			IsError: true,
		}, nil
	}
	if len(dec.UpdatedInput) > 0 {
		args = dec.UpdatedInput
	}
	if dec.ForceAsk != "" {
		refused, askErr := s.confirmHookAsk(ctx, name, args, dec.ForceAsk)
		if askErr != nil {
			return ToolResult{}, askErr
		}
		if refused != nil {
			return *refused, nil
		}
	}
	res, err := run(ctx, args)
	if err != nil || res.UserRejected {
		return res, err
	}
	postCtx, postErr := s.opts.LifecycleHooks.PostToolUse(ctx, agentName, name, ev.CallID, args, res.Content, res.IsError)
	if postErr != nil {
		return ToolResult{}, postErr
	}
	var extras []string
	if dec.Context != "" {
		extras = append(extras, dec.Context)
	}
	if postCtx != "" {
		extras = append(extras, postCtx)
	}
	if len(extras) > 0 {
		res.Content = strings.TrimRight(res.Content, "\n") + "\n\n" + strings.Join(extras, "\n\n")
	}
	return res, nil
}

// confirmHookAsk puts a PreToolUse "ask" about a sub-agent call, shown as it
// will run, to the person. It returns nil when the call may run.
func (s *SubagentExecutor) confirmHookAsk(ctx context.Context, name string, args json.RawMessage, reason string) (*ToolResult, error) {
	if s.opts.ConfirmHookAsk == nil {
		return &ToolResult{
			Content: fmt.Sprintf("%s requires interactive approval (PreToolUse hook: %s)", name, ui.ClipOneLine(reason, 200)),
			Summary: "approval required",
			IsError: true,
		}, nil
	}
	_, label := s.Risk(name, args)
	return s.opts.ConfirmHookAsk(ctx, name, label, reason)
}

func (s *SubagentExecutor) runExplore(ctx context.Context, raw json.RawMessage) (ToolResult, error) {
	var args exploreArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return InvalidToolArguments("explore_codebase", err), nil
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return ToolResult{Content: "explore_codebase: query is required", IsError: true}, nil
	}

	agentName := fmt.Sprintf("explore-%d", s.expSeq.Add(1))
	roExec := &readOnlyExecutor{base: s.base}

	snap, err := s.getOrCaptureExploreSnapshot(roExec)
	if err != nil {
		return ToolResult{}, err
	}

	sess, err := NewSession(SessionOptions{
		PrebuiltSnapshot: &snap,
		Keeper:           s.opts.Keeper,
	})
	if err != nil {
		return ToolResult{}, err
	}

	var childAuth *Authorizer
	if s.opts.ParentAuthorizer != nil {
		childAuth = s.opts.ParentAuthorizer.NarrowChild(true, nil)
	}

	parent, _ := toolEventFrom(ctx)
	loop := NewLoop(LoopOptions{
		AgentName:          agentName,
		IsSubagent:         true,
		UseFastModel:       true,
		MaxSteps:           s.opts.ExploreMaxSteps,
		MaxTurnInputTokens: s.opts.MaxTurnInputTokens,
		Session:            sess,
		// Sub-agents get their context from the parent's request.
		DisableAutoRecall: true,
		Router:            s.opts.Router,
		Executor:          roExec,
		LifecycleHooks:    s.opts.LifecycleHooks,
		ScopeContext:      s.bindScope(SubagentScope{Name: agentName, Parent: parent.AgentName, IsSubagent: true, ReadOnly: true, Authorizer: childAuth}),
	})

	prompt := query
	if len(args.Paths) > 0 {
		prompt += "\nFocus paths: " + strings.Join(args.Paths, ", ")
	}

	out, err := s.runChild(ctx, loop, childStart{name: agentName, prompt: prompt}, s.opts.Hooks)
	if err != nil {
		return ToolResult{}, err
	}

	// Cut the reply here so childResult's notice after it is never cut off.
	if reply := strings.TrimSpace(out.FinalMessage.Content); len(reply) > maxExploreSummaryBytes {
		out.FinalMessage.Content = truncateStringBytes(reply, maxExploreSummaryBytes) +
			fmt.Sprintf("\n[explore_codebase summary truncated to %d KiB]", maxExploreSummaryBytes>>10)
	}
	return childResult(agentName, out, fmt.Sprintf("%d steps", out.Steps)), nil
}

// bindScope gives the loop of a sub-agent the scope its tools run in.
func (s *SubagentExecutor) bindScope(scope SubagentScope) func(context.Context) context.Context {
	if s.opts.ScopeBinder == nil {
		return nil
	}
	return func(ctx context.Context) context.Context { return s.opts.ScopeBinder(ctx, scope) }
}

// childResult turns a sub-agent's outcome into the result its parent gets. A
// sub-agent that did not finish says so in Content, the only part of a result
// a provider receives, and so does one the user spoke to.
func childResult(agentName string, out childOutcome, summary string) ToolResult {
	res := childAnswer(agentName, out, summary)
	if len(out.told) > 0 && !res.UserRejected {
		res.Content += fmt.Sprintf("\n[while it worked, the user told %s: %s]", agentName, textutil.Cut(strings.Join(out.told, " / "), maxToldBytes, " [cut; the user said more]"))
	}
	return res
}

func childAnswer(agentName string, out childOutcome, summary string) ToolResult {
	if out.stopped {
		content := fmt.Sprintf("[The user stopped %s before it was done. Do not start it again unless the user asks.]", agentName)
		if out.lastSaid != "" {
			content += "\nThe last thing it said:\n" + truncateStringBytes(out.lastSaid, maxExploreSummaryBytes)
		}
		return ToolResult{Content: content, Summary: summary + ", stopped by you", IsError: true}
	}
	if out.StoppedByUser {
		return ToolResult{
			Content:      fmt.Sprintf("[%s stopped: user declined action]", agentName),
			Summary:      "stopped by user",
			IsError:      true,
			UserRejected: true,
		}
	}
	reply := strings.TrimSpace(out.FinalMessage.Content)
	if !out.Incomplete {
		return ToolResult{Content: reply, Summary: summary}
	}
	lines := []string{out.Notice, fmt.Sprintf("[%s did not finish; check what it did before relying on it]", agentName)}
	// A step without text already carries the notice as its reply.
	if reply != "" && reply != out.Notice {
		lines = append([]string{reply}, lines...)
	}
	return ToolResult{Content: strings.Join(lines, "\n"), Summary: summary + ", did not finish", IsError: true}
}

// childStart is what a sub-agent starts with.
type childStart struct {
	name, prompt string
	background   bool
}

// childReport tells the OnSubagent hook about one run of a sub-agent.
type childReport struct {
	report func(SubagentEvent)
	about  SubagentEvent
	total  int    // tokens so far
	wrote  int    // KB of the call it writes, as last reported
	said   string // its last reply
}

func newChildReport(parent ToolEvent, start childStart, progress TurnHooks) *childReport {
	r := &childReport{report: progress.OnSubagent, about: SubagentEvent{Name: start.name, Parent: parent, Background: start.background}}
	if r.report == nil {
		r.report = func(SubagentEvent) { /* there is no progress to tell anyone */ }
	}
	r.tell(SubagentStarted, start.prompt)
	return r
}

func (r *childReport) tell(kind SubagentEventKind, text string) {
	ev := r.about
	ev.Kind, ev.Text, ev.Tokens = kind, text, r.total
	r.report(ev)
}

// hooks are those of the sub-agent's turns. The loop calls OnUsage and OnReply
// on its own goroutine before the turn returns, so r needs no lock.
func (r *childReport) hooks(progress TurnHooks) TurnHooks {
	return TurnHooks{
		OnToolStart: progress.OnToolStart,
		OnToolDone:  progress.OnToolDone,
		// In its own view: between the lines of the conversation it said nothing of whose it was.
		OnBudgetAction: func(act BudgetAction) { r.tell(SubagentSaid, act.Summary) },
		OnUsage: func(u llm.TokenUsage, costUSD float64) {
			r.total += max(0, u.InputTokens) + max(0, u.OutputTokens)
			r.tell(SubagentProgress, "")
			if progress.OnUsage != nil {
				progress.OnUsage(u, costUSD)
			}
		},
		OnReply: func(text string) {
			r.said = text
			r.tell(SubagentSaid, text)
		},
		OnStreamDelta: func(ev llm.StreamEvent) error {
			if kb := ev.ToolBytes >> 10; kb != r.wrote {
				if r.wrote = kb; kb > 0 {
					about := r.about
					about.Kind, about.Text, about.Written, about.Tokens = SubagentWriting, ev.ToolName, ev.ToolBytes, r.total
					r.report(about)
				}
			}
			return nil
		},
	}
}

// finish reports how it ended; idle says that it can be told more.
func (r *childReport) finish(out childOutcome, err error, idle bool) {
	r.about.Err, r.about.StoppedByUser, r.about.Declined, r.about.Idle = err, out.stopped, out.StoppedByUser, idle
	final := ""
	if err == nil && !out.stopped && !out.StoppedByUser {
		final = strings.TrimSpace(out.FinalMessage.Content)
	}
	r.tell(SubagentFinished, final)
}

// runChild runs a sub-agent with the progress hooks of progress and reports its
// start, what it says, its running token total and its end through its
// OnSubagent, naming the tool call that started it.
func (s *SubagentExecutor) runChild(ctx context.Context, loop *Loop, start childStart, progress TurnHooks) (childOutcome, error) {
	parent, _ := toolEventFrom(ctx)
	r := newChildReport(parent, start, progress)
	out, err := s.runTurns(ctx, loop, start, r.hooks(progress))
	out.lastSaid = r.said
	r.finish(out, err, false)
	if err != nil && !start.background && ctx.Err() == nil && !errors.Is(err, llm.ErrSpendCap) {
		// Its own failure: the agent that started it goes on, and so do those beside it.
		out.Incomplete, out.Notice = true, "[it failed: "+err.Error()+"]"
		out.FinalMessage.Content = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(out.FinalMessage.Content), InterruptedNote))
		return out, nil
	}
	return out, err
}

// getOrCaptureExploreSnapshot shares one snapshot between explorers.
func (s *SubagentExecutor) getOrCaptureExploreSnapshot(roExec ToolExecutor) (PrefixSnapshot, error) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if s.exploreSnap != nil {
		return *s.exploreSnap, nil
	}
	snap, err := CapturePrefixSnapshot(PrefixOptions{
		BaseSystemPrompt: exploreSystemPrompt,
		HomeKodeDir:      s.opts.HomeKodeDir,
		UserHomeDir:      s.opts.UserHomeDir,
		WorktreeRoot:     s.opts.WorktreeRoot,
		ReadRules:        s.opts.ParentAuthorizer,
		Tools:            roExec.Specs(),
	})
	if err != nil {
		return PrefixSnapshot{}, err
	}
	s.exploreSnap = &snap
	return snap, nil
}

// getOrCaptureTaskSnapshot shares one snapshot between tasks in the main
// workspace; a task in its own worktree, workDir, gets its own.
func (s *SubagentExecutor) getOrCaptureTaskSnapshot(taskExec ToolExecutor, isolatedWorktree bool, workDir string, skillsLoader func() []SkillSummary) (PrefixSnapshot, error) {
	if isolatedWorktree {
		return CapturePrefixSnapshot(PrefixOptions{
			BaseSystemPrompt: taskSystemPrompt,
			HomeKodeDir:      s.opts.HomeKodeDir,
			UserHomeDir:      s.opts.UserHomeDir,
			WorktreeRoot:     s.opts.WorktreeRoot,
			ReadRules:        s.opts.ParentAuthorizer,
			WorkingDir:       workDir,
			ProjectStateDir:  s.opts.ProjectStateDir,
			Tools:            taskExec.Specs(),
			SkillsLoader:     skillsLoader,
		})
	}
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if s.taskSnap != nil {
		return *s.taskSnap, nil
	}
	snap, err := CapturePrefixSnapshot(PrefixOptions{
		BaseSystemPrompt: taskSystemPrompt,
		HomeKodeDir:      s.opts.HomeKodeDir,
		UserHomeDir:      s.opts.UserHomeDir,
		WorktreeRoot:     s.opts.WorktreeRoot,
		ReadRules:        s.opts.ParentAuthorizer,
		ProjectStateDir:  s.opts.ProjectStateDir,
		Tools:            taskExec.Specs(),
		SkillsLoader:     s.opts.SkillsLoader,
	})
	if err != nil {
		return PrefixSnapshot{}, err
	}
	s.taskSnap = &snap
	return snap, nil
}

func (s *SubagentExecutor) getOrCaptureCustomSnapshot(
	def CustomAgent,
	customExec ToolExecutor,
	effectiveReadOnly bool,
	isolatedWorktree bool,
	workDir string,
	skillsLoader func() []SkillSummary,
) (PrefixSnapshot, error) {
	opts := s.customPrefix(def, customExec, effectiveReadOnly, workDir, skillsLoader)
	if isolatedWorktree {
		return CapturePrefixSnapshot(opts)
	}
	cacheKey := def.Name + "|ro=" + strconv.FormatBool(effectiveReadOnly)
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if s.customSnaps != nil {
		if snap, ok := s.customSnaps[cacheKey]; ok {
			return snap, nil
		}
	}
	snap, err := CapturePrefixSnapshot(opts)
	if err != nil {
		return PrefixSnapshot{}, err
	}
	if s.customSnaps == nil {
		s.customSnaps = make(map[string]PrefixSnapshot)
	}
	s.customSnaps[cacheKey] = snap
	return snap, nil
}

// customPrefix is what the prefix of a custom agent is made of.
func (s *SubagentExecutor) customPrefix(def CustomAgent, exec ToolExecutor, readOnly bool, workDir string, skills func() []SkillSummary) PrefixOptions {
	return PrefixOptions{
		BaseSystemPrompt: ComposeCustomAgentSystemPrompt(def, readOnly),
		HomeKodeDir:      s.opts.HomeKodeDir,
		UserHomeDir:      s.opts.UserHomeDir,
		WorktreeRoot:     s.opts.WorktreeRoot,
		ReadRules:        s.opts.ParentAuthorizer,
		WorkingDir:       workDir,
		ProjectStateDir:  s.opts.ProjectStateDir,
		Tools:            exec.Specs(),
		SkillsLoader:     skills,
	}
}

// customAgentExecutor strictly narrows both Specs() and Execute() for a custom
// sub-agent: it can only expose tools already registered in base, never enables
// task/explore_codebase/ask_user/plan_submit, intersects with def.Tools when
// specified, and under read_only (or parent ModePlan) forbids write, shell, and
// network tools.
type customAgentExecutor struct {
	base      ToolExecutor
	def       CustomAgent
	readOnly  bool
	childAuth *Authorizer
	baseSet   map[string]bool
	allowSet  map[string]bool
}

func newCustomAgentExecutor(base ToolExecutor, def CustomAgent, effectiveReadOnly bool, childAuth *Authorizer) *customAgentExecutor {
	baseSpecs := base.Specs()
	baseSet := make(map[string]bool, len(baseSpecs))
	for _, sp := range slices.Concat(baseSpecs, deferredSpecs(base)) {
		baseSet[sp.Name] = true
	}
	var allowSet map[string]bool
	if def.HasTools {
		allowSet = make(map[string]bool, len(def.Tools))
		for _, tName := range def.Tools {
			allowSet[tName] = true
		}
		// It gets every tool it may call, so there is nothing to find.
		delete(allowSet, ToolSearchName)
		delete(allowSet, UseToolName)
	}
	return &customAgentExecutor{
		base:      base,
		def:       def,
		readOnly:  effectiveReadOnly,
		childAuth: childAuth,
		baseSet:   baseSet,
		allowSet:  allowSet,
	}
}

func (c *customAgentExecutor) allowsToolSpec(name string) bool {
	if !c.baseSet[name] || isForbiddenCustomSubagentTool(name) {
		return false
	}
	if c.def.HasTools && !c.allowSet[name] {
		return false
	}
	if c.readOnly {
		if isKnownNonReadOnlyTool(name) {
			return false
		}
		risk, _ := c.base.Risk(name, nil)
		if risk != ToolRiskReadOnly {
			return false
		}
	}
	return true
}

// missingTools says which tools of the definition the session does not have,
// and whether the agent has any left.
func (c *customAgentExecutor) missingTools() (note string, usable bool) {
	missing := slices.DeleteFunc(slices.Clone(c.def.Tools), func(name string) bool { return c.baseSet[name] })
	if len(missing) == 0 {
		return "", true
	}
	return fmt.Sprintf("[this session does not offer %s, which custom agent %q names]\n", ui.TermSafe(strings.Join(missing, ", ")), c.def.Name), len(c.Specs()) > 0
}

// Specs lists what the definition names. Deferred tools are among them only
// when named: there are few then, and the agent should not have to search.
func (c *customAgentExecutor) Specs() []llm.ToolSpec {
	baseSpecs := c.base.Specs()
	if c.def.HasTools {
		baseSpecs = slices.Concat(baseSpecs, deferredSpecs(c.base))
	}
	out := make([]llm.ToolSpec, 0, len(baseSpecs))
	for _, sp := range baseSpecs {
		if c.allowsToolSpec(sp.Name) {
			out = append(out, sp)
		}
	}
	slices.SortFunc(out, func(a, b llm.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

func (c *customAgentExecutor) Risk(name string, args json.RawMessage) (ToolRisk, string) {
	return c.base.Risk(name, args)
}

func (c *customAgentExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	if !c.baseSet[name] || isForbiddenCustomSubagentTool(name) || (c.def.HasTools && !c.allowSet[name]) {
		return ToolResult{
			Content: fmt.Sprintf("tool %q is not permitted for custom sub-agent %q", ui.TermSafe(name), c.def.Name),
			IsError: true,
		}, nil
	}
	liveReadOnly := c.readOnly || (c.childAuth != nil && c.childAuth.Mode() == ModePlan)
	if liveReadOnly {
		risk, _ := c.base.Risk(name, args)
		if isKnownNonReadOnlyTool(name) || risk != ToolRiskReadOnly {
			return ToolResult{
				Content: fmt.Sprintf("tool %q is forbidden in read-only custom sub-agent %q", ui.TermSafe(name), c.def.Name),
				IsError: true,
			}, nil
		}
	}
	return c.base.Execute(ctx, name, args)
}

// readOnlyExecutor strictly filters Specs() and Execute() to ToolRiskReadOnly tools,
// preventing explore_codebase from ever invoking file edits, shell commands, or sub-agents.
// It also drops the skill tool: the explore prompt carries no <available_skills>,
// and skill instructions direct work an explorer does not do.
type readOnlyExecutor struct {
	base ToolExecutor
}

func (r *readOnlyExecutor) Specs() []llm.ToolSpec {
	all := r.base.Specs()
	out := make([]llm.ToolSpec, 0, len(all))
	for _, sp := range all {
		risk, _ := r.base.Risk(sp.Name, nil)
		if risk == ToolRiskReadOnly && !readOnlyExcludedTool(sp.Name) {
			out = append(out, sp)
		}
	}
	return out
}

// actsOutside reports whether a tool acts through another program: an MCP
// server, a debugger, a browser or an app of the user. No read-only agent gets one.
func actsOutside(name string) bool {
	name = strings.TrimSpace(name)
	return strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "debug_") || strings.HasPrefix(name, "browser_") || strings.HasPrefix(name, "desktop_")
}

func readOnlyExcludedTool(name string) bool {
	if actsOutside(name) {
		return true
	}
	switch name {
	case "explore_codebase", "task", ToolSearchName, UseToolName, skillToolName, "ask_user", "start_mode", "wake_me", "web_fetch", "web_search", "bash_output", "bash_kill", "terminal_start", "terminal_type":
		return true
	default:
		return false
	}
}

func (r *readOnlyExecutor) Risk(name string, args json.RawMessage) (ToolRisk, string) {
	return r.base.Risk(name, args)
}

func (r *readOnlyExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	if readOnlyExcludedTool(name) {
		return ToolResult{
			Content: fmt.Sprintf("tool %q is forbidden in read-only explore_codebase sub-agent", name),
			IsError: true,
		}, nil
	}
	risk, _ := r.base.Risk(name, args)
	if risk != ToolRiskReadOnly {
		return ToolResult{
			Content: fmt.Sprintf("tool %q is forbidden in read-only explore_codebase sub-agent", name),
			IsError: true,
		}, nil
	}
	return r.base.Execute(ctx, name, args)
}

// taskScopedExecutor is what the default task sub-agent works with: all but
// what asks the person and what starts another sub-agent. It has a context of
// its own already, so handing its work on would only double the cost, and the
// user gets as many sub-agents as were asked for.
type taskScopedExecutor struct {
	ToolExecutor
}

func (t taskScopedExecutor) Specs() []llm.ToolSpec {
	specs := slices.Clone(t.ToolExecutor.Specs())
	return slices.DeleteFunc(specs, func(sp llm.ToolSpec) bool { return isForbiddenCustomSubagentTool(sp.Name) })
}

func (t taskScopedExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	if name == "task" || name == "explore_codebase" {
		return ToolResult{
			Content: "a sub-agent cannot start another; do it directly with the available tools",
			IsError: true,
		}, nil
	}
	return t.ToolExecutor.Execute(ctx, name, args)
}
