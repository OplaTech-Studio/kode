package agent

import (
	"context"
	"encoding/json"
	"strings"
)

// Ownership: this file holds only what the agent loop needs from lifecycle
// hooks, the LifecycleHooks interface and its HookDecision result. Matching,
// sandboxing and running hooks is internal/tools/hooks.go (hookExecutor).
// The interface stays here because tools imports agent: moving it to tools
// would make agent import tools, a cycle, and moving the executor here would
// pull procgroup, sandbox and httpclient into the agent loop.

const maxStopHookBlocksPerTurn = 3

// HookDecision is the outcome of a blockable lifecycle hook event
// (UserPromptSubmit, PreToolUse, Stop, SubagentStop, PreCompact).
type HookDecision struct {
	Blocked      bool
	Reason       string          // bounded, TermSafe'd, untrusted-tagged message for the model/caller
	Summary      string          // compact single-line TermSafe summary for UI/error notices
	Context      string          // optional additionalContext, bounded, TermSafe'd, untrusted-tagged
	UpdatedInput json.RawMessage // PreToolUse only: replacement JSON object arguments when non-empty
	ForceAsk     string          // PreToolUse only: non-empty narrows Allow to Ask with this reason
}

// LifecycleHooks runs user- and project-configured lifecycle hooks around
// session turns, tool use, compaction, sub-agents, and notifications.
type LifecycleHooks interface {
	UserPromptSubmit(ctx context.Context, prompt string) (HookDecision, error)
	PreToolUse(ctx context.Context, agentName, toolName, callID string, input json.RawMessage) (HookDecision, error)
	PostToolUse(ctx context.Context, agentName, toolName, callID string, input json.RawMessage, response string, isError bool) (string, error)
	Stop(ctx context.Context, stopHookActive bool, response string) (HookDecision, error)
	SubagentStop(ctx context.Context, agentName string, stopHookActive bool, response string) (HookDecision, error)
	PreCompact(ctx context.Context, trigger string) (HookDecision, error)
	Notify(ctx context.Context, notificationType, message string) error
}

func turnFinishedNotificationMessage(notice string, stoppedByUser bool) string {
	switch {
	case stoppedByUser:
		return "turn stopped: action was not approved"
	case strings.TrimSpace(notice) != "":
		return "turn finished with notice: " + strings.TrimSpace(notice)
	default:
		return "turn finished"
	}
}
