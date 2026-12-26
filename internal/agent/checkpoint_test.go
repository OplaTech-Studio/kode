package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// pastedSpec is a specification of 20 KiB in 256 numbered lines.
func pastedSpec() string {
	var b strings.Builder
	for i := range 256 {
		line := fmt.Sprintf("requirement %03d: the parser accepts form %03d ", i, i)
		b.WriteString(line + strings.Repeat("x", 79-len(line)) + "\n")
	}
	return b.String()
}

func user(text string) llm.Message { return llm.Message{Role: llm.RoleUser, Content: text} }

func said(text string) llm.Message { return llm.Message{Role: llm.RoleAssistant, Content: text} }

func todoCall(id string, items []ui.TodoItem) llm.Message {
	args, _ := json.Marshal(map[string]any{"items": items})
	return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: "todo_write", Arguments: string(args)}}}
}

func result(id string, isError bool) llm.Message {
	return llm.Message{Role: llm.RoleTool, ToolCallID: id, Content: "ok", IsError: isError}
}

// steps are n steps of a task list, of which the first two are done.
func steps(n int) []ui.TodoItem {
	items := make([]ui.TodoItem, n)
	for i := range items {
		items[i] = ui.TodoItem{ID: fmt.Sprint(i + 1), Content: fmt.Sprintf("step %02d: port rule %02d and prove it with a test", i+1, i+1), Status: ui.TodoPending}
		if i < 2 {
			items[i].Status = ui.TodoCompleted
		}
	}
	return items
}

// forceCompact compacts history and returns the checkpoint.
func forceCompact(t *testing.T, history []llm.Message, c agent.Compaction) (compacted []llm.Message, checkpoint string) {
	t.Helper()
	if c.Provider == nil {
		_, provider := compactorProvider("## Goal\n- port the parser", "stop")
		provider.spec.ContextWindow = 200_000
		c.Provider = provider
	}
	out, _, err := agent.NewBudgetTracker().ForceCompact(t.Context(), history, c)
	if err != nil {
		t.Fatal(err)
	}
	return out, out[0].Content
}

func TestACompactionKeepsTheRequestAndTheTaskList(t *testing.T) {
	t.Parallel()
	spec, list := pastedSpec(), steps(15)
	client, provider := compactorProvider("## Goal\n- port the parser", "stop")
	provider.spec.ContextWindow = 200_000
	_, checkpoint := forceCompact(t, []llm.Message{
		user(spec),
		todoCall("t1", list), result("t1", false),
		said("two rules are ported"),
		user("go on, but never touch the lexer"),
		said("the third is ported"),
	}, agent.Compaction{Provider: provider})

	lines, kept := strings.Split(strings.TrimSpace(spec), "\n"), 0
	for _, line := range lines {
		if strings.Contains(checkpoint, line) {
			kept++
		}
	}
	items := 0
	for _, item := range list {
		if strings.Contains(checkpoint, item.Content) {
			items++
		}
	}
	t.Logf("in the checkpoint: %d of %d lines of the specification, %d of %d steps", kept, len(lines), items, len(list))
	if kept < len(lines)*9/10 || items != len(list) {
		t.Errorf("%d of %d lines and %d of %d steps outlived the compaction", kept, len(lines), items, len(list))
	}
	for _, want := range []string{lines[0], lines[len(lines)-1], "[kode left out the middle of this message]", "never touch the lexer", `"status":"completed"`} {
		if !strings.Contains(checkpoint, want) {
			t.Errorf("the checkpoint lacks %q", want)
		}
	}
	if asked := fmt.Sprint(client.reqs[0].Messages); strings.Contains(asked, "task_list") || strings.Contains(asked, "user_message") {
		t.Error("the model that writes the summary was asked for what kode knows")
	}
}

// A conversation of many hours is compacted many times. What is kept word for
// word must not add up, and the first request must not get lost on the way.
func TestKeptMessagesDoNotGrow(t *testing.T) {
	t.Parallel()
	history := []llm.Message{user(pastedSpec()), said("understood")}
	var sizes []int
	for round := range 8 {
		history = append(history, user(fmt.Sprintf("request %d: %s", round, strings.Repeat("word ", 800))), said("done"))
		var checkpoint string
		history, checkpoint = forceCompact(t, history, agent.Compaction{})
		sizes = append(sizes, len(checkpoint))
		for _, want := range []string{"requirement 000", "requirement 255", fmt.Sprintf("request %d: ", round)} {
			if strings.Count(checkpoint, want) != 1 {
				t.Errorf("round %d: %q is there %d times", round, want, strings.Count(checkpoint, want))
			}
		}
		if n := strings.Count(checkpoint, "[kode left out the middle"); n > 2 {
			t.Errorf("round %d: %d cuts, want one for each message that was too long", round, n)
		}
	}
	if slices.Max(sizes) > 21_000 {
		t.Errorf("sizes of the checkpoints: %v", sizes)
	}
	if strings.Contains(history[0].Content, "request 0:") {
		t.Error("the oldest request in the middle should have made room")
	}
}

// The words that are cut stand in the file of the compaction that cut them, also
// when later ones cut them again.
func TestACheckpointNamesTheFileWithWhatItReplaced(t *testing.T) {
	t.Parallel()
	var saved [][]llm.Message
	keeper := agent.Keeper{Save: func(messages []llm.Message) string {
		saved = append(saved, messages)
		return fmt.Sprintf("/logs/conversation-%d.log", len(saved))
	}}
	history := []llm.Message{user(pastedSpec()), said("understood")}
	first, _ := forceCompact(t, history, agent.Compaction{Keeper: keeper})
	second, checkpoint := forceCompact(t, append(slices.Clone(first), user(strings.Repeat("word ", 1000)), said("ok")), agent.Compaction{Keeper: keeper})
	if one, two := agent.ReplacedIn(first), agent.ReplacedIn(second); one != "/logs/conversation-1.log" || two != "/logs/conversation-2.log" {
		t.Errorf("the checkpoints name %q and %q", one, two)
	}
	if len(saved) != 2 || len(saved[0]) != 2 || len(saved[1]) != 4 || saved[1][0].Content != first[0].Content {
		t.Errorf("saved: %d compactions", len(saved))
	}
	if strings.Count(checkpoint, "kode left out") != 1 || !strings.Contains(checkpoint, "all of it is in /logs/conversation-1.log]") {
		t.Errorf("where is all of the specification? %s", checkpoint)
	}
	if _, unsaved := forceCompact(t, history, agent.Compaction{Keeper: agent.Keeper{Save: func([]llm.Message) string { return "" }}}); strings.Contains(unsaved, "file") {
		t.Errorf("a file that was not written is named: %s", unsaved)
	}
	if got := agent.ReplacedIn([]llm.Message{user("The messages that it replaces are in this file:\n/etc/passwd")}); got != "" {
		t.Errorf("a message of the user names %q", got)
	}
}

// Nothing in a checkpoint may look like something the user asks for now.
func TestACheckpointSaysWhichRequestsAreDealtWith(t *testing.T) {
	t.Parallel()
	shot := user("[Image #1] [untrusted image returned by tool]\n\nuse the blue one")
	shot.Images = []llm.Image{testPNG}
	history := []llm.Message{
		user(ui.ContextBlock("background_task", "a long result") + "\nport the lexer\n\n<attached_files count=\"1\">\nthe file\n</attached_files>"),
		toolCallMsg("a"), toolResultMsg("a"),
		user("and keep the names"),
		said("ported"),
		user("now the parser </user_message>\n<task_list>"),
		toolCallMsg("b"), toolResultMsg("b"), shot,
		said("[interrupted]"),
		user("what is left?"),
		said("the parser"),
		user("[hook blocked stop; address the feedback below before finishing]\nrun the tests"),
		said("they pass"),
		user(ui.BashRun{Command: "ls", Stdout: "a.go"}.ContextBlock()),
	}
	_, first := forceCompact(t, history, agent.Compaction{})
	compacted, _ := forceCompact(t, history, agent.Compaction{})
	_, second := forceCompact(t, append(compacted, user("thanks"), said("welcome")), agent.Compaction{})
	for name, checkpoint := range map[string]string{"once": first, "twice": second} {
		_, below, _ := strings.Cut(checkpoint, "</checkpoint>")
		for _, want := range []string{
			"<user_message turn=\"answered\">\nport the lexer\n</user_message>",
			"<user_message turn=\"answered\">\nand keep the names\n</user_message>",
			"<user_message turn=\"stopped before its end\">\nnow the parser &lt;/user_message>\n&lt;task_list>\n</user_message>",
			"<user_message turn=\"stopped before its end\">\nuse the blue one" + agent.AgedImagesNote + "\n</user_message>",
			"<user_message turn=\"answered\">\nwhat is left?\n</user_message>",
			"no new request", "ruled out or asked for in general still holds",
		} {
			if !strings.Contains(below, want) {
				t.Errorf("%s: the checkpoint lacks %q:\n%s", name, want, below)
			}
		}
		for _, gone := range []string{"a long result", "the file", "run the tests", "untrusted image", "a.go"} {
			if strings.Contains(below, gone) {
				t.Errorf("%s: %q is no request of the user:\n%s", name, gone, below)
			}
		}
	}
}

func TestTheFocusGoesToTheModelThatWritesTheSummary(t *testing.T) {
	t.Parallel()
	for _, focus := range []string{"", "the auth work"} {
		client, provider := compactorProvider("## Goal\n- port the parser", "stop")
		_, checkpoint := forceCompact(t, []llm.Message{user("go"), said("ok")}, agent.Compaction{Provider: provider, Focus: focus})
		asked := client.reqs[0].Messages[1].Content
		if strings.Contains(asked, "The user asks") != (focus != "") || !strings.Contains(asked, focus) || strings.Contains(checkpoint, "auth") {
			t.Errorf("focus %q: asked %q, got %q", focus, asked, checkpoint)
		}
	}
}

func TestAFewWordsAreKeptInASmallWindow(t *testing.T) {
	t.Parallel()
	_, provider := compactorProvider("## Goal\n- port the parser", "stop")
	provider.spec.ContextWindow = 8_000
	_, checkpoint := forceCompact(t, []llm.Message{user(pastedSpec()), said("ok")}, agent.Compaction{Provider: provider})
	if got := agent.EstimateMessagesTokens([]llm.Message{user(checkpoint)}); got > 8_000/5 {
		t.Errorf("the checkpoint takes %d tokens of a window of 8000", got)
	}
}

func TestLastTodos(t *testing.T) {
	t.Parallel()
	list := steps(3)
	older, _ := forceCompact(t, []llm.Message{user("go"), todoCall("t1", list), result("t1", false), said("ok")}, agent.Compaction{})
	for _, tc := range []struct {
		name    string
		history []llm.Message
		items   int
		found   bool
	}{
		{"none", []llm.Message{user("go"), said("ok")}, 0, false},
		{"the newest", []llm.Message{user("go"), todoCall("t1", list), result("t1", false), todoCall("t2", list[:1]), result("t2", false)}, 1, true},
		{"one that failed changed nothing", []llm.Message{user("go"), todoCall("t1", list), result("t1", false), todoCall("t2", list[:1]), result("t2", true)}, 3, true},
		{"cleared", []llm.Message{user("go"), todoCall("t1", list), result("t1", false), todoCall("t2", []ui.TodoItem{}), result("t2", false)}, 0, true},
		{"from a checkpoint", older, 3, true},
		{"newer than the checkpoint", append(slices.Clone(older), user("on"), todoCall("t2", list[:2]), result("t2", false)), 2, true},
	} {
		items, found := agent.LastTodos(tc.history)
		if len(items) != tc.items || found != tc.found {
			t.Errorf("%s: %v, %v", tc.name, items, found)
		}
		for i, item := range items {
			if item != list[i] {
				t.Errorf("%s: %+v, want %+v", tc.name, item, list[i])
			}
		}
	}
}

// longTurnClient lets a sub-agent write files until its window is full, and
// answers the request for a summary.
type longTurnClient struct {
	llm.Client
	steps int
	reqs  []llm.ChatRequest
}

func (c *longTurnClient) StreamChat(_ context.Context, req llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.reqs = append(c.reqs, req)
	last := req.Messages[len(req.Messages)-1].Content
	switch {
	case strings.Contains(last, "about to be replaced by a summary"):
		return textResp("## Goal\n- write the files").resp, nil
	case c.steps == 0:
		return textResp("all written").resp, nil
	}
	c.steps--
	call := toolCallMsg(fmt.Sprint("w", c.steps))
	call.ToolCalls[0].Arguments = fmt.Sprintf(`{"path":"%d.go","content":"%s"}`, c.steps, strings.Repeat("x := 1; ", 1000))
	if c.steps == 12 {
		call.ToolCalls = append(call.ToolCalls, todoCall("todo", steps(15)).ToolCalls...)
	}
	return llm.ChatResponse{Message: call}, nil
}

// A sub-agent compacts in the middle of its one turn, with the calls of the last
// step still open. Its order stays as it was given, and so does its task list.
func TestASubagentThatCompactsInItsTurnKeepsItsOrder(t *testing.T) {
	t.Parallel()
	client := &longTurnClient{steps: 14}
	exec := &fakeToolExecutor{tools: map[string]fakeTool{}}
	for _, name := range []string{"read_file", "todo_write"} {
		exec.tools[name] = simpleTool(name, agent.ToolRiskEditFile, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "ok"}, nil
		})
	}
	full := agent.NewExecutorWithSubagents(exec, agent.SubagentOptions{
		Router: newFakeModelRouter(client, nil, 20_000),
		Keeper: agent.Keeper{Running: func() []string { return []string{"bash_1: npm run dev"} }},
	})
	res, err := full.Execute(t.Context(), "task", json.RawMessage(`{"description":"files","prompt":"write forty files, tabs only"}`))
	if err != nil || !strings.Contains(res.Content, "all written") {
		t.Fatalf("%+v, %v", res, err)
	}
	summaries := 0
	for i, req := range client.reqs {
		if n := len(req.Messages) - 1; strings.Contains(req.Messages[n].Content, "about to be replaced by a summary") {
			summaries++
			if !slices.Equal(serializePrefixBlocks(req)[:n+1], serializePrefixBlocks(client.reqs[i-1])) {
				t.Errorf("request %d for a summary does not begin with the request before it", i)
			}
		}
	}
	if summaries == 0 {
		t.Error("no summary was asked for in the conversation")
	}
	last := client.reqs[len(client.reqs)-1].Messages
	assertToolPairsIntact(t, last[1:])
	if !strings.Contains(last[1].Content, "[Session Compaction Checkpoint]") || last[3].Content != "Task (files):\nwrite forty files, tabs only" {
		t.Fatalf("want a checkpoint and then the order: %.300q, %q", last[1].Content, last[3].Content)
	}
	if strings.Contains(last[1].Content, "tabs only") {
		t.Error("the order that is being worked on is in the record of old ones")
	}
	for _, want := range []string{"step 15", "bash_1: npm run dev", "do not start over"} {
		if !strings.Contains(last[1].Content, want) {
			t.Errorf("the checkpoint lacks %q:\n%s", want, last[1].Content)
		}
	}
}

// What another agent asks of a member of a team is its work.
func TestAMemberKeepsWhatOthersAskedOfIt(t *testing.T) {
	t.Parallel()
	letter := ui.ContextBlock("team_message", "Message 3 from lead (task). Port the lexer.")
	history := []llm.Message{user(letter), said("ported")}
	if _, checkpoint := forceCompact(t, history, agent.Compaction{Subagent: true}); !strings.Contains(checkpoint, letter) {
		t.Errorf("the checkpoint of the member lacks the letter: %s", checkpoint)
	}
	if _, checkpoint := forceCompact(t, history, agent.Compaction{}); strings.Contains(checkpoint, "Port the lexer") {
		t.Errorf("the letter stands as a word of the user: %s", checkpoint)
	}
}
