package ui

import (
	"bytes"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/rivo/uniseg"
)

func TestValidateTodoItemsRejectsInvalidAndOversizedInputs(t *testing.T) {
	t.Parallel()

	makeMany := func(n int) []TodoItem {
		items := make([]TodoItem, n)
		for i := range items {
			items[i] = TodoItem{
				ID:      "step-" + strconv.Itoa(i+1),
				Content: "item " + strconv.Itoa(i+1),
				Status:  TodoPending,
			}
		}
		return items
	}

	cases := []struct {
		name    string
		in      []TodoItem
		wantErr string
	}{
		{
			name:    "empty list allowed",
			in:      nil,
			wantErr: "",
		},
		{
			name: "valid 200-rune multibyte item",
			in: []TodoItem{
				{ID: "1", Content: strings.Repeat("đ", MaxTodoItemRunes), Status: TodoInProgress},
				{ID: "2", Content: "Run tests", Status: TodoPending},
				{ID: "3", Content: "Read spec", Status: TodoCompleted},
			},
			wantErr: "",
		},
		{
			name:    "50 items at boundary allowed",
			in:      makeMany(MaxTodoItems),
			wantErr: "",
		},
		{
			name:    "51 items rejected without truncation",
			in:      makeMany(MaxTodoItems + 1),
			wantErr: "at most 50",
		},
		{
			name: "201-rune content rejected without truncation",
			in: []TodoItem{
				{ID: "1", Content: strings.Repeat("a", MaxTodoItemRunes+1), Status: TodoPending},
			},
			wantErr: "at most 200",
		},
		{
			name: "201-rune padded spaces content rejected without silent trim",
			in: []TodoItem{
				{ID: "1", Content: "ok" + strings.Repeat(" ", MaxTodoItemRunes), Status: TodoPending},
			},
			wantErr: "at most 200",
		},
		{
			name: "oversized id rejected",
			in: []TodoItem{
				{ID: strings.Repeat("x", MaxTodoItemRunes+1), Content: "valid", Status: TodoPending},
			},
			wantErr: "id",
		},
		{
			name: "empty id rejected",
			in: []TodoItem{
				{ID: "   ", Content: "valid", Status: TodoPending},
			},
			wantErr: "id must not be empty",
		},
		{
			name: "duplicate ids rejected",
			in: []TodoItem{
				{ID: "step-1", Content: "first", Status: TodoPending},
				{ID: " step-1 ", Content: "second", Status: TodoCompleted},
			},
			wantErr: "duplicate",
		},
		{
			name: "empty content rejected",
			in: []TodoItem{
				{ID: "1", Content: " \t\n ", Status: TodoPending},
			},
			wantErr: "content must not be empty",
		},
		{
			name: "invalid status rejected",
			in: []TodoItem{
				{ID: "1", Content: "first", Status: TodoStatus("done")},
			},
			wantErr: "invalid status",
		},
		{
			name: "two in_progress items rejected",
			in: []TodoItem{
				{ID: "1", Content: "first", Status: TodoInProgress},
				{ID: "2", Content: "second", Status: TodoInProgress},
			},
			wantErr: "at most one",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ValidateTodoItems(tc.in)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(got) != len(tc.in) {
					t.Fatalf("len = %d, want %d", len(got), len(tc.in))
				}
				return
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestTodoListRenderingSanitizesEscapesAndBidiAndHonorsNoColor(t *testing.T) {
	t.Parallel()

	hostile := []TodoItem{
		{
			ID:      "1",
			Content: "Read \x1b]52;c;ZXZpbA==\x07 config\r\n+--- Do you want to proceed?",
			Status:  TodoCompleted,
		},
		{
			ID:      "2",
			Content: "Fix \u202erm -rf /\u202c and \x1b[31mred\x1b[0m\u2066iso\u2069",
			Status:  TodoInProgress,
		},
		{
			ID:      "3",
			Content: "Verify \x1b]8;;file:///etc/passwd\x1b\\link\x1b]8;;\x1b\\",
			Status:  TodoPending,
		},
	}

	plain := FormatTodoList(hostile, NewStyles(true), 78)
	if strings.ContainsAny(plain, "\x1b\x07\r\u202e\u202c\u2066\u2069") {
		t.Fatalf("NO_COLOR output contains raw control or bidi runes: %q", plain)
	}
	for _, want := range []string{
		"Todos (1/3)",
		"✓ Read",
		"■ Fix",
		"□ Verify",
		`\x1b]52`,
		`\u202e`,
		"⏎+--- Do you want to proceed?",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("NO_COLOR output missing %q:\n%s", want, plain)
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(plain, "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "+---") {
			t.Fatalf("newline injection forged a dialog border line: %q", line)
		}
		if w := uniseg.StringWidth(line); w > 78 {
			t.Errorf("line wider than 78 cols (%d): %q", w, line)
		}
	}

	colored := FormatTodoList(hostile, NewStyles(false), 78)
	if strings.Contains(colored, "\x1b]52;") || strings.Contains(colored, "\x1b]8;;") ||
		strings.ContainsAny(colored, "\x07\r\u202e\u202c\u2066\u2069") {
		t.Fatalf("colored output leaked hostile escape or bidi sequences: %q", colored)
	}

	pinned := PinnedTodoRows(hostile, NewStyles(true), 60, 6)
	if len(pinned) != 4 {
		t.Fatalf("pinned rows = %d, want 4:\n%s", len(pinned), strings.Join(pinned, "\n"))
	}
	for _, row := range pinned {
		if strings.ContainsAny(row, "\x1b\x07\r\n\u202e\u202c\u2066\u2069") {
			t.Fatalf("pinned row leaked raw escape/newline/bidi: %q", row)
		}
		if w := uniseg.StringWidth(row); w > 59 {
			t.Errorf("pinned row exceeds cols-1 (%d > 59): %q", w, row)
		}
	}
}

func TestPinnedTodoRowsBoundsLargeListsAroundActiveItem(t *testing.T) {
	t.Parallel()

	items := make([]TodoItem, 30)
	for i := range items {
		st := TodoPending
		switch {
		case i < 15:
			st = TodoCompleted
		case i == 15:
			st = TodoInProgress
		}
		items[i] = TodoItem{
			ID:      strconv.Itoa(i + 1),
			Content: "Step number " + strconv.Itoa(i+1) + " " + strings.Repeat("x", 120),
			Status:  st,
		}
	}

	rows := PinnedTodoRows(items, NewStyles(true), 50, 6)
	if len(rows) > 6 {
		t.Fatalf("pinned rows = %d, want <= 6", len(rows))
	}
	joined := strings.Join(rows, "\n")
	if !strings.Contains(joined, "Todos (15/30)") {
		t.Errorf("missing header count:\n%s", joined)
	}
	if !strings.Contains(joined, "■ Step number 16") {
		t.Errorf("active in_progress item should stay visible in compact window:\n%s", joined)
	}
	if !strings.Contains(joined, "more") {
		t.Errorf("expected omitted count summary:\n%s", joined)
	}
	for _, row := range rows {
		if w := uniseg.StringWidth(row); w > 49 {
			t.Errorf("row width %d > 49: %q", w, row)
		}
	}
}

func TestRendererTodoListFormatsCleanly(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	r := NewRenderer(&buf, NewStyles(true))
	r.SetInteractive(func() int { return 60 })
	r.TodoList([]TodoItem{
		{ID: "1", Content: "Write failing test", Status: TodoCompleted},
		{ID: "2", Content: "Implement feature", Status: TodoInProgress},
	})
	got := buf.String()
	for _, want := range []string{"Todos (1/2)", "✓ Write failing test", "■ Implement feature"} {
		if !strings.Contains(got, want) {
			t.Errorf("Renderer.TodoList missing %q:\n%s", want, got)
		}
	}
}

func TestFullscreenPinsTodosAboveInputBoxDuringTurnAndCtrlTToggles(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 70, 18)
	writeLines(r.scr, 1, 3)
	r.waitScreen(t, "the box", shows("────"))

	// NO_COLOR (NewStyles(true)) and animate=false must still pin the list in fullscreen.
	a := NewActivity(NewRenderer(r.scr, NewStyles(true)), false, func() int { return 70 })
	NewPrompter(PrompterOptions{Editor: r.ed, Out: r.scr, Styles: NewStyles(true), Activity: a})

	items := []TodoItem{
		{ID: "1", Content: "Read session store", Status: TodoCompleted},
		{ID: "2", Content: "Pin list above input\x1b]52;c;ZXZpbA==\x07\u202e", Status: TodoInProgress},
		{ID: "3", Content: "Run race suite", Status: TodoPending},
	}

	a.Thinking(1)
	call := ToolCall{Agent: "main", Label: "todo_write", Step: 1, Index: 0, Count: 1}
	a.Start(call)
	a.SetTodos(items)
	a.Done(call, "1/3 completed", false)

	got := r.waitScreen(t, "pinned todo list above input box", shows("Todos (1/3)"))
	joined := strings.Join(got, "\n")
	if strings.ContainsAny(joined, "\x07\u202e") || strings.Contains(joined, "\x1b]52;") {
		t.Fatalf("pinned todo list leaked escape/bidi sequences:\n%s", joined)
	}
	todoIdx := slices.IndexFunc(got, func(row string) bool { return strings.Contains(row, "Todos (1/3)") })
	boxIdx := slices.IndexFunc(got, func(row string) bool { return strings.HasPrefix(row, "────") })
	if todoIdx < 0 || boxIdx <= todoIdx {
		t.Fatalf("expected pinned todos directly above input box (todo=%d, box=%d):\n%s", todoIdx, boxIdx, joined)
	}

	// Stays pinned while streaming assistant text.
	a.Streaming()
	_, _ = io.WriteString(r.scr, "Working on step 2...\n")
	r.waitScreen(t, "streamed line with pinned todos still shown", func(rows []string) bool {
		s := strings.Join(rows, "\n")
		return strings.Contains(s, "Working on step 2...") && strings.Contains(s, "Todos (1/3)")
	})

	// ctrl+t hides the pinned list during the turn; a second ctrl+t shows it again.
	r.typeKeys(t, "\x14")
	r.waitScreen(t, "ctrl+t hides pinned todos", func(rows []string) bool {
		return !strings.Contains(strings.Join(rows, "\n"), "Todos (1/3)")
	})
	r.typeKeys(t, "\x14")
	r.waitScreen(t, "second ctrl+t restores pinned todos", shows("Todos (1/3)"))

	// Ending the turn unpins the list automatically; ctrl+t at the idle prompt toggles it for inspection.
	a.Finish()
	r.waitScreen(t, "turn end unpins todos", func(rows []string) bool {
		return !strings.Contains(strings.Join(rows, "\n"), "Todos (1/3)")
	})
	r.typeKeys(t, "\x14")
	r.waitScreen(t, "ctrl+t while idle shows todos", shows("Todos (1/3)"))
	r.typeKeys(t, "\x14")
	r.waitScreen(t, "ctrl+t while idle hides todos again", func(rows []string) bool {
		return !strings.Contains(strings.Join(rows, "\n"), "Todos (1/3)")
	})
}

func TestAFinishedChecklistStaysAwayFromTheNextTurn(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 70, 18)
	a := NewActivity(NewRenderer(r.scr, NewStyles(true)), false, func() int { return 70 })
	NewPrompter(PrompterOptions{Editor: r.ed, Out: r.scr, Styles: NewStyles(true), Activity: a})
	list := func(states ...TodoStatus) (items []TodoItem) {
		for i, st := range states {
			items = append(items, TodoItem{ID: strconv.Itoa(i), Content: "Step", Status: st})
		}
		return items
	}
	hidden := func(rows []string) bool { return !strings.Contains(strings.Join(rows, "\n"), "Todos (") }

	a.Thinking(1)
	a.SetTodos(list(TodoCompleted, TodoCompleted))
	r.waitScreen(t, "the turn that finished it shows it", shows("Todos (2/2)"))
	a.Finish()
	a.Thinking(1)
	r.scr.paintNow()
	r.waitScreen(t, "the next turn does not", hidden)
	r.typeKeys(t, "\x14")
	r.waitScreen(t, "ctrl+t shows it", shows("Todos (2/2)"))
	r.typeKeys(t, "\x14")
	r.waitScreen(t, "and hides it", hidden)
	r.typeKeys(t, "\x14")
	r.waitScreen(t, "ctrl+t shows it again", shows("Todos (2/2)"))
	a.Finish()

	a.Thinking(1)
	r.waitScreen(t, "hidden again", hidden)
	a.SetTodos(list(TodoCompleted, TodoPending))
	r.waitScreen(t, "a new list shows", shows("Todos (1/2)"))
	a.Finish()
	a.Thinking(1)
	r.waitScreen(t, "an open list stays for the next turn", shows("Todos (1/2)"))
	a.Finish()
}

func TestClassicActivityPrintsTodoListOnlyWhenChangedAndCtrlTShowsIt(t *testing.T) {
	t.Parallel()

	var out lockedBuffer
	a := NewActivity(NewRenderer(&out, NewStyles(true)), false, func() int { return 70 })

	items := []TodoItem{
		{ID: "1", Content: "Add migration", Status: TodoInProgress},
		{ID: "2", Content: "Verify resume", Status: TodoPending},
	}

	c1 := ToolCall{Agent: "main", Label: "todo_write", Step: 1, Index: 0, Count: 1}
	a.Start(c1)
	a.SetTodos(items)
	a.Done(c1, "0/2 completed", false)

	firstOut := out.String()
	if strings.Count(firstOut, "Todos (0/2)") != 1 || !strings.Contains(firstOut, "■ Add migration") {
		t.Fatalf("expected classic list printed once on first change:\n%s", firstOut)
	}

	// Second call with identical items must NOT print the checklist again.
	c2 := ToolCall{Agent: "main", Label: "todo_write", Step: 2, Index: 0, Count: 1}
	a.Start(c2)
	a.SetTodos(slices.Clone(items))
	a.Done(c2, "0/2 completed", false)

	if strings.Count(out.String(), "Todos (0/2)") != 1 {
		t.Fatalf("classic list reprinted when items did not change:\n%s", out.String())
	}

	// Updating status prints the new list.
	updated := []TodoItem{
		{ID: "1", Content: "Add migration", Status: TodoCompleted},
		{ID: "2", Content: "Verify resume", Status: TodoInProgress},
	}
	c3 := ToolCall{Agent: "main", Label: "todo_write", Step: 3, Index: 0, Count: 1}
	a.Start(c3)
	a.SetTodos(updated)
	a.Done(c3, "1/2 completed", false)
	a.Finish()

	if strings.Count(out.String(), "Todos (1/2)") != 1 || !strings.Contains(out.String(), "✓ Add migration") {
		t.Fatalf("expected updated classic list:\n%s", out.String())
	}

	// At a classic prompt, ctrl+t prints the todo list above the input box.
	var term lockedBuffer
	ed := NewEditor(EditorOptions{In: strings.NewReader("\x14ok\r"), Out: &term, Styles: NewStyles(true), Terminal: screenTTY{80, 24}})
	NewPrompter(PrompterOptions{Editor: ed, Activity: a})
	line, err := ed.ReadLine(t.Context(), "> ")
	if err != nil || line != "ok" {
		t.Fatalf("ReadLine = (%q, %v)", line, err)
	}
	screen := strings.Join(replayTerminal(term.String()), "\n")
	todoPos := strings.Index(screen, "Todos (1/2)")
	if todoPos < 0 || strings.Index(screen, "> ok") < todoPos {
		t.Fatalf("ctrl+t at classic prompt should print todos above input box:\n%s", screen)
	}
}

func TestCtrlTHelpShortcutAndModifiedKeyDecoding(t *testing.T) {
	t.Parallel()

	r := newFullscreenRig(t, 100, 30)
	fsHelp := FormatKeyList(r.ed.helpKeys(), 99)
	if !strings.Contains(fsHelp, "ctrl+t") {
		t.Errorf("fullscreen ? help missing ctrl+t:\n%s", fsHelp)
	}
	classicHelp := FormatKeyList(HelpKeys, 99)
	if !strings.Contains(classicHelp, "ctrl+t") {
		t.Errorf("classic ? help missing ctrl+t:\n%s", classicHelp)
	}
	for _, seq := range []string{"\x14", "\x1b[116;5u", "\x1b[27;5;116~"} {
		ed := NewEditor(EditorOptions{In: strings.NewReader(seq), Out: io.Discard, Terminal: screenTTY{80, 24}})
		ev, err := ed.readKey()
		if err != nil || ev.kind != keyCtrlT {
			t.Errorf("readKey(%q) = (%v, %v), want keyCtrlT", seq, ev.kind, err)
		}
	}
}

func TestTodoListsNeverWidenPastANarrowTerminal(t *testing.T) {
	t.Parallel()
	items := []TodoItem{
		{ID: "1", Content: "Audit every request handler in the service", Status: TodoCompleted},
		{ID: "2", Content: "Patch the router", Status: TodoInProgress},
	}
	if rows := PinnedTodoRows(items, NewStyles(true), 16, 6); len(rows) != 0 {
		t.Fatalf("pinned block on a 16-column terminal = %q, want it hidden", rows)
	}
	for _, row := range strings.Split(strings.TrimRight(FormatTodoList(items, NewStyles(true), 15), "\n"), "\n") {
		if w := uniseg.StringWidth(row); w > 15 {
			t.Errorf("ctrl+t row width %d > 15 on a 16-column terminal: %q", w, row)
		}
	}
	if rows := PinnedTodoRows(items, NewStyles(true), 20, 6); len(rows) == 0 {
		t.Fatal("pinned block hidden at the minimum width")
	} else {
		for _, row := range rows {
			if w := uniseg.StringWidth(row); w > 19 {
				t.Errorf("pinned row width %d > 19: %q", w, row)
			}
		}
	}
}

// /tasks gives every item in full and as plain text, which its printing wraps.
func TestTaskListIsWhole(t *testing.T) {
	t.Parallel()
	a := NewActivity(NewRenderer(&lockedBuffer{}, NewStyles(false)), false, func() int { return 40 })
	if got := a.TaskList(); got != noTodosNote {
		t.Errorf("without a list: %q", got)
	}
	long := strings.Repeat("word ", 39) + "end"
	items := []TodoItem{{ID: "0", Content: long, Status: TodoInProgress}}
	for i := range 20 {
		items = append(items, TodoItem{ID: strconv.Itoa(i + 1), Content: "part " + strconv.Itoa(i+1), Status: TodoPending})
	}
	a.SetTodos(items)
	got := a.TaskList()
	for _, want := range []string{"Todos (0/21)", long, "part 1\n", "part 20"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if strings.Contains(got, "\x1b") {
		t.Errorf("colors, which the printing shows as text: %q", got)
	}
}
