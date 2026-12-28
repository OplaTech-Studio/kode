package tools_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func TestAnAgentThatMakesAScreenIsToldOnceWhatMakesAGoodOne(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	const note = "[about screens]"
	reg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config: env.cfg, Workspace: env.ws, WorkspaceRoot: env.wsRoot, Authorizer: env.authorizer, ReadTracker: env.tracker, ScreenNote: note,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	exec := tools.AsAgentExecutor(reg)
	content := "x"
	const film = "about the film"
	want := note
	write := func(ctx context.Context, path string) bool {
		t.Helper()
		out, err := exec.Execute(ctx, "write_file", mustJSON(t, map[string]any{"path": path, "content": content}))
		if err != nil || out.IsError {
			t.Fatalf("write %s: %+v, %v", path, out, err)
		}
		return strings.Contains(out.Content, want)
	}
	one := agent.WithDeliveredRules(t.Context(), agent.NewDeliveredRules())
	other := agent.WithDeliveredRules(t.Context(), agent.NewDeliveredRules())
	if write(one, "main.go") {
		t.Error("it is told about screens with a file that nobody sees")
	}
	content = `import {AbsoluteFill} from "remotion"`
	if write(one, "src/Film.tsx") {
		t.Error("a film is taken for a screen")
	}
	want = film
	if !write(other, "src/Film.tsx") || write(other, "src/Root.tsx") {
		t.Error("want the note about films with the first part of one, and only there")
	}
	content, want = "from pptx import Presentation", "about the pages"
	if !write(one, "slides.py") || write(one, "more.py") {
		t.Error("want the note about pages with the program that makes them, and only there")
	}
	content, want = "x", note
	if !write(one, "style.CSS") || write(one, "page.html") {
		t.Error("want the note with the first part of a screen, and only there")
	}
	if !write(other, "App.tsx") {
		t.Error("another agent does not know it from the first")
	}
	if write(t.Context(), "b.css") {
		t.Error("without a record it would come with every call")
	}
}
