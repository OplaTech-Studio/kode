package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// maxTodoRawBytes bounds raw JSON input to todo_write before decoding.
const maxTodoRawBytes = 256 << 10

// TodoStore holds the main agent's checklist, the one pinned in the UI and
// saved with the session. A sub-agent's todo_write is validated and answered
// but not kept: nothing reads it, and its own history already holds the list.
type TodoStore struct {
	mu           sync.Mutex
	main         []ui.TodoItem
	calls        int // of other tools since main was written or the model was reminded of it
	onMainChange func([]ui.TodoItem)
}

// NewTodoStore allocates a TodoStore; onMainChange is called whenever the main
// agent's checklist is replaced via todo_write.
func NewTodoStore(onMainChange func([]ui.TodoItem)) *TodoStore {
	return &TodoStore{onMainChange: onMainChange}
}

// SetOnMainChange sets or replaces the observer notified when the main agent's
// checklist is updated by todo_write.
func (s *TodoStore) SetOnMainChange(fn func([]ui.TodoItem)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onMainChange = fn
	s.mu.Unlock()
}

// MainItems returns a defensive copy of the main agent's checklist.
func (s *TodoStore) MainItems() []ui.TodoItem {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.main)
}

// SetMainItems validates and restores the main agent's checklist (used by /resume)
// without firing the live tool-change callback.
func (s *TodoStore) SetMainItems(items []ui.TodoItem) error {
	if s == nil {
		return nil
	}
	validated, err := ui.ValidateTodoItems(items)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.main = validated
	s.mu.Unlock()
	return nil
}

// Clear resets the main agent's checklist (used by /clear).
func (s *TodoStore) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.main = nil
	s.mu.Unlock()
}

func isMainTodoScope(ac AgentContext) bool {
	return !ac.IsSubagent && (ac.Name == "" || ac.Name == "main")
}

// replaceForAgent stores items as the main agent's checklist and notifies the
// UI; a sub-agent's list is not stored, so it can never replace the parent's.
func (s *TodoStore) replaceForAgent(ac AgentContext, items []ui.TodoItem) {
	if s == nil || !isMainTodoScope(ac) {
		return
	}
	cloned := slices.Clone(items)
	s.mu.Lock()
	s.main = cloned
	cb := s.onMainChange
	notifyCopy := slices.Clone(cloned)
	s.mu.Unlock()
	if cb != nil {
		cb(notifyCopy)
	}
}

// todoReminderCalls is how many tool calls a list with open items may stand
// before the model is reminded of it. Models write a list and forget it, and the
// user reads there how far the work is.
const todoReminderCalls = 12

// reminder is what to add to the result of a call of tool, mostly nothing.
func (s *TodoStore) reminder(ac AgentContext, tool string) string {
	if s == nil || !isMainTodoScope(ac) {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	done, now := 0, "none"
	for _, it := range s.main {
		switch it.Status {
		case ui.TodoCompleted:
			done++
		case ui.TodoInProgress:
			now = strconv.Quote(oneLineTodoSummary(it.Content, 72))
		}
	}
	if s.calls++; tool == "todo_write" || done == len(s.main) {
		s.calls = 0
	}
	if s.calls < todoReminderCalls {
		return ""
	}
	s.calls = 0
	return fmt.Sprintf("\n\n[your task list, which the user sees, has not changed for %d calls: %d of %d completed, in progress: %s. If that is out of date, update it with todo_write beside your next call]",
		todoReminderCalls, done, len(s.main), now)
}

type todoWriteTool struct {
	st *sharedFSState
}

func newTodoWriteTool(st *sharedFSState) *todoWriteTool {
	return &todoWriteTool{st: st}
}

type todoWriteArgs struct {
	Items *[]ui.TodoItem `json:"items"`
}

func (*todoWriteTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "todo_write",
		Description: "Replace the current task checklist to track progress on multi-step work. Keep at most one item in_progress and mark items completed as you finish them.",
		Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "items": {
      "type": "array",
      "maxItems": 50,
      "description": "Complete replacement checklist (at most 50 items; pass [] to clear).",
      "items": {
        "type": "object",
        "properties": {
          "id": {
            "type": "string",
            "description": "Unique non-empty identifier for the item (e.g. '1' or 'auth-tests')."
          },
          "content": {
            "type": "string",
            "description": "Concise task description (at most 200 characters)."
          },
          "status": {
            "type": "string",
            "enum": ["pending", "in_progress", "completed"],
            "description": "Current item status; at most one item may be in_progress."
          }
        },
        "required": ["id", "content", "status"]
      }
    }
  },
  "required": ["items"]
}`),
	}
}

func (*todoWriteTool) Risk(json.RawMessage) (RiskLevel, string) {
	return RiskEditFile, "todo_write"
}

func (t *todoWriteTool) Execute(ctx context.Context, raw json.RawMessage) (CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return CallOutput{}, err
	}
	if len(raw) > maxTodoRawBytes {
		return CallOutput{
			Content: fmt.Sprintf("invalid todo_write arguments: payload exceeds %d KiB", maxTodoRawBytes>>10),
			Summary: "payload too large",
			IsError: true,
		}, nil
	}

	var in todoWriteArgs
	if badOut := decodeTodoArgs(raw, &in); badOut != nil {
		return *badOut, nil
	}

	validated, ok, badItemsOut := validateTodoArgItems(*in.Items)
	if !ok {
		return badItemsOut, nil
	}

	ac := AgentFromContext(ctx, t.st.defaultAuth, t.st.defaultTracker)
	t.st.todos.replaceForAgent(ac, validated)

	if len(validated) == 0 {
		return CallOutput{
			Content: "cleared todo list (0 items)",
			Summary: "cleared",
		}, nil
	}

	completed, inProgress, pending := 0, 0, 0
	activeText := ""
	for _, it := range validated {
		switch it.Status {
		case ui.TodoCompleted:
			completed++
		case ui.TodoInProgress:
			inProgress++
			activeText = oneLineTodoSummary(it.Content, 72)
		default:
			pending++
		}
	}

	summary := fmt.Sprintf("%d/%d completed", completed, len(validated))
	if activeText != "" {
		summary += " · " + activeText
	}
	return CallOutput{
		Content: fmt.Sprintf("updated todo list (%d items: %d completed, %d in progress, %d pending)",
			len(validated), completed, inProgress, pending),
		Summary: summary,
	}, nil
}

func decodeTodoArgs(raw json.RawMessage, dst *todoWriteArgs) *CallOutput {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &CallOutput{
			Content: "invalid todo_write arguments: " + err.Error(),
			Summary: "invalid arguments",
			IsError: true,
		}
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return &CallOutput{
			Content: "invalid todo_write arguments: unexpected trailing JSON data",
			Summary: "invalid arguments",
			IsError: true,
		}
	}
	if dst.Items == nil {
		return &CallOutput{
			Content: "invalid todo_write arguments: items array is required",
			Summary: "missing items",
			IsError: true,
		}
	}
	return nil
}

func validateTodoArgItems(items []ui.TodoItem) ([]ui.TodoItem, bool, CallOutput) {
	validated, err := ui.ValidateTodoItems(items)
	if err != nil {
		return nil, false, CallOutput{
			Content: "todo_write: " + err.Error(),
			Summary: "invalid todo list",
			IsError: true,
		}
	}
	return validated, true, CallOutput{}
}

func oneLineTodoSummary(s string, maxRunes int) string {
	flat := strings.NewReplacer("\r\n", "⏎", "\n", "⏎", "\r", "⏎", "\t", " ").Replace(strings.TrimSpace(s))
	safe := []rune(ui.TermSafe(flat))
	if len(safe) > maxRunes {
		return string(safe[:maxRunes-1]) + "…"
	}
	return string(safe)
}
