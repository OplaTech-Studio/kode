package memory_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

// A provider checks what it gets back, so a resumed session must hold the very
// bytes it sent.
func TestProviderStateSurvivesResumeByteForByte(t *testing.T) {
	t.Parallel()
	ws := newToolsWorkspace(t)
	sessions := memory.NewSessionStore(openMemoryTestDB(t, ws.StateDBPath))
	prefixOpts := agent.PrefixOptions{BaseSystemPrompt: "sys", HomeKodeDir: ws.HomeDir, WorktreeRoot: ws.WorktreeRoot, ProjectStateDir: ws.ProjectStateDir}
	snap, err := agent.CapturePrefixSnapshot(prefixOpts)
	if err != nil {
		t.Fatal(err)
	}
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "look"},
		{Role: llm.RoleAssistant, Content: "done", State: &llm.ProviderState{
			Protocol: "anthropic", Model: "m",
			// Spaces, a tag, a line separator and a lone byte: what encoding JSON again would change.
			Data: []byte("[ {\"signature\" : \"<a&b>\u2028\xff\"} ]\n"),
		}},
	}
	ctx := context.Background()
	if _, err := sessions.Save(ctx, memory.SaveSessionInput{
		ID: memory.NewUUIDv7(), CWD: ws.WorktreeRoot, WorktreeRoot: ws.WorktreeRoot, Prefix: snap, History: history,
	}); err != nil {
		t.Fatal(err)
	}
	resumed, err := sessions.Resume(ctx, ws.WorktreeRoot, "1", prefixOpts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resumed.Session.History, history) {
		t.Errorf("resumed history = %+v, want %+v", resumed.Session.History, history)
	}
}
