package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// maxTodoRawBytes bounds raw JSON input to todo_write before decoding.
	maxTodoRawBytes = 256 << 10
	// maxSubagentTodoLists caps how many finished sub-agent checklists remain in memory.
	maxSubagentTodoLists = 32
)

// TodoStore holds checklists keyed by agent scope so sub-agents maintain their
// own lists without overwriting the main agent's pinned session list.
type TodoStore struct {
	mu           sync.Mutex
	main         []ui.TodoItem
	sub          map[string][]ui.TodoItem
	subOrder     []string
	onMainChange func([]ui.TodoItem)
}

// NewTodoStore allocates a TodoStore; onMainChange is called whenever the main
// agent's checklist is replaced via todo_write.
func NewTodoStore(onMainChange func([]ui.TodoItem)) *TodoStore {
	return &TodoStore{
		sub:          make(map[string][]ui.TodoItem),
		onMainChange: onMainChange,
	}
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

// SubagentItems returns a defensive copy of a named sub-agent's checklist.
func (s *TodoStore) SubagentItems(name string) []ui.TodoItem {
	if s == nil {
		return nil
	}
	key := strings.TrimSpace(name)
	if key == "" {
		key = "main"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sub[key])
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

// Clear resets both the main agent's and all sub-agents' checklists (used by /clear).
func (s *TodoStore) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.main = nil
	clear(s.sub)
	s.subOrder = nil
	s.mu.Unlock()
}

func isMainTodoScope(ac AgentContext) bool {
	return !ac.IsSubagent && (ac.Name == "" || ac.Name == "main")
}

func (s *TodoStore) replaceForAgent(ac AgentContext, items []ui.TodoItem) {
	if s == nil {
		return
	}
	cloned := slices.Clone(items)

	if isMainTodoScope(ac) {
		s.mu.Lock()
		s.main = cloned
		cb := s.onMainChange
		notifyCopy := slices.Clone(cloned)
		s.mu.Unlock()
		if cb != nil {
			cb(notifyCopy)
		}
		return
	}

	key := strings.TrimSpace(ac.Name)
	if key == "" {
		key = "main"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.sub[key]; !exists {
		if len(s.subOrder) >= maxSubagentTodoLists {
			evict := s.subOrder[0]
			s.subOrder = slices.Delete(s.subOrder, 0, 1)
			delete(s.sub, evict)
		}
		s.subOrder = append(s.subOrder, key)
	}
	s.sub[key] = cloned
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
