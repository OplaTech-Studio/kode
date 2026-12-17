package memory_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestSessionStorePersistsAndRestoresTodosAndRejectsTamperedRows(t *testing.T) {
	t.Parallel()

	ws := newToolsWorkspace(t)
	lazyDB := openMemoryTestDB(t, ws.StateDBPath)
	sessions := memory.NewSessionStore(lazyDB)
	ctx := context.Background()

	prefixOpts := agent.PrefixOptions{
		BaseSystemPrompt: "sys",
		HomeKodeDir:      ws.HomeDir,
		WorktreeRoot:     ws.WorktreeRoot,
		ProjectStateDir:  ws.ProjectStateDir,
		Tools: []llm.ToolSpec{
			{Name: "todo_write", Description: "Todo", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
	}
	snap, err := agent.CapturePrefixSnapshot(prefixOpts)
	if err != nil {
		t.Fatal(err)
	}

	sessID := memory.NewUUIDv7()
	hist := []llm.Message{
		{Role: llm.RoleUser, Content: "build todo feature"},
		{Role: llm.RoleAssistant, Content: "working"},
	}
	initialTodos := []ui.TodoItem{
		{ID: "1", Content: "Add migration", Status: ui.TodoCompleted},
		{ID: "2", Content: "Wire resume", Status: ui.TodoInProgress},
		{ID: "3", Content: "Run tests", Status: ui.TodoPending},
	}

	saved, err := sessions.Save(ctx, memory.SaveSessionInput{
		ID:           sessID,
		CWD:          ws.WorktreeRoot,
		WorktreeRoot: ws.WorktreeRoot,
		Prefix:       snap,
		History:      hist,
		Todos:        initialTodos,
	})
	if err != nil {
		t.Fatalf("Save with todos: %v", err)
	}

	resumed, err := sessions.Resume(ctx, ws.WorktreeRoot, sessID, prefixOpts)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if len(resumed.Session.Todos) != 3 ||
		resumed.Session.Todos[0].Status != ui.TodoCompleted ||
		resumed.Session.Todos[1].Content != "Wire resume" ||
		resumed.Session.Todos[2].ID != "3" {
		t.Fatalf("resumed Todos = %+v, want %+v", resumed.Session.Todos, initialTodos)
	}

	// Update todos in place on subsequent turn.
	updatedTodos := []ui.TodoItem{
		{ID: "1", Content: "Add migration", Status: ui.TodoCompleted},
		{ID: "2", Content: "Wire resume", Status: ui.TodoCompleted},
		{ID: "3", Content: "Run tests", Status: ui.TodoInProgress},
	}
	saved2, err := sessions.Save(ctx, memory.SaveSessionInput{
		ID:           sessID,
		Revision:     saved.Revision,
		CWD:          ws.WorktreeRoot,
		WorktreeRoot: ws.WorktreeRoot,
		Prefix:       snap,
		History:      append(hist, llm.Message{Role: llm.RoleUser, Content: "next"}),
		Todos:        updatedTodos,
	})
	if err != nil {
		t.Fatalf("Save updated todos: %v", err)
	}
	resumed2, err := sessions.Resume(ctx, ws.WorktreeRoot, sessID, prefixOpts)
	if err != nil {
		t.Fatalf("Resume updated: %v", err)
	}
	if len(resumed2.Session.Todos) != 3 || resumed2.Session.Todos[2].Status != ui.TodoInProgress {
		t.Fatalf("resumed updated Todos = %+v", resumed2.Session.Todos)
	}

	// Clearing todos persists an empty slice.
	if _, err := sessions.Save(ctx, memory.SaveSessionInput{
		ID:           sessID,
		Revision:     saved2.Revision,
		CWD:          ws.WorktreeRoot,
		WorktreeRoot: ws.WorktreeRoot,
		Prefix:       snap,
		History:      append(hist, llm.Message{Role: llm.RoleUser, Content: "done"}),
		Todos:        nil,
	}); err != nil {
		t.Fatalf("Save cleared todos: %v", err)
	}
	resumed3, err := sessions.Resume(ctx, ws.WorktreeRoot, sessID, prefixOpts)
	if err != nil {
		t.Fatalf("Resume cleared: %v", err)
	}
	if len(resumed3.Session.Todos) != 0 {
		t.Fatalf("expected empty Todos after clear, got %+v", resumed3.Session.Todos)
	}

	// Red-team: tampering with todos_json in SQLite (two in_progress items) fails closed on Resume.
	db, err := lazyDB.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE sessions SET todos_json = ? WHERE id = ?;`,
		`[{"id":"1","content":"a","status":"in_progress"},{"id":"2","content":"b","status":"in_progress"}]`,
		sessID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Resume(ctx, ws.WorktreeRoot, sessID, prefixOpts); err == nil || !strings.Contains(err.Error(), "in_progress") {
		t.Fatalf("expected Resume to reject tampered todos_json, got err=%v", err)
	}
}
