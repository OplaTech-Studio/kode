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

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultExploreMaxSteps = 10
	defaultTaskMaxSteps    = 25
	maxExploreSummaryBytes = 16 << 10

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
	IsSubagent bool
	ReadOnly   bool
	Authorizer *Authorizer
}

// WorktreeFactory provisions an isolated workspace ToolExecutor (e.g. a detached
// git worktree with its own *os.Root and ReadTracker) when task is called with worktree=true.
// cleanup runs when the task ends; a non-nil error (for example a worktree kept
// because it has uncommitted changes) is appended to the task result.
// Wrap the executor with WithSkills so the task lists the worktree's own skills.
type WorktreeFactory func(ctx context.Context, agentName string, childAuth *Authorizer) (executor ToolExecutor, worktreePath string, cleanup func() error, err error)

// WithSkills attaches the skill summaries of a worktree to its executor. A
// task running there lists these in <available_skills> instead of
// SubagentOptions.SkillsLoader, so the list matches what its skill tool reads.
func WithSkills(exec ToolExecutor, loader func() []SkillSummary) ToolExecutor {
	return skillsExecutor{ToolExecutor: exec, loader: loader}
}

type skillsExecutor struct {
	ToolExecutor
	loader func() []SkillSummary
}

// DeferredSpecs passes on what the wrapped executor defers.
func (e skillsExecutor) DeferredSpecs() []llm.ToolSpec {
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
	ScopeBinder        func(ctx context.Context, scope SubagentScope) context.Context
	WorktreeFactory    WorktreeFactory
	Hooks              TurnHooks
	LifecycleHooks     LifecycleHooks
	// ConfirmHookAsk asks the person about a task or explore_codebase call a
	// PreToolUse hook answered "ask" for. It returns the refusal, or nil when
	// the call may run; without it the call is refused.
	ConfirmHookAsk func(ctx context.Context, name, label, reason string) (*ToolResult, error)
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
}

// SubagentExecutor wraps a base ToolExecutor, adding explore_codebase (read-only,
// fast_model) and task (write-capable or custom sub-agent, isolated ReadTracker &
// narrowed Authorizer).
type SubagentExecutor struct {
	base    ToolExecutor
	opts    SubagentOptions
	expSeq  atomic.Uint64
	taskSeq atomic.Uint64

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
		desc := sanitizeAgentSingleLine(item.Description, MaxCustomAgentDescRunes)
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
		Description: "Run a read-only multi-step codebase search/reading investigation in an isolated fast-model context and return only a compact synthesis.",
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

func taskToolSpec(agents []CustomAgent) llm.ToolSpec {
	const baseDesc = "Delegate a self-contained coding or verification sub-task to an isolated sub-agent with its own read-hash table and narrowed permissions."
	if len(agents) == 0 {
		return llm.ToolSpec{
			Name:        "task",
			Description: baseDesc,
			Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "description": {
      "type": "string",
      "description": "Short 3-6 word label shown in UI prompts and status lines."
    },
    "prompt": {
      "type": "string",
      "description": "Complete task instructions, target files, and verification criteria."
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

	names := make([]string, len(agents))
	var desc strings.Builder
	desc.WriteString(baseDesc)
	desc.WriteString("\nAvailable custom agents (omit agent for the default general task sub-agent):")
	for i, a := range agents {
		names[i] = a.Name
		desc.WriteString("\n- ")
		desc.WriteString(a.Name)
		desc.WriteString(": ")
		desc.WriteString(ui.TermSafe(a.Description))
	}
	enumJSON, _ := json.Marshal(names)
	return llm.ToolSpec{
		Name:        "task",
		Description: desc.String(),
		Parameters: json.RawMessage(fmt.Sprintf(`{
  "type": "object",
  "properties": {
    "agent": {
      "type": "string",
      "enum": %s,
      "description": "Optional custom sub-agent name; omit to run the default general task sub-agent."
    },
    "description": {
      "type": "string",
      "description": "Short 3-6 word label shown in UI prompts and status lines."
    },
    "prompt": {
      "type": "string",
      "description": "Complete task instructions, target files, and verification criteria."
    },
    "worktree": {
      "type": "boolean",
      "description": "When true, execute inside an isolated git worktree so parallel tasks do not collide logically."
    }
  },
  "required": ["description", "prompt"]
}`, string(enumJSON))),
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
		out = append(out, taskToolSpec(s.snapshotCustomAgents()))
	}
	slices.SortFunc(out, func(a, b llm.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// Risk classifies explore_codebase as ToolRiskReadOnly and task as ToolRiskSubagent.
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
		if ag := strings.TrimSpace(a.Agent); ag != "" {
			return ToolRiskSubagent, fmt.Sprintf("task(%s): %s", ui.TermSafe(truncateStringBytes(ag, 32)), desc)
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
			return s.runExplore(c, s.base, "", a)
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
			Summary: "blocked by hook",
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

// runExplore reads through base, which is the worktree's executor when the
// caller is a task running in an isolated worktree; workDir is then that
// worktree, else "".
func (s *SubagentExecutor) runExplore(ctx context.Context, base ToolExecutor, workDir string, raw json.RawMessage) (ToolResult, error) {
	var args exploreArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return InvalidToolArguments("explore_codebase", err), nil
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return ToolResult{Content: "explore_codebase: query is required", IsError: true}, nil
	}

	agentName := fmt.Sprintf("explore-%d", s.expSeq.Add(1))
	roExec := &readOnlyExecutor{base: base}

	snap, err := s.getOrCaptureExploreSnapshot(roExec, workDir)
	if err != nil {
		return ToolResult{}, err
	}

	sess, err := NewSession(SessionOptions{
		PrebuiltSnapshot: &snap,
	})
	if err != nil {
		return ToolResult{}, err
	}

	var childAuth *Authorizer
	if s.opts.ParentAuthorizer != nil {
		childAuth = s.opts.ParentAuthorizer.NarrowChild(true, nil)
	}

	loop := NewLoop(LoopOptions{
		AgentName:    agentName,
		IsSubagent:   true,
		UseFastModel: true,
		MaxSteps:     s.opts.ExploreMaxSteps,
		Session:      sess,
		// Sub-agents get their context from the parent's request.
		DisableAutoRecall: true,
		Router:            s.opts.Router,
		Executor:          roExec,
		LifecycleHooks:    s.opts.LifecycleHooks,
		ScopeContext: func(parentCtx context.Context) context.Context {
			if s.opts.ScopeBinder == nil {
				return parentCtx
			}
			return s.opts.ScopeBinder(parentCtx, SubagentScope{
				Name:       agentName,
				IsSubagent: true,
				ReadOnly:   true,
				Authorizer: childAuth,
			})
		},
	})

	prompt := query
	if len(args.Paths) > 0 {
		prompt += "\nFocus paths: " + strings.Join(args.Paths, ", ")
	}

	out, err := s.runChild(ctx, loop, agentName, prompt)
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

func (s *SubagentExecutor) runTask(ctx context.Context, raw json.RawMessage) (res ToolResult, err error) {
	var args taskArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return InvalidToolArguments("task", err), nil
	}
	desc := strings.TrimSpace(args.Description)
	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		return ToolResult{Content: "task: prompt is required", IsError: true}, nil
	}
	if desc == "" {
		desc = "subtask"
	}

	customKey := strings.TrimSpace(args.Agent)
	var customDef *CustomAgent
	if customKey != "" {
		def, ok := s.lookupCustomAgent(customKey)
		if !ok {
			return ToolResult{
				Content: fmt.Sprintf("task: unknown or unavailable custom agent %q", ui.TermSafe(customKey)),
				IsError: true,
			}, nil
		}
		customDef = &def
	}

	parentPlanOrRO := s.opts.ParentAuthorizer != nil && s.opts.ParentAuthorizer.Mode() == ModePlan
	effectiveReadOnly := parentPlanOrRO || (customDef != nil && customDef.ReadOnly)
	if effectiveReadOnly && args.Worktree {
		label := "read-only task"
		if customDef != nil {
			label = fmt.Sprintf("read-only custom agent %q", customDef.Name)
		}
		return ToolResult{
			Content: fmt.Sprintf("task: %s cannot run with worktree=true", label),
			IsError: true,
		}, nil
	}

	seq := s.taskSeq.Add(1)
	agentName := fmt.Sprintf("task-%d", seq)
	if customDef != nil {
		agentName = fmt.Sprintf("%s-%d", customDef.Name, seq)
	}

	var childAuth *Authorizer
	if s.opts.ParentAuthorizer != nil {
		childAuth = s.opts.ParentAuthorizer.NarrowChild(effectiveReadOnly, nil)
	}

	targetBase := s.base
	skillsLoader := s.opts.SkillsLoader
	note, workDir := "", ""
	if args.Worktree {
		if s.opts.WorktreeFactory == nil {
			return ToolResult{
				Content: "task worktree isolation is unavailable in this workspace (not a git repository or worktree spawner unconfigured)",
				IsError: true,
			}, nil
		}
		wtExec, wtPath, cleanup, wtErr := s.opts.WorktreeFactory(ctx, agentName, childAuth)
		if wtErr != nil {
			return ToolResult{
				Content: fmt.Sprintf("create isolated git worktree failed: %v", wtErr),
				IsError: true,
			}, nil
		}
		if cleanup != nil {
			defer func() {
				cErr := cleanup()
				switch {
				case cErr == nil:
				case err != nil:
					err = errors.Join(err, cErr)
				default:
					res.Content += "\n[" + cErr.Error() + "]"
				}
			}()
		}
		targetBase = wtExec
		if se, ok := wtExec.(skillsExecutor); ok {
			skillsLoader = se.loader
		}
		note, workDir = "[worktree: "+wtPath+"]\n", wtPath
	}

	var childExec ToolExecutor
	var snap PrefixSnapshot
	useFast := false
	modelChoice := ""
	maxSteps := s.opts.TaskMaxSteps

	if customDef != nil {
		cExec := newCustomAgentExecutor(targetBase, *customDef, effectiveReadOnly, childAuth)
		childExec = cExec
		missing, usable := cExec.missingTools()
		if !usable {
			return ToolResult{Content: "task: " + missing, IsError: true}, nil
		}
		note += missing
		snap, err = s.getOrCaptureCustomSnapshot(*customDef, cExec, effectiveReadOnly, args.Worktree, workDir, skillsLoader)
		if err != nil {
			return ToolResult{}, err
		}
		if customDef.MaxSteps > 0 {
			maxSteps = min(customDef.MaxSteps, MaxCustomAgentSteps)
		}
		switch strings.ToLower(strings.TrimSpace(customDef.Model)) {
		case "", "main":
		case "fast":
			useFast = true
		default:
			modelChoice = customDef.Model
		}
	} else {
		// Allow explore_codebase inside default task, while disallowing nested recursive task spawning.
		taskExec := &taskScopedExecutor{
			base:    targetBase,
			parent:  s,
			workDir: workDir,
		}
		childExec = taskExec
		snap, err = s.getOrCaptureTaskSnapshot(taskExec, args.Worktree, workDir, skillsLoader)
		if err != nil {
			return ToolResult{}, err
		}
	}

	sess, err := NewSession(SessionOptions{
		PrebuiltSnapshot: &snap,
	})
	if err != nil {
		return ToolResult{}, err
	}

	loop := NewLoop(LoopOptions{
		AgentName:    agentName,
		IsSubagent:   true,
		UseFastModel: useFast,
		ModelChoice:  modelChoice,
		MaxSteps:     maxSteps,
		Session:      sess,
		// Sub-agents get their context from the parent's request.
		DisableAutoRecall: true,
		Router:            s.opts.Router,
		Executor:          childExec,
		LifecycleHooks:    s.opts.LifecycleHooks,
		ScopeContext: func(parentCtx context.Context) context.Context {
			if s.opts.ScopeBinder == nil {
				return parentCtx
			}
			return s.opts.ScopeBinder(parentCtx, SubagentScope{
				Name:       agentName,
				IsSubagent: true,
				ReadOnly:   effectiveReadOnly,
				Authorizer: childAuth,
			})
		},
	})

	fullPrompt := fmt.Sprintf("Task (%s):\n%s", desc, prompt)
	out, err := s.runChild(ctx, loop, agentName, fullPrompt)
	if err != nil {
		return ToolResult{}, err
	}

	res = childResult(agentName, out, fmt.Sprintf("%s (%d steps)", agentName, out.Steps))
	res.Content = note + res.Content
	return res, nil
}

// childResult turns a sub-agent's outcome into the result its parent gets. A
// sub-agent that did not finish says so in Content, the only part of a result
// a provider receives.
func childResult(agentName string, out TurnOutcome, summary string) ToolResult {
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

// runChild runs a sub-agent's turn with the parent's progress hooks and
// reports its start, running token total and end through OnSubagent, naming the
// tool call that started it.
func (s *SubagentExecutor) runChild(ctx context.Context, loop *Loop, name, prompt string) (TurnOutcome, error) {
	report := s.opts.Hooks.OnSubagent
	parent, _ := toolEventFrom(ctx)
	hooks := TurnHooks{
		OnToolStart:    s.opts.Hooks.OnToolStart,
		OnToolDone:     s.opts.Hooks.OnToolDone,
		OnBudgetAction: s.opts.Hooks.OnBudgetAction,
	}
	if report == nil {
		return loop.RunTurn(ctx, prompt, hooks)
	}
	report(SubagentEvent{Kind: SubagentStarted, Name: name, Parent: parent})
	// The loop calls OnUsage on its own goroutine before RunTurn returns, so
	// total needs no lock.
	total := 0
	hooks.OnUsage = func(u llm.TokenUsage) {
		total += max(0, u.InputTokens) + max(0, u.OutputTokens)
		report(SubagentEvent{Kind: SubagentProgress, Name: name, Parent: parent, Tokens: total})
	}
	out, err := loop.RunTurn(ctx, prompt, hooks)
	ev := SubagentEvent{Kind: SubagentFinished, Name: name, Parent: parent, Err: err, StoppedByUser: out.StoppedByUser, Tokens: total}
	if err == nil && !out.StoppedByUser {
		ev.Final = strings.TrimSpace(out.FinalMessage.Content)
	}
	report(ev)
	return out, err
}

// getOrCaptureExploreSnapshot shares one snapshot between explorers of the
// main workspace; one in a task's worktree (workDir set) gets its own, which
// names that worktree.
func (s *SubagentExecutor) getOrCaptureExploreSnapshot(roExec ToolExecutor, workDir string) (PrefixSnapshot, error) {
	opts := PrefixOptions{
		BaseSystemPrompt: exploreSystemPrompt,
		HomeKodeDir:      s.opts.HomeKodeDir,
		UserHomeDir:      s.opts.UserHomeDir,
		WorktreeRoot:     s.opts.WorktreeRoot,
		ReadRules:        s.opts.ParentAuthorizer,
		WorkingDir:       workDir,
		Tools:            roExec.Specs(),
	}
	if workDir != "" {
		return CapturePrefixSnapshot(opts)
	}
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if s.exploreSnap != nil {
		return *s.exploreSnap, nil
	}
	snap, err := CapturePrefixSnapshot(opts)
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
	opts := PrefixOptions{
		BaseSystemPrompt: ComposeCustomAgentSystemPrompt(def, effectiveReadOnly),
		HomeKodeDir:      s.opts.HomeKodeDir,
		UserHomeDir:      s.opts.UserHomeDir,
		WorktreeRoot:     s.opts.WorktreeRoot,
		ReadRules:        s.opts.ParentAuthorizer,
		WorkingDir:       workDir,
		ProjectStateDir:  s.opts.ProjectStateDir,
		Tools:            customExec.Specs(),
		SkillsLoader:     skillsLoader,
	}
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
// server, a debugger or a browser. No read-only agent gets one.
func actsOutside(name string) bool {
	name = strings.TrimSpace(name)
	return strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "debug_") || strings.HasPrefix(name, "browser_")
}

func readOnlyExcludedTool(name string) bool {
	if actsOutside(name) {
		return true
	}
	switch name {
	case "explore_codebase", "task", ToolSearchName, UseToolName, skillToolName, "ask_user", "web_fetch", "web_search", "bash_output", "bash_kill":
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

type taskScopedExecutor struct {
	base    ToolExecutor
	parent  *SubagentExecutor
	workDir string // the task's own worktree, or ""
}

func (t *taskScopedExecutor) Specs() []llm.ToolSpec {
	baseSpecs := t.base.Specs()
	out := make([]llm.ToolSpec, 0, len(baseSpecs)+1)
	for _, sp := range baseSpecs {
		if sp.Name == "task" || sp.Name == "ask_user" {
			continue
		}
		out = append(out, sp)
	}
	if t.parent.opts.offers("explore_codebase") {
		out = append(out, exploreToolSpec())
	}
	slices.SortFunc(out, func(a, b llm.ToolSpec) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

func (t *taskScopedExecutor) Risk(name string, args json.RawMessage) (ToolRisk, string) {
	if name == "explore_codebase" {
		return t.parent.Risk(name, args)
	}
	return t.base.Risk(name, args)
}

func (t *taskScopedExecutor) Execute(ctx context.Context, name string, args json.RawMessage) (ToolResult, error) {
	if name == "task" {
		return ToolResult{
			Content: "nested task sub-agents are disabled; execute the task directly with available tools",
			IsError: true,
		}, nil
	}
	if name == "explore_codebase" {
		return t.parent.executeSubagentTool(ctx, name, args, func(c context.Context, a json.RawMessage) (ToolResult, error) {
			return t.parent.runExplore(c, t.base, t.workDir, a)
		})
	}
	return t.base.Execute(ctx, name, args)
}
