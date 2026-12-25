package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func sseAnswerFrames(text string) []string {
	raw, _ := json.Marshal(text)
	return []string{
		`data: {"choices":[{"delta":{"content":` + string(raw) + `}}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":5}}`,
		`data: [DONE]`,
	}
}

func TestRewindModesConversationPersistenceTodosAndPrefixInvariance(t *testing.T) {
	t.Parallel()

	// Scripted 2-turn coding session:
	// Turn 1: reads main.go, edits v0 -> v1, sets todo list [t1 in_progress].
	// Turn 2: edits main.go v1 -> v2, creates created_t2.txt, updates todo list [t1 completed, t2 in_progress].
	var reqNum atomic.Int32
	srv := newFakeSSEServer(t, func(_, _ int) []string {
		switch reqNum.Add(1) {
		case 1:
			return []string{sseToolCallFrame("c1", "read_file", map[string]any{"path": "main.go"}), `data: [DONE]`}
		case 2:
			return []string{sseToolCallFrame("c2", "edit_file", map[string]any{
				"path":     "main.go",
				"old_text": "v0",
				"new_text": "v1",
			}), `data: [DONE]`}
		case 3:
			return []string{sseToolCallFrame("c3", "todo_write", map[string]any{
				"items": []map[string]string{{"id": "1", "content": "turn1-task", "status": "in_progress"}},
			}), `data: [DONE]`}
		case 4:
			return sseAnswerFrames("finished turn 1")
		case 5:
			return []string{sseToolCallFrame("c4", "edit_file", map[string]any{
				"path":     "main.go",
				"old_text": "v1",
				"new_text": "v2",
			}), `data: [DONE]`}
		case 6:
			return []string{sseToolCallFrame("c5", "write_file", map[string]any{
				"path":    "created_t2.txt",
				"content": "hello from turn 2\n",
			}), `data: [DONE]`}
		case 7:
			return []string{sseToolCallFrame("c6", "todo_write", map[string]any{
				"items": []map[string]string{
					{"id": "1", "content": "turn1-task", "status": "completed"},
					{"id": "2", "content": "turn2-task", "status": "in_progress"},
				},
			}), `data: [DONE]`}
		default:
			return sseAnswerFrames("finished turn 2")
		}
	})

	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	mainPath := filepath.Join(repoDir, "main.go")
	createdPath := filepath.Join(repoDir, "created_t2.txt")
	if err := os.WriteFile(mainPath, []byte("package main\n// v0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestProviderConfig(t, homeDir, srv.URL)

	inst, err := newApp(cliOptions{
		CWD:            repoDir,
		HomeDir:        homeDir,
		PermissionMode: "acceptEdits",
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	if err := inst.attachTools(context.Background(), nil, nil); err != nil {
		t.Fatalf("attachTools: %v", err)
	}
	sess, loop, err := inst.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatalf("newAgentLoop: %v", err)
	}
	initialPrefix := sess.Prefix()
	active := newActiveSession()

	runTurn := func(prompt string) {
		t.Helper()
		end := active.beginTurn(inst, sess, false)
		_, runErr := loop.RunTurn(context.Background(), prompt, agent.TurnHooks{})
		end()
		if runErr != nil {
			t.Fatalf("RunTurn(%q): %v", prompt, runErr)
		}
		active.saveBestEffort(context.Background(), inst, sess)
	}

	runTurn("first request")
	histAfterT1 := len(sess.History())
	runTurn("second request")
	histAfterT2 := len(sess.History())
	if histAfterT2 <= histAfterT1 {
		t.Fatalf("expected turn 2 to grow history: t1=%d t2=%d", histAfterT1, histAfterT2)
	}

	var rewoundPrompts []string
	rw := &rewindUI{app: inst, session: sess, active: active, onConversationRewound: func(p string) {
		rewoundPrompts = append(rewoundPrompts, p)
	}}

	// 1. "Code only" rewind to before Turn 2: restores main.go to v1 and deletes created_t2.txt,
	// while keeping conversation history untouched (still histAfterT2 messages!).
	turns := rw.turns()
	if len(turns) != 2 || turns[0].turn != 2 || turns[1].turn != 1 {
		t.Fatalf("turns = %+v, want [turn 2, turn 1]", turns)
	}
	planT2, err := inst.Tools.PlanRestore(active.currentID(), 2)
	if err != nil {
		t.Fatalf("PlanRestore(2): %v", err)
	}
	if _, err := rw.applyRewind(context.Background(), turns[0], ui.RewindCodeOnly, planT2); err != nil {
		t.Fatalf("applyRewind(CodeOnly, 2): %v", err)
	}
	if got, _ := os.ReadFile(mainPath); string(got) != "package main\n// v1\n" {
		t.Fatalf("after CodeOnly rewind to turn 2, main.go = %q", string(got))
	}
	if _, err := os.Lstat(createdPath); !os.IsNotExist(err) {
		t.Fatalf("expected created_t2.txt removed by CodeOnly rewind, err=%v", err)
	}
	if len(sess.History()) != histAfterT2 {
		t.Fatalf("CodeOnly rewind mutated conversation history: got %d, want %d", len(sess.History()), histAfterT2)
	}

	// 2. "Conversation only" rewind to before Turn 2: truncates conversation back to histAfterT1,
	// restores Turn 1 todos, preserves frozen prefix identically, leaves main.go at v1 on disk,
	// and persists truncated conversation to SessionStore for /resume!
	if _, err := rw.applyRewind(context.Background(), rw.turns()[0], ui.RewindConversationOnly, tools.RestorePlan{SessionID: active.currentID(), FromTurn: 2}); err != nil {
		t.Fatalf("applyRewind(ConversationOnly, 2): %v", err)
	}
	if len(sess.History()) != histAfterT1 {
		t.Fatalf("ConversationOnly history len = %d, want %d", len(sess.History()), histAfterT1)
	}
	if sess.Prefix().SystemSHA256 != initialPrefix.SystemSHA256 || sess.Prefix().ToolSpecsSHA256 != initialPrefix.ToolSpecsSHA256 {
		t.Fatal("frozen session prefix changed during conversation rewind")
	}
	todos := inst.Todos.MainItems()
	if len(todos) != 1 || todos[0].ID != "1" || todos[0].Status != ui.TodoInProgress {
		t.Fatalf("expected todos rewound to pre-turn-2 state, got %+v", todos)
	}
	if got, _ := os.ReadFile(mainPath); string(got) != "package main\n// v1\n" {
		t.Fatalf("ConversationOnly touched main.go: %q", string(got))
	}

	// Verify /resume loads the truncated 1-turn conversation from state.db!
	resumedRes, err := inst.Sessions.Resume(context.Background(), inst.Workspace.CWD, active.currentID(), sess.PrefixOptionsSnapshot())
	if err != nil {
		t.Fatalf("Sessions.Resume after ConversationOnly rewind: %v", err)
	}
	if len(resumedRes.Session.History) != histAfterT1 {
		t.Fatalf("persisted session history len = %d, want %d", len(resumedRes.Session.History), histAfterT1)
	}
	for _, m := range resumedRes.Session.History {
		if strings.Contains(m.Content, "second request") || strings.Contains(m.Content, "finished turn 2") {
			t.Fatalf("rewound turn 2 message still persisted in state.db: %+v", m)
		}
	}

	// 3. "Both code and conversation" rewind to before Turn 1: restores main.go to v0,
	// truncates history to 0 messages, clears todos, and removes the empty session from state.db!
	planT1, err := inst.Tools.PlanRestore(active.currentID(), 1)
	if err != nil {
		t.Fatalf("PlanRestore(1): %v", err)
	}
	if _, err := rw.applyRewind(context.Background(), rw.turns()[0], ui.RewindBoth, planT1); err != nil {
		t.Fatalf("applyRewind(Both, 1): %v", err)
	}
	if got, _ := os.ReadFile(mainPath); string(got) != "package main\n// v0\n" {
		t.Fatalf("after Both rewind to turn 1, main.go = %q", string(got))
	}
	if !slices.Equal(rewoundPrompts, []string{"second request", "first request"}) {
		t.Fatalf("prompts handed back after conversation rewinds = %q, want the rewound turns' prompts", rewoundPrompts)
	}
	if len(sess.History()) != 0 || len(inst.Todos.MainItems()) != 0 {
		t.Fatalf("expected empty history and todos after rewinding turn 1, got hist=%d todos=%+v", len(sess.History()), inst.Todos.MainItems())
	}
	if _, err := inst.Sessions.Resume(context.Background(), inst.Workspace.CWD, "latest", sess.PrefixOptionsSnapshot()); !errors.Is(err, memory.ErrSessionNotFound) {
		t.Fatalf("expected rewound-to-zero session removed from state.db, got err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(inst.Checkpoints.Dir(), active.currentID())); !os.IsNotExist(err) {
		t.Fatalf("checkpoints of the deleted session remain: err=%v", err)
	}
}

func TestRewindSameWorktreeSubagentCapturedWhileIsolatedWorktreeIgnored(t *testing.T) {
	t.Parallel()

	// Turn 1 spawns a same-worktree `task` sub-agent (worktree: false) that writes sub_edit.txt.
	var step atomic.Int32
	srv := newFakeSSEServer(t, func(_, _ int) []string {
		switch step.Add(1) {
		case 1:
			return []string{sseToolCallFrame("t1", "task", map[string]any{
				"description": "write sub_edit",
				"prompt":      "create sub_edit.txt",
				"worktree":    false,
			}), `data: [DONE]`}
		case 2:
			return []string{sseToolCallFrame("s1", "write_file", map[string]any{
				"path":    "sub_edit.txt",
				"content": "written by same-worktree task\n",
			}), `data: [DONE]`}
		case 3:
			return sseAnswerFrames("subtask done")
		default:
			return sseAnswerFrames("main turn done")
		}
	})

	homeDir, repoDir := newTUITestRepo(t, srv.URL, "")
	var out, errOut bytes.Buffer
	err := runApp(context.Background(), cliOptions{
		CWD:            repoDir,
		HomeDir:        homeDir,
		PrintPrompt:    "delegate write",
		PermissionMode: "acceptEdits",
	}, strings.NewReader(""), &out, &errOut)
	if err != nil {
		t.Fatalf("runApp: %v\n%s", err, errOut.String())
	}
	subFile := filepath.Join(repoDir, "sub_edit.txt")
	if _, err := os.Stat(subFile); err != nil {
		t.Fatalf("expected sub_edit.txt created: %v", err)
	}

	// Resume the session and rewind Turn 1 code: sub_edit.txt written by same-worktree sub-agent MUST be removed!
	inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir, PermissionMode: "acceptEdits"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close() })
	if err := inst.attachTools(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	sess, _, err := inst.newAgentLoop(nil, agent.TurnHooks{})
	if err != nil {
		t.Fatal(err)
	}
	active := newActiveSession()
	resumer := &appSessionResumer{app: inst, session: sess, active: active}
	if _, err := resumer.Resume(context.Background(), "latest"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := inst.Checkpoints.TurnFileCount(active.currentID(), 1); got != 1 {
		t.Fatalf("expected same-worktree sub-agent write captured in turn 1 checkpoint, count=%d", got)
	}

	// Simulate an isolated-worktree task registry (mirroring newGitWorktreeFactory where Checkpoints is nil)
	// running while Turn 2 is active on the main session: its write must NOT pollute the main session's manifest!
	wtDir := filepath.Join(t.TempDir(), "isolated-wt")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wtRoot, err := os.OpenRoot(wtDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wtRoot.Close() })
	wtWS := inst.Workspace
	wtWS.WorktreeRoot = wtDir
	wtWS.CWD = wtDir
	wtReg, err := tools.NewCoreRegistry(tools.CoreOptions{
		Config:         inst.Config,
		Workspace:      wtWS,
		WorkspaceRoot:  wtRoot,
		Authorizer:     inst.Authorizer.WithWorktreeRoot(wtDir),
		ReadTracker:    tools.NewReadTracker(),
		SandboxStatus:  inst.SandboxStatus,
		SelfExecutable: inst.SelfExecutable,
	})
	if err != nil {
		t.Fatalf("NewCoreRegistry(isolated): %v", err)
	}
	t.Cleanup(func() { _ = wtReg.Close() })

	inst.Checkpoints.BeginTurn(active.currentID(), 2)
	wtRes, wtErr := wtReg.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"iso_only.txt","content":"isolated branch edit\n"}`))
	inst.Checkpoints.EndTurn()
	if wtErr != nil || wtRes.IsError {
		t.Fatalf("isolated write_file failed: res=%+v err=%v", wtRes, wtErr)
	}
	if got := inst.Checkpoints.TurnFileCount(active.currentID(), 2); got != 0 {
		t.Fatalf("isolated worktree write polluted main session checkpoint manifest: turn 2 count=%d", got)
	}

	plan, err := inst.Tools.PlanRestore(active.currentID(), 1)
	if err != nil || plan.RestorableCount() != 1 {
		t.Fatalf("PlanRestore = %+v, %v", plan, err)
	}
	if _, err := inst.Tools.ExecuteRestore(context.Background(), plan, true); err != nil {
		t.Fatalf("ExecuteRestore: %v", err)
	}
	if _, err := os.Lstat(subFile); !os.IsNotExist(err) {
		t.Fatalf("expected sub_edit.txt deleted on rewind, err=%v", err)
	}
}

func TestInteractiveREPLDoubleEscAndSlashRewindFlow(t *testing.T) {
	t.Parallel()

	var req atomic.Int32
	srv := newFakeSSEServer(t, func(_, _ int) []string {
		switch req.Add(1) {
		case 1:
			return []string{sseToolCallFrame("w1", "write_file", map[string]any{
				"path":    "hello.txt",
				"content": "created in turn 1\n",
			}), `data: [DONE]`}
		case 2:
			return sseAnswerFrames("created hello.txt")
		case 3:
			return []string{sseToolCallFrame("w2", "write_file", map[string]any{
				"path":    "second.txt",
				"content": "created in turn 2\n",
			}), `data: [DONE]`}
		default:
			return sseAnswerFrames("created second.txt")
		}
	})

	homeDir, repoDir := newTUITestRepo(t, srv.URL, "ui:\n  tui: classic\npermissions:\n  default_mode: acceptEdits\n")
	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close() })
	out := &lockedTestBuf{}
	done := make(chan error, 1)
	go func() {
		done <- runApp(context.Background(), cliOptions{
			CWD:            repoDir,
			HomeDir:        homeDir,
			Terminal:       smallTTY{90, 30},
			OutputTerminal: true,
		}, inR, out, &bytes.Buffer{})
	}()

	send := func(s string) {
		t.Helper()
		if _, err := io.WriteString(inW, s); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	waitFor := func(what string, pred func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !pred(out.String()) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; output:\n%s", what, out.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	waitFor("startup banner", func(s string) bool { return strings.Contains(s, "kode ") })
	send("create hello\r")
	waitFor("turn 1 answer", func(s string) bool { return strings.Contains(s, "created hello.txt") })
	send("create second\r")
	waitFor("turn 2 answer", func(s string) bool { return strings.Contains(s, "created second.txt") })

	// Trigger rewind via Esc-Esc (\x1b\x1b) on the empty prompt!
	send("\x1b\x1b")
	waitFor("rewind turn picker", func(s string) bool { return strings.Contains(s, "Rewind to before a turn") })
	// Enter selects top item (turn 2).
	send("\r")
	waitFor("rewind mode dialog", func(s string) bool { return strings.Contains(s, "What do you want to rewind?") })
	// Choose option 1 ("Both code and conversation").
	send("1")
	waitFor("rewind confirm dialog", func(s string) bool {
		return strings.Contains(s, "second.txt") && strings.Contains(s, "Do you want to proceed")
	})
	// Confirm with "y".
	send("y")
	waitFor("rewind completion notice", func(s string) bool { return strings.Contains(s, "rewound to before turn 2") })
	// The rewound prompt is back in the input box, ready to edit and send.
	afterRewind := strings.LastIndex(out.String(), "rewound to before turn 2")
	waitFor("rewound prompt in the input box", func(s string) bool { return strings.Contains(s[afterRewind:], "create second") })
	send("\x03") // clear the box before the next command

	if _, err := os.Lstat(filepath.Join(repoDir, "second.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected second.txt deleted by Esc-Esc rewind, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "hello.txt")); err != nil {
		t.Fatalf("expected hello.txt from turn 1 still present, err=%v", err)
	}

	// Now also exercise "/rewind 1" slash command with "Code only" ("2") and confirm ("y"), then quit ("\x04").
	mark := len(out.String())
	send("/rewind 1\r")
	waitFor("slash rewind mode dialog", func(s string) bool { return strings.Contains(s[mark:], "What do you want to rewind?") })
	send("2")
	waitFor("slash rewind confirm dialog", func(s string) bool { return strings.Contains(s[mark:], "Restore workspace files to before this turn?") })
	send("y")
	waitFor("slash rewind result", func(s string) bool { return strings.Contains(s[mark:], "rewound to before turn 1") })

	if _, err := os.Lstat(filepath.Join(repoDir, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected hello.txt deleted by /rewind 1 code-only, err=%v", err)
	}

	// "/fork" offers "from here" first and the oldest turn last, whose prompt
	// comes back to the input box.
	mark = len(out.String())
	send("one more\r")
	waitFor("another answer", func(s string) bool { return strings.Contains(s[mark:], "created second.txt") })
	send("/fork\r")
	waitFor("fork picker", func(s string) bool { return strings.Contains(s[mark:], "before #1") })
	send("\x1b[B\x1b[B\r")
	waitFor("fork result", func(s string) bool { return strings.Contains(s[mark:], "forked from before turn 1") })
	afterFork := strings.LastIndex(out.String(), "forked from before turn 1")
	waitFor("prompt in the input box", func(s string) bool { return strings.Contains(s[afterFork:], "create hello") })
	send("\x03")

	send("\x04")
	if err := <-done; err != nil {
		t.Fatalf("runApp exit: %v", err)
	}
}

// A checkpoint made while a turn ran holds the turn's first steps. Cutting the
// conversation before that turn would leave a model that believes its files are
// written, so only the files can go back.
func TestRewindCannotCutATurnItsCheckpointHasBegun(t *testing.T) {
	t.Parallel()
	msg := func(role llm.Role, text string) llm.Message { return llm.Message{Role: role, Content: text} }
	for note, want := range map[string]bool{"": true, agent.RunningTurnNote: false} {
		hist := []llm.Message{
			msg(llm.RoleUser, sessionCompactionPrefix+"\nsummary"+note), msg(llm.RoleAssistant, "Checkpoint loaded."),
			msg(llm.RoleUser, "write the files"), msg(llm.RoleAssistant, "written"),
			msg(llm.RoleUser, "test them"), msg(llm.RoleAssistant, "tested"),
		}
		turns := extractHistoryTurns(hist)
		if len(turns) != 2 || turns[0].begun == want || turns[1].begun {
			t.Errorf("note %q: %+v", note, turns)
		}
	}
}

func TestACompactedTurnTakesNoTurnsWithIt(t *testing.T) {
	t.Parallel()
	turns := []rewindTurnEntry{{turn: 7, hasConversation: true}, {turn: 6, hasConversation: true}, {turn: 3}}
	for i, want := range []int{1, 2, 0} {
		if got := turnsCutWith(turns, turns[i]); got != want {
			t.Errorf("back to before turn %d: %d turns, want %d", turns[i].turn, got, want)
		}
	}
}

// Else the turns after it have the numbers, and get the files, of others.
func TestTheFeedbackOfAStopHookIsNoTurn(t *testing.T) {
	t.Parallel()
	hist := []llm.Message{
		{Role: llm.RoleUser, Content: "write it"}, {Role: llm.RoleAssistant, Content: "written"},
		{Role: llm.RoleUser, Content: "[hook blocked stop; address the feedback below before finishing]\nrun the tests"},
		{Role: llm.RoleAssistant, Content: "they pass"},
		{Role: llm.RoleUser, Content: "commit it"}, {Role: llm.RoleAssistant, Content: "done"},
	}
	turns := extractHistoryTurns(hist)
	if len(turns) != 2 || turns[0].prompt != "write it" || turns[1].prompt != "commit it" || turns[1].historyIdx != 4 {
		t.Errorf("%+v", turns)
	}
}
