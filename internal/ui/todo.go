package ui

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// TodoStatus represents the state of one checklist item.
type TodoStatus string

const (
	TodoPending    TodoStatus = "pending"
	TodoInProgress TodoStatus = "in_progress"
	TodoCompleted  TodoStatus = "completed"
)

const (
	// MaxTodoItems caps how many checklist items todo_write accepts.
	MaxTodoItems = 50
	// MaxTodoItemRunes caps the rune length of each item's content and id.
	MaxTodoItemRunes = 200
	// maxPinnedTodoRows caps the fullscreen pinned todo block height (header + items).
	maxPinnedTodoRows = 8
)

// TodoItem is one entry in an agent's checklist.
type TodoItem struct {
	ID      string     `json:"id"`
	Content string     `json:"content"`
	Status  TodoStatus `json:"status"`
}

// ValidateTodoItems checks todo_write constraints without silently truncating:
// at most 50 items, non-empty unique IDs (<= 200 runes), non-empty content
// (<= 200 runes), valid status, and at most one item in_progress.
func ValidateTodoItems(items []TodoItem) ([]TodoItem, error) {
	if len(items) > MaxTodoItems {
		return nil, fmt.Errorf("todo list accepts at most %d items (got %d)", MaxTodoItems, len(items))
	}
	if len(items) == 0 {
		return nil, nil
	}

	out := make([]TodoItem, len(items))
	seen := make(map[string]bool, len(items))
	inProgress := 0

	for i, it := range items {
		if n := utf8.RuneCountInString(it.ID); n > MaxTodoItemRunes {
			return nil, fmt.Errorf("item %d id must be at most %d characters (got %d)", i+1, MaxTodoItemRunes, n)
		}
		id := strings.TrimSpace(it.ID)
		if id == "" {
			return nil, fmt.Errorf("item %d id must not be empty", i+1)
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate item id %q", TermSafe(id))
		}
		seen[id] = true

		if n := utf8.RuneCountInString(it.Content); n > MaxTodoItemRunes {
			return nil, fmt.Errorf("item %q content must be at most %d characters (got %d)", TermSafe(id), MaxTodoItemRunes, n)
		}
		if strings.TrimSpace(it.Content) == "" {
			return nil, fmt.Errorf("item %q content must not be empty", TermSafe(id))
		}

		switch it.Status {
		case TodoPending, TodoCompleted:
		case TodoInProgress:
			inProgress++
			if inProgress > 1 {
				return nil, errors.New("at most one item may have status in_progress")
			}
		default:
			return nil, fmt.Errorf("item %q has invalid status %q (must be pending, in_progress, or completed)", TermSafe(id), TermSafe(string(it.Status)))
		}

		out[i] = TodoItem{
			ID:      id,
			Content: it.Content,
			Status:  it.Status,
		}
	}
	return out, nil
}

// sanitizeTodoLine flattens newlines/tabs and escapes terminal control and bidi
// code points so an item always renders on a single safe row.
func sanitizeTodoLine(s string) string {
	flat := strings.NewReplacer("\r\n", "⏎", "\n", "⏎", "\r", "⏎", "\t", " ").Replace(strings.TrimSpace(s))
	return TermSafe(flat)
}

func todoCompletedCount(items []TodoItem) int {
	n := 0
	for _, it := range items {
		if it.Status == TodoCompleted {
			n++
		}
	}
	return n
}

func todoItemRow(it TodoItem, styles Styles, width int) string {
	const prefixCols = 4 // "  □ "
	safe := ellipsize(sanitizeTodoLine(it.Content), max(4, width-prefixCols))
	switch it.Status {
	case TodoCompleted:
		return "  " + styles.DiffAdd("✓") + " " + styles.Dim(safe)
	case TodoInProgress:
		return "  " + styles.Accent("■") + " " + styles.Bold(safe)
	default:
		return "  " + styles.Dim("□") + " " + styles.Plain(safe)
	}
}

// FormatTodoList renders the full checklist for the classic renderer and ctrl+t,
// passing every item through TermSafe and fitting each line within width.
func FormatTodoList(items []TodoItem, styles Styles, width int) string {
	if width <= 0 {
		width = defaultTermWidth - 1
	}
	if len(items) == 0 {
		return styles.Dim(ellipsize("  Todos (0/0) · cleared", max(8, width))) + "\n"
	}
	done := todoCompletedCount(items)
	var b strings.Builder
	head := fmt.Sprintf("  Todos (%d/%d)", done, len(items))
	b.WriteString(styles.Dim(ellipsize(head, max(8, width))) + "\n")
	for _, it := range items {
		b.WriteString(todoItemRow(it, styles, width) + "\n")
	}
	return b.String()
}

// minPinnedTodoCols is the narrowest terminal that still shows the pinned
// checklist; below it the block is hidden (ctrl+t still prints the list).
const minPinnedTodoCols = 20

// PinnedTodoRows lays out the compact fullscreen checklist pinned above the
// input box, bounded to maxRows rows and cols-1 columns. It returns nothing
// on a terminal narrower than minPinnedTodoCols.
func PinnedTodoRows(items []TodoItem, styles Styles, cols, maxRows int) []string {
	if len(items) == 0 || maxRows < 2 || cols < minPinnedTodoCols {
		return nil
	}
	width := cols - 1
	done := todoCompletedCount(items)

	headText := fitHint(max(6, width-2), "ctrl+t to hide",
		fmt.Sprintf("Todos (%d/%d)", done, len(items)), "ctrl+t to hide")
	out := make([]string, 0, min(maxRows, len(items)+1))
	out = append(out, "  "+styles.Dim(headText))

	slots := maxRows - 1
	if len(items) <= slots {
		for _, it := range items {
			out = append(out, todoItemRow(it, styles, width))
		}
		return out
	}

	if slots == 1 {
		idx := todoFocusIndex(items)
		out = append(out, todoItemRow(items[idx], styles, width))
		return out
	}

	show := slots - 1
	focus := todoFocusIndex(items)
	start := max(0, focus-1)
	if start+show > len(items) {
		start = len(items) - show
	}
	for _, it := range items[start : start+show] {
		out = append(out, todoItemRow(it, styles, width))
	}

	hidden := len(items) - show
	hiddenDone := 0
	for i, it := range items {
		if (i < start || i >= start+show) && it.Status == TodoCompleted {
			hiddenDone++
		}
	}
	more := "… +" + strconv.Itoa(hidden) + " more"
	if hiddenDone > 0 {
		more += fmt.Sprintf(" (%d completed)", hiddenDone)
	}
	more += " · /" + TasksCommand + " shows all"
	out = append(out, "  "+styles.Dim(ellipsize(more, max(4, width-2))))
	return out
}

func todoFocusIndex(items []TodoItem) int {
	for i, it := range items {
		if it.Status == TodoInProgress {
			return i
		}
	}
	for i, it := range items {
		if it.Status == TodoPending {
			return i
		}
	}
	return max(0, len(items)-1)
}

// TodoList prints items to the classic conversation stream.
func (r *Renderer) TodoList(items []TodoItem) {
	markBlock(r.rows.w, true)
	_, _ = io.WriteString(r.out, FormatTodoList(items, r.styles, r.cols()-1))
}
