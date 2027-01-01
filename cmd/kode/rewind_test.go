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
	rw := &rewindUI{app: inst, session: sess, active: active, onConversationRewound: func(p string, _ []llm.Image) {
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
		deadline := time.Now().Add(30 * time.Second)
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
	pressUntil(t, send, out, "1", "Do you want to proceed")
	waitFor("the file in the dialog", func(s string) bool { return strings.Contains(s, "second.txt") })
	// Confirm with "y".
	pressUntil(t, send, out, "y", "rewound to before turn 2")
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
	pressUntil(t, send, out, "2", "Restore workspace files to before this turn?")
	pressUntil(t, send, out, "y", "rewound to before turn 1")

	if _, err := os.Lstat(filepath.Join(repoDir, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected hello.txt deleted by /rewind 1 code-only, err=%v", err)
	}

	// "/fork" offers "from here" first and the oldest turn last, whose prompt
	// comes back to the input box.
	mark = len(out.String())
	send("one more\r")
	waitFor("another answer", func(s string) bool { return strings.Contains(s[mark:], "created second.txt") })
	send("/fork\r")
	waitFor("fork picker", func(s string) bool { return strings.Contains(s[mark:], "before turn 1") })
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

// What goes back into the box is what was typed there: the pictures too, and not a
// command of bash mode that was run before.
func TestATurnRemembersItsMessageAsItWasTyped(t *testing.T) {
	t.Parallel()
	run := ui.BashRun{Command: "git status", Stdout: "clean"}.ContextBlock()
	hist := []llm.Message{
		{Role: llm.RoleUser, Content: run + "\n\n[Image #1] commit\nthis", Images: []llm.Image{{MediaType: "image/png"}}},
		{Role: llm.RoleAssistant, Content: "done"},
	}
	turns := extractHistoryTurns(hist)
	if len(turns) != 1 || turns[0].typed != "[Image #1] commit\nthis" || len(turns[0].images) != 1 || turns[0].prompt != "[Image #1] commit this" {
		t.Errorf("%+v", turns)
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

// rewindRig is a session in a repository with the tools attached, for the
// checks of /rewind that change files and checkpoints.
type rewindRig struct {
	app    *app
	sess   *agent.Session
	active *activeSession
	home   string
	repo   string
}

func newRewindRig(t *testing.T) *rewindRig {
	t.Helper()
	homeDir, repoDir := newTUITestRepo(t, "http://127.0.0.1:1", "")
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
	return &rewindRig{app: inst, sess: sess, active: newActiveSession(), home: homeDir, repo: repoDir}
}

func (r *rewindRig) ui() *rewindUI {
	return &rewindUI{app: r.app, session: r.sess, active: r.active}
}

type turnWrite struct{ path, content string }

// runTurn records one turn: it starts the turn (activating the checkpointing
// and taking the pre-turn snapshot), writes each file with the real tool, and
// appends the turn's messages.
func (r *rewindRig) runTurn(t *testing.T, prompt string, writes ...turnWrite) {
	t.Helper()
	end := r.active.beginTurn(r.app, r.sess, false)
	r.write(t, writes...)
	hist := append(r.sess.History(),
		llm.Message{Role: llm.RoleUser, Content: prompt},
		llm.Message{Role: llm.RoleAssistant, Content: "done: " + prompt},
	)
	r.sess.Restore(r.sess.Prefix(), hist)
	end()
}

func (r *rewindRig) write(t *testing.T, writes ...turnWrite) {
	t.Helper()
	for _, w := range writes {
		args, err := json.Marshal(map[string]string{"path": w.path, "content": w.content})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.app.Tools.Execute(context.Background(), "write_file", args)
		if err != nil || out.IsError {
			t.Fatalf("write_file(%s) = %+v, %v", w.path, out, err)
		}
	}
}

func (r *rewindRig) read(t *testing.T, name string) {
	t.Helper()
	out, err := r.app.Tools.Execute(t.Context(), "read_file", json.RawMessage(`{"path":"`+name+`"}`))
	if err != nil || out.IsError {
		t.Fatalf("read_file(%s) = %+v, %v", name, out, err)
	}
}

func (r *rewindRig) save(t *testing.T) {
	t.Helper()
	if err := r.active.save(context.Background(), r.app, r.sess); err != nil {
		t.Fatal(err)
	}
}

type rewindOutcome struct {
	out string
	err error
}

func startRewindCommand(rw *rewindUI, args string) <-chan rewindOutcome {
	done := make(chan rewindOutcome, 1)
	go func() {
		out, err := rw.command(context.Background(), args)
		done <- rewindOutcome{out, err}
	}()
	return done
}

func awaitRewind(t *testing.T, done <-chan rewindOutcome) (string, error) {
	t.Helper()
	select {
	case res := <-done:
		return res.out, res.err
	case <-time.After(30 * time.Second):
		t.Fatal("the rewind command did not return")
		return "", nil
	}
}

func TestRewindCommandWithoutATerminalListsTurnsAndRefusesArguments(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	longPrompt := strings.Repeat("abcdefghij", 8)

	_, u := savedConversation(t, []llm.Message{
		{Role: llm.RoleUser, Content: "first\nline two"}, {Role: llm.RoleAssistant, Content: "one"},
		{Role: llm.RoleUser, Content: "   "}, {Role: llm.RoleAssistant, Content: "two"},
		{Role: llm.RoleUser, Content: longPrompt}, {Role: llm.RoleAssistant, Content: "three"},
		{Role: llm.RoleUser, Content: "esc \x1b[31mred"}, {Role: llm.RoleAssistant, Content: "four"},
	})
	want := "turns in this session (changes made by bash or ! are not captured):" +
		"\n  #4  (0 files)  esc \\x1b[31mred" +
		"\n  #3  (0 files)  " + longPrompt[:71] + "…" +
		"\n  #2  (0 files)  (empty prompt)" +
		"\n  #1  (0 files)  first line two"
	out, err := u.command(ctx, "")
	if err != nil || out != want {
		t.Fatalf("/rewind without a terminal = %q, %v; want %q", out, err, want)
	}
	if _, err := u.command(ctx, "3"); err == nil || !strings.Contains(err.Error(), "/rewind requires an interactive terminal") {
		t.Fatalf("/rewind 3 without a terminal = %v", err)
	}
	// A prompter that cannot answer, such as headless print mode, says the same.
	u.prompter = ui.NewPrompter(ui.PrompterOptions{NonInteractive: true, Out: &bytes.Buffer{}, Styles: ui.NewStyles(true)})
	if out, err := u.command(ctx, ""); err != nil || out != want {
		t.Fatalf("/rewind with a non-interactive prompter = %q, %v", out, err)
	}
	if _, err := u.command(ctx, "1"); err == nil || !strings.Contains(err.Error(), "/rewind requires an interactive terminal") {
		t.Fatalf("/rewind 1 with a non-interactive prompter = %v", err)
	}

	// A session with no turns has nothing to list, and no session at all either.
	_, empty := savedConversation(t, nil)
	if out, err := empty.command(ctx, ""); err != nil || out != "no turns to rewind in this session" {
		t.Fatalf("/rewind in an empty session = %q, %v", out, err)
	}
	if got := empty.turns(); got != nil {
		t.Errorf("turns of an empty session = %+v, want none", got)
	}
	var noSession rewindUI
	if out, err := noSession.command(ctx, ""); err != nil || out != "no turns to rewind in this session" {
		t.Fatalf("/rewind without a session = %q, %v", out, err)
	}
}

func TestRewindCommandRefusesUnknownTurnsAndTreatsCancelAsCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, u := savedConversation(t, threeTurns())
	original := len(r.session.History())
	var rewound []string
	u.onConversationRewound = func(prompt string, _ []llm.Image) { rewound = append(rewound, prompt) }

	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	for _, arg := range []string{"abc", "0"} {
		if out, err := u.command(ctx, arg); err == nil || out != "" || !strings.Contains(err.Error(), `invalid turn "`+arg+`" (usage: /rewind [turn])`) {
			t.Errorf("/rewind %s = %q, %v", arg, out, err)
		}
	}
	if out, err := u.command(ctx, "7"); err == nil || out != "" || !strings.Contains(err.Error(), "turn 7 not found in this session") {
		t.Errorf("/rewind 7 = %q, %v", out, err)
	}

	for _, key := range []string{"\x1b", "\x03"} {
		feed = newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.press(t, key)
		if out, err := awaitRewind(t, done); err != nil || out != "cancelled" {
			t.Errorf("picker with %q = %q, %v; want cancelled", key, out, err)
		}
	}
	for _, key := range []string{"\x1b", "\x03", "4"} {
		feed = newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.press(t, "\r")
		feed.see(t, "What do you want to rewind?")
		feed.press(t, key)
		if out, err := awaitRewind(t, done); err != nil || out != "cancelled" {
			t.Errorf("mode dialog with %q = %q, %v; want cancelled", key, out, err)
		}
	}
	for _, key := range []string{"n", "\x1b", "\x03"} {
		feed = newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.press(t, "\r")
		feed.see(t, "What do you want to rewind?")
		feed.press(t, "1")
		feed.see(t, "Do you want to proceed with this rewind?")
		feed.press(t, key)
		if out, err := awaitRewind(t, done); err != nil || out != "cancelled" {
			t.Errorf("confirm dialog with %q = %q, %v; want cancelled", key, out, err)
		}
	}
	if len(r.session.History()) != original || len(rewound) != 0 {
		t.Errorf("a cancelled rewind changed the conversation: %d messages, prompts %q", len(r.session.History()), rewound)
	}
}

func TestLeaveRewindTellsCancelFromFailure(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	for _, tc := range []struct {
		name    string
		err     error
		want    string
		wantErr error
	}{
		{"no error", nil, "cancelled", nil},
		{"interrupted", ui.ErrInputInterrupted, "cancelled", nil},
		{"context canceled", context.Canceled, "cancelled", nil},
		{"wrapped interrupted", errors.Join(ui.ErrInputInterrupted, boom), "cancelled", nil},
		{"a real failure", boom, "", boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := leaveRewind(tc.err)
			if out != tc.want || !errors.Is(err, tc.wantErr) {
				t.Errorf("leaveRewind(%v) = %q, %v; want %q, %v", tc.err, out, err, tc.want, tc.wantErr)
			}
		})
	}
}

// newCompactedRewindRig runs three turns that wrote a.txt and b.txt, then
// leaves the conversation as a compaction leaves it: a summary and turn 3.
func newCompactedRewindRig(t *testing.T) *rewindRig {
	t.Helper()
	r := newRewindRig(t)
	r.runTurn(t, "first", turnWrite{"a.txt", "one\n"})
	r.runTurn(t, "second", turnWrite{"b.txt", "two\n"})
	r.runTurn(t, "later")
	r.sess.Restore(r.sess.Prefix(), []llm.Message{
		{Role: llm.RoleUser, Content: sessionCompactionPrefix + "\nwe wrote a and b"},
		{Role: llm.RoleAssistant, Content: "Checkpoint loaded."},
		{Role: llm.RoleUser, Content: "later"},
		{Role: llm.RoleAssistant, Content: "done: later"},
	})
	r.save(t)
	return r
}

func TestRewindOfACompactedTurnRestoresOnlyWhatTheCheckpointHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("conversation only says the turn was compacted", func(t *testing.T) {
		r := newCompactedRewindRig(t)
		u := r.ui()
		plain, err := u.command(ctx, "")
		if err != nil || !strings.Contains(plain, "#1  (1 file)  (compacted turn)") || !strings.Contains(plain, "#3  (0 files)  later") {
			t.Fatalf("plain /rewind list = %q, %v", plain, err)
		}
		feed := newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.see(t, "(compacted turn)")
		feed.press(t, "\x1b[B\x1b[B\r")
		feed.see(t, "What do you want to rewind?")
		feed.press(t, "3")
		out, err := awaitRewind(t, done)
		if err != nil || out != "turn 1 was already compacted; only its file checkpoint remains" {
			t.Fatalf("/rewind conversation-only on turn 1 = %q, %v", out, err)
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			if _, err := os.Stat(filepath.Join(r.repo, name)); err != nil {
				t.Errorf("%s was touched: %v", name, err)
			}
		}
		if len(r.sess.History()) != 4 {
			t.Errorf("conversation has %d messages, want 4", len(r.sess.History()))
		}
		if got := r.app.Checkpoints.TurnFileCount(r.active.currentID(), 1); got != 1 {
			t.Errorf("checkpoints of compacted turn 1 = %d files, want 1", got)
		}
	})

	t.Run("both on a compacted turn restores its files and keeps the conversation", func(t *testing.T) {
		r := newCompactedRewindRig(t)
		u := r.ui()
		var rewound []string
		u.onConversationRewound = func(prompt string, _ []llm.Image) { rewound = append(rewound, prompt) }
		feed := newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.press(t, "\x1b[B\x1b[B\r")
		feed.see(t, "What do you want to rewind?")
		feed.press(t, "1")
		feed.see(t, "Restore workspace files to before this turn?")
		feed.press(t, "y")
		out, err := awaitRewind(t, done)
		if err != nil || !strings.HasPrefix(out, "✓ rewound to before turn 1 (deleted 2 files)") || strings.Contains(out, "rewound conversation") {
			t.Fatalf("/rewind both on compacted turn 1 = %q, %v", out, err)
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			if _, err := os.Lstat(filepath.Join(r.repo, name)); !os.IsNotExist(err) {
				t.Errorf("%s was not removed: %v", name, err)
			}
		}
		if len(r.sess.History()) != 4 || len(rewound) != 0 {
			t.Errorf("the conversation changed: %d messages, handed back %q", len(r.sess.History()), rewound)
		}
	})
}

func TestRewindCodeOnlyWithoutChangesAndWithOnlyUnrestorableFiles(t *testing.T) {
	t.Parallel()

	t.Run("no file changes captured", func(t *testing.T) {
		r, u := savedConversation(t, threeTurns())
		before := len(r.session.History())
		feed := newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.press(t, "\r")
		feed.see(t, "What do you want to rewind?")
		feed.press(t, "2")
		out, err := awaitRewind(t, done)
		if err != nil || out != "no file changes captured from turn 3 onward (changes made by bash or ! are not captured)" {
			t.Fatalf("/rewind code-only = %q, %v", out, err)
		}
		if len(r.session.History()) != before {
			t.Errorf("the conversation has %d messages, want %d", len(r.session.History()), before)
		}
	})

	t.Run("files changed outside kode", func(t *testing.T) {
		r := newRewindRig(t)
		r.runTurn(t, "edit", turnWrite{"notes.txt", "from kode\n"})
		notesPath := filepath.Join(r.repo, "notes.txt")
		if err := os.WriteFile(notesPath, []byte("from outside\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		u := r.ui()
		feed := newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.press(t, "\r")
		feed.see(t, "What do you want to rewind?")
		feed.press(t, "2")
		out, err := awaitRewind(t, done)
		want := "cannot restore files from turn 1 onward:\n  [warn] notes.txt: not restorable (modified outside kode's file tools)"
		if err != nil || out != want {
			t.Fatalf("/rewind code-only on an outside edit = %q, %v; want %q", out, err, want)
		}
		if got, _ := os.ReadFile(notesPath); string(got) != "from outside\n" {
			t.Errorf("notes.txt changed to %q", string(got))
		}
		if len(r.sess.History()) != 2 {
			t.Errorf("conversation has %d messages, want 2", len(r.sess.History()))
		}
	})
}

func TestRewindBothRestoresRestorableFilesAndReportsSkippedOnes(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	badKey := filepath.Join(r.app.Workspace.WorktreeRoot, "bad.txt")
	r.app.ReadTracker.Record(badKey, []byte("read\n"))
	planned := []ui.TodoItem{{ID: "1", Content: "planned", Status: ui.TodoInProgress}}
	if err := r.app.Todos.SetMainItems(planned); err != nil {
		t.Fatal(err)
	}
	r.runTurn(t, "work", turnWrite{"good.txt", "kept\n"}, turnWrite{"bad.txt", "from kode\n"})
	if err := r.app.Todos.SetMainItems([]ui.TodoItem{{ID: "2", Content: "changed later", Status: ui.TodoPending}}); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(r.repo, "bad.txt")
	if err := os.WriteFile(badPath, []byte("changed outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	shown := &bytes.Buffer{}
	scr := ui.NewScreen(shown, smallTTY{100, 30}, ui.NewStyles(true))
	r.app.activity = ui.NewActivity(ui.NewRenderer(scr, ui.NewStyles(true)), false, nil)
	u := r.ui()
	var rewound []string
	u.onConversationRewound = func(prompt string, _ []llm.Image) { rewound = append(rewound, prompt) }
	feed := newKeyFeed(t)
	u.prompter = feed.prompter()
	done := startRewindCommand(u, "")
	feed.see(t, "Rewind to before a turn")
	feed.press(t, "\r")
	feed.see(t, "What do you want to rewind?")
	feed.press(t, "1")
	feed.see(t, "bad.txt")
	feed.see(t, "1 file cannot be restored")
	feed.see(t, "Do you want to proceed with this rewind?")
	feed.press(t, "y")
	out, err := awaitRewind(t, done)
	want := "✓ rewound to before turn 1 (deleted 1 file, rewound conversation, skipped 1 not restorable)" +
		"\n  [warn] bad.txt: not restorable (modified outside kode's file tools)"
	if err != nil || out != want {
		t.Fatalf("/rewind both = %q, %v; want %q", out, err, want)
	}
	if _, err := os.Lstat(filepath.Join(r.repo, "good.txt")); !os.IsNotExist(err) {
		t.Errorf("good.txt was not removed: %v", err)
	}
	if got, _ := os.ReadFile(badPath); string(got) != "changed outside\n" {
		t.Errorf("bad.txt changed to %q", string(got))
	}
	if len(r.sess.History()) != 0 || !slices.Equal(rewound, []string{"work"}) {
		t.Errorf("conversation has %d messages, handed back %q", len(r.sess.History()), rewound)
	}
	if got := r.app.Todos.MainItems(); !slices.Equal(got, planned) {
		t.Errorf("todos after the rewind = %+v, want %+v", got, planned)
	}
	if got := scr.Todos(); !slices.Equal(got, planned) {
		t.Errorf("checklist on the screen = %+v, want %+v", got, planned)
	}
	edit, err := r.app.Tools.Execute(t.Context(), "edit_file", json.RawMessage(`{"path":"bad.txt","old_text":"changed","new_text":"edited"}`))
	if err != nil || !edit.IsError {
		t.Errorf("edit_file of the skipped file = %+v, %v, though the model does not know what is in it now", edit, err)
	}
}

func TestRewindReportsABrokenCheckpointStoreAndACancelledRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("broken checkpoint store", func(t *testing.T) {
		r, u := savedConversation(t, threeTurns())
		before := len(r.session.History())
		dir := r.app.Checkpoints.Dir()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		feed := newKeyFeed(t)
		u.prompter = feed.prompter()
		done := startRewindCommand(u, "")
		feed.see(t, "Rewind to before a turn")
		feed.press(t, "\r")
		out, err := awaitRewind(t, done)
		if err == nil || out != "" || !strings.Contains(err.Error(), "checkpoints path is not a regular directory") {
			t.Fatalf("/rewind with a broken checkpoint store = %q, %v", out, err)
		}
		if len(r.session.History()) != before {
			t.Errorf("the conversation has %d messages, want %d", len(r.session.History()), before)
		}
	})

	t.Run("cancelled while restoring files", func(t *testing.T) {
		r := newRewindRig(t)
		r.runTurn(t, "work", turnWrite{"notes.txt", "from kode\n"})
		plan, err := r.app.Tools.PlanRestore(r.active.currentID(), 1)
		if err != nil || plan.RestorableCount() != 1 {
			t.Fatalf("PlanRestore = %+v, %v", plan, err)
		}
		u := r.ui()
		selected := u.turns()[0]
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		out, err := u.applyRewind(canceled, selected, ui.RewindCodeOnly, plan)
		if out != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("applyRewind with a cancelled context = %q, %v; want context.Canceled", out, err)
		}
		if got, _ := os.ReadFile(filepath.Join(r.repo, "notes.txt")); string(got) != "from kode\n" {
			t.Errorf("notes.txt changed to %q", string(got))
		}
		if got := r.app.Checkpoints.TurnFileCount(r.active.currentID(), 1); got != 1 {
			t.Errorf("checkpoints of turn 1 = %d files, want 1", got)
		}
	})
}

// Its history begins with the summary then, so the numbers of the turns after it
// have to come from somewhere else, or they get the files of an earlier one.
func TestTurnsKeepTheirNumbersWhenACompactedSessionIsResumed(t *testing.T) {
	t.Parallel()
	r := newCompactedRewindRig(t)
	want, err := r.ui().command(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.active.save(t.Context(), r.app, r.sess); err != nil {
		t.Fatal(err)
	}
	stored, err := r.app.Sessions.Load(t.Context(), r.app.Workspace.CWD, r.active.currentID())
	if err != nil {
		t.Fatal(err)
	}
	r.active = newActiveSession()
	r.active.resumed(r.app, stored)
	if got, err := r.ui().command(t.Context(), ""); err != nil || got != want {
		t.Errorf("after the resume:\n%s (%v)\nbefore it:\n%s", got, err, want)
	}
}

// A conversation that went back alone leaves the files as the turns that are gone wrote them,
// and a rewind to before an earlier turn takes those back as well.
func TestFilesCanStillGoBackAfterOnlyTheConversationDid(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	if err := os.WriteFile(filepath.Join(r.repo, "a.txt"), []byte("of the user\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.read(t, "a.txt")
	r.runTurn(t, "first", turnWrite{"a.txt", "one\n"})
	r.runTurn(t, "second", turnWrite{"a.txt", "two\n"}, turnWrite{"b.txt", "new\n"})
	r.runTurn(t, "third", turnWrite{"b.txt", "newer\n"})
	id := r.active.currentID()
	rewind := func(turn int, mode ui.RewindMode) string {
		t.Helper()
		u := r.ui()
		turns := u.turns()
		plan, err := u.rewindPlan(id, turns[len(turns)-turn])
		if err != nil {
			t.Fatal(err)
		}
		out, err := u.applyRewind(t.Context(), turns[len(turns)-turn], mode, plan)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	rewind(2, ui.RewindConversationOnly)
	if got := r.ui().turns(); len(got) != 1 || got[0].changedFiles != 2 {
		t.Errorf("turns after it = %+v, want the first with both files", got)
	}
	r.read(t, "b.txt")
	r.runTurn(t, "another second", turnWrite{"b.txt", "once more\n"})
	rewind(2, ui.RewindCodeOnly)
	if got, err := os.ReadFile(filepath.Join(r.repo, "b.txt")); string(got) != "newer\n" {
		t.Errorf("before the new second turn b.txt had the work of the third, and now %q, %v", got, err)
	}
	if out := rewind(1, ui.RewindBoth); strings.Contains(out, "skipped") {
		t.Errorf("rewind to the start = %q", out)
	}
	if got, err := os.ReadFile(filepath.Join(r.repo, "a.txt")); string(got) != "of the user\n" {
		t.Errorf("a.txt = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(r.repo, "b.txt")); !os.IsNotExist(err) {
		t.Errorf("b.txt is still there: %v", err)
	}
}

// The model remembers what it did to a file. When that is taken back and the conversation stays,
// it hears so with the next message, and so it does of a file that could not go back.
func TestTheModelHearsWhichFilesARewindChanged(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	r.runTurn(t, "first", turnWrite{"a.txt", "one\n"}, turnWrite{"c.txt", "one\n"})
	r.runTurn(t, "second", turnWrite{"a.txt", "two\n"}, turnWrite{"b.txt", "new\n"}, turnWrite{"c.txt", "two\n"})
	rewind := func(mode ui.RewindMode) {
		t.Helper()
		u := r.ui()
		selected := u.turns()[0]
		plan, err := u.rewindPlan(r.active.currentID(), selected)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := u.applyRewind(t.Context(), selected, mode, plan); err != nil {
			t.Fatal(err)
		}
	}
	rewind(ui.RewindCodeOnly)
	news, files := r.app.Tools.FileNews(t.Context(), "go on")
	slices.Sort(files)
	if !slices.Equal(files, []string{"a.txt, changed line 1", "b.txt, deleted", "c.txt, changed line 1"}) || !strings.Contains(news, "/rewind") {
		t.Errorf("after the code went back alone the model hears %q", news)
	}

	r.read(t, "c.txt")
	r.runTurn(t, "third", turnWrite{"c.txt", "three\n"})
	if err := os.WriteFile(filepath.Join(r.repo, "c.txt"), []byte("of the user\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rewind(ui.RewindBoth)
	if news, files := r.app.Tools.FileNews(t.Context(), "go on"); !slices.Contains(files, "c.txt, changed line 1") {
		t.Errorf("of the file that could not go back the model hears %q", news)
	}
}

// A process that died in the middle of a turn leaves its message as the last one. That is a
// turn with a number of its own, which the next message goes on with.
func TestATurnThatWasCutOffKeepsItsNumber(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	r.runTurn(t, "first", turnWrite{"a.txt", "one\n"})
	r.active.beginTurn(r.app, r.sess, false)
	r.sess.Restore(r.sess.Prefix(), append(r.sess.History(), llm.Message{Role: llm.RoleUser, Content: "second"}))
	r.save(t)
	r.write(t, turnWrite{"a.txt", "two\n"})
	r.app.Tools.EndTurn()

	id := r.active.currentID()
	stored, err := r.app.Sessions.Load(t.Context(), r.app.Workspace.CWD, id)
	if err != nil {
		t.Fatal(err)
	}
	r.active = newActiveSession()
	r.active.resumed(r.app, stored)
	expect := func(when, want string) {
		t.Helper()
		if got, err := r.ui().command(t.Context(), ""); err != nil || !strings.HasSuffix(got, want) || strings.Count(got, "\n") != 2 {
			t.Errorf("%s:\n%s (%v)\nwant at the end%s", when, got, err, want)
		}
	}
	expect("after the restart", "\n  #2  (1 file)  second\n  #1  (1 file)  first")

	end := r.active.beginTurn(r.app, r.sess, false)
	r.write(t, turnWrite{"b.txt", "new\n"})
	hist := r.sess.History()
	hist[len(hist)-1].Content += "\n\ngo on"
	r.sess.Restore(r.sess.Prefix(), append(hist, llm.Message{Role: llm.RoleAssistant, Content: "done"}))
	end()
	expect("when it went on", "\n  #2  (2 files)  second go on\n  #1  (1 file)  first")
}

func TestRewindConversationNeedsASessionAndACompactedTurnKeepsItsOwn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("without a session or active session no conversation is rewound", func(t *testing.T) {
		r, _ := savedConversation(t, threeTurns())
		before := len(r.session.History())
		for _, rw := range []*rewindUI{{app: r.app}, {app: r.app, session: r.session}, {app: r.app, active: r.active}} {
			called := false
			rw.onConversationRewound = func(string, []llm.Image) { called = true }
			out, err := rw.applyRewind(ctx, rewindTurnEntry{turn: 1, hasConversation: true}, ui.RewindConversationOnly, tools.RestorePlan{})
			if err != nil || out != "✓ rewound to before turn 1" || called {
				t.Errorf("applyRewind(%+v) = %q, %v", rw, out, err)
			}
		}
		if len(r.session.History()) != before {
			t.Errorf("conversation has %d messages, want %d", len(r.session.History()), before)
		}
	})

	t.Run("a compacted turn discards checkpoints and keeps its messages", func(t *testing.T) {
		r := newRewindRig(t)
		r.runTurn(t, "work", turnWrite{"notes.txt", "from kode\n"})
		id := r.active.currentID()
		if got := r.app.Checkpoints.TurnFileCount(id, 1); got != 1 {
			t.Fatalf("checkpoints of turn 1 = %d files, want 1", got)
		}
		u := r.ui()
		out, err := u.applyRewind(ctx, rewindTurnEntry{turn: 1, hasConversation: false}, ui.RewindConversationOnly, tools.RestorePlan{})
		if err != nil || out != "✓ rewound to before turn 1" {
			t.Fatalf("applyRewind on a compacted turn = %q, %v", out, err)
		}
		if len(r.sess.History()) != 2 {
			t.Errorf("conversation has %d messages, want 2", len(r.sess.History()))
		}
		if _, err := os.Stat(filepath.Join(r.repo, "notes.txt")); err != nil {
			t.Errorf("notes.txt was touched: %v", err)
		}
		if got := r.app.Checkpoints.TurnCounts(id); len(got) != 0 {
			t.Errorf("checkpoints left = %v, want none", got)
		}
	})
}

func TestRewindRestoresTheTodoListFromTheKeptHistory(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	valid := `{"items":[{"id":"1","content":"from rewrite","status":"pending"}]}`
	fromRewrite := []ui.TodoItem{{ID: "1", Content: "from rewrite", Status: ui.TodoPending}}
	current := []ui.TodoItem{{ID: "cur", Content: "current", Status: ui.TodoInProgress}}

	cases := []struct {
		name string
		hist []llm.Message
		want []ui.TodoItem
	}{
		{
			name: "reads the todo_write in the kept prefix, skipping other calls, failures and bad arguments",
			hist: []llm.Message{
				{Role: llm.RoleUser, Content: "kept"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "ok", Name: "todo_write", Arguments: valid},
					{ID: "badjson", Name: "todo_write", Arguments: "not json"},
					{ID: "baditems", Name: "todo_write", Arguments: `{"items":[{"id":"","content":"","status":"bogus"}]}`},
					{ID: "err", Name: "todo_write", Arguments: valid},
					{ID: "other", Name: "bash", Arguments: `{}`},
				}},
				{Role: llm.RoleTool, ToolCallID: "err", Content: "failed", IsError: true},
				{Role: llm.RoleAssistant, Content: "one"},
				{Role: llm.RoleUser, Content: "rewound"},
				{Role: llm.RoleAssistant, Content: "two"},
			},
			want: fromRewrite,
		},
		{
			name: "keeps the current list when no todo_write ran",
			hist: []llm.Message{
				{Role: llm.RoleUser, Content: "kept"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "b", Name: "bash", Arguments: `{}`}}},
				{Role: llm.RoleAssistant, Content: "one"},
				{Role: llm.RoleUser, Content: "rewound"},
				{Role: llm.RoleAssistant, Content: "two"},
			},
			want: current,
		},
		{
			name: "clears the list when the truncated part changed it",
			hist: []llm.Message{
				{Role: llm.RoleUser, Content: "kept"},
				{Role: llm.RoleAssistant, Content: "one"},
				{Role: llm.RoleUser, Content: "rewound"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "t", Name: "todo_write", Arguments: valid}}},
			},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, u := savedConversation(t, tc.hist)
			if err := r.app.Todos.SetMainItems(current); err != nil {
				t.Fatal(err)
			}
			turns := u.turns()
			if len(turns) != 2 || turns[0].turn != 2 {
				t.Fatalf("turns = %+v, want turns 2 and 1", turns)
			}
			out, err := u.applyRewind(ctx, turns[0], ui.RewindConversationOnly, tools.RestorePlan{SessionID: r.active.currentID(), FromTurn: 2})
			if err != nil || !strings.Contains(out, "rewound conversation") {
				t.Fatalf("applyRewind = %q, %v", out, err)
			}
			if len(r.session.History()) != turns[0].historyKeep {
				t.Errorf("history has %d messages, want %d", len(r.session.History()), turns[0].historyKeep)
			}
			got := r.app.Todos.MainItems()
			if len(got) != len(tc.want) || (len(got) > 0 && !slices.Equal(got, tc.want)) {
				t.Errorf("todos after the rewind = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestActiveSessionRewindHelpersAreNilSafe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, _ := savedConversation(t, nil)

	var nilActive *activeSession
	if got := nilActive.currentTurnCount(); got != 0 {
		t.Errorf("nil currentTurnCount = %d, want 0", got)
	}
	if _, ok := nilActive.snapshotForTurn(1); ok {
		t.Error("nil snapshotForTurn reported a snapshot")
	}
	nilActive.rewindToBeforeTurn(2)
	end := nilActive.beginTurn(r.app, r.session, false)
	end()
	nilActive.saveAfterRewind(ctx, r.app, r.session)

	active := newActiveSession()
	active.rewindToBeforeTurn(0)
	if got := active.currentTurnCount(); got != 0 {
		t.Errorf("rewindToBeforeTurn(0) gave %d turns, want 0", got)
	}
	end = active.beginTurn(nil, r.session, false)
	end()
	end = active.beginTurn(r.app, nil, false)
	end()
	if got := active.currentTurnCount(); got != 0 {
		t.Errorf("a turn with no app or session counted %d turns, want 0", got)
	}

	// A real turn gets number 1 and its snapshot; rewind to before 0 leaves it,
	// rewind to before 1 removes the snapshot and the turn number.
	end = active.beginTurn(r.app, r.session, false)
	if got := active.currentTurnCount(); got != 1 {
		t.Fatalf("beginTurn counted %d turns, want 1", got)
	}
	if _, ok := active.snapshotForTurn(1); !ok {
		t.Error("beginTurn took no snapshot of turn 1")
	}
	active.rewindToBeforeTurn(0)
	if got := active.currentTurnCount(); got != 1 {
		t.Errorf("rewindToBeforeTurn(0) left %d turns, want 1", got)
	}
	if _, ok := active.snapshotForTurn(1); !ok {
		t.Error("rewindToBeforeTurn(0) dropped the snapshot of turn 1")
	}
	active.rewindToBeforeTurn(1)
	if got := active.currentTurnCount(); got != 0 {
		t.Errorf("rewindToBeforeTurn(1) left %d turns, want 0", got)
	}
	if _, ok := active.snapshotForTurn(1); ok {
		t.Error("rewindToBeforeTurn(1) kept the snapshot of turn 1")
	}
	end()
}

func TestSaveAfterRewindHandlesMissingPartsAndFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("missing store, app, session or active session changes nothing", func(t *testing.T) {
		r, _ := savedConversation(t, threeTurns())
		id := r.active.currentID()
		var nilActive *activeSession
		nilActive.saveAfterRewind(ctx, r.app, r.session)
		r.active.saveAfterRewind(ctx, nil, r.session)
		r.active.saveAfterRewind(ctx, r.app, nil)
		store := r.app.Sessions
		r.app.Sessions = nil
		r.session.TruncateHistory(0)
		r.active.saveAfterRewind(ctx, r.app, r.session)
		r.app.Sessions = store
		if got := storedSession(t, r, id); len(got.History) != len(threeTurns()) {
			t.Errorf("the stored session has %d messages, want %d", len(got.History), len(threeTurns()))
		}
		if _, saved := r.active.savedID(); !saved {
			t.Error("the revision was lost")
		}
	})

	t.Run("an unsaved session keeps its checkpoints", func(t *testing.T) {
		r := newRewindRig(t)
		r.runTurn(t, "work", turnWrite{"notes.txt", "from kode\n"})
		id := r.active.currentID()
		r.sess.TruncateHistory(0)
		shown := &bytes.Buffer{}
		r.app.activity = ui.NewActivity(ui.NewRenderer(shown, ui.NewStyles(true)), false, nil)
		r.active.saveAfterRewind(ctx, r.app, r.sess)
		if got := r.app.Checkpoints.TurnFileCount(id, 1); got != 1 {
			t.Errorf("checkpoints of the unsaved session = %d files, want 1", got)
		}
		if shown.Len() != 0 {
			t.Errorf("an unsaved session warned: %q", shown.String())
		}
	})

	t.Run("a session that cannot be deleted warns and keeps its revision", func(t *testing.T) {
		r, _ := savedConversation(t, threeTurns())
		r.session.TruncateHistory(0)
		shown := &bytes.Buffer{}
		r.app.activity = ui.NewActivity(ui.NewRenderer(shown, ui.NewStyles(true)), false, nil)
		if err := r.app.StateDB.Close(); err != nil {
			t.Fatal(err)
		}
		r.active.saveAfterRewind(ctx, r.app, r.session)
		if !strings.Contains(shown.String(), "session rewind not saved:") {
			t.Errorf("no warning shown, got %q", shown.String())
		}
		if _, saved := r.active.savedID(); !saved {
			t.Error("the revision was cleared though the session was not deleted")
		}
	})

	t.Run("checkpoints that cannot be removed are reported after the session is gone", func(t *testing.T) {
		r, _ := savedConversation(t, threeTurns())
		id := r.active.currentID()
		dir := r.app.Checkpoints.Dir()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.session.TruncateHistory(0)
		shown := &bytes.Buffer{}
		r.app.activity = ui.NewActivity(ui.NewRenderer(shown, ui.NewStyles(true)), false, nil)
		r.active.saveAfterRewind(ctx, r.app, r.session)
		if !strings.Contains(shown.String(), "checkpoints of the deleted session not removed:") {
			t.Errorf("no warning shown, got %q", shown.String())
		}
		if _, saved := r.active.savedID(); saved {
			t.Error("the revision was kept after the session was deleted")
		}
		if _, err := r.app.Sessions.Resume(ctx, r.app.Workspace.CWD, id, r.session.PrefixOptionsSnapshot()); !errors.Is(err, memory.ErrSessionNotFound) {
			t.Errorf("the deleted session is still stored: %v", err)
		}
	})
}

func TestRewindFormattersWarnAboutUnrestorableFiles(t *testing.T) {
	t.Parallel()
	plain := formatUnrestorableReport(4, []tools.RestoreFilePlan{
		{RelPath: "a.go", Reason: "checkpoint evicted (session size limit)"},
		{RelPath: "dir/b\nc.go"},
	})
	wantPlain := "cannot restore files from turn 4 onward:" +
		"\n  [warn] a.go: not restorable (checkpoint evicted (session size limit))" +
		"\n  [warn] dir/b⏎c.go: not restorable (modified outside kode's file tools)"
	if plain != wantPlain {
		t.Errorf("formatUnrestorableReport = %q, want %q", plain, wantPlain)
	}
	for _, tc := range []struct {
		name    string
		turn    int
		outcome tools.RestoreOutcome
		conv    bool
		want    string
	}{
		{
			name: "every part and a skipped file without a reason",
			turn: 3,
			outcome: tools.RestoreOutcome{
				Restored: []string{"a.go"},
				Deleted:  []string{"b.go", "c.go"},
				Skipped:  []tools.RestoreFilePlan{{RelPath: "bad\nfile.go"}},
			},
			conv: true,
			want: "✓ rewound to before turn 3 (restored 1 file, deleted 2 files, rewound conversation, skipped 1 not restorable)" +
				"\n  [warn] bad⏎file.go: not restorable (modified outside kode's file tools)",
		},
		{
			name:    "only a skip with its reason",
			turn:    1,
			outcome: tools.RestoreOutcome{Skipped: []tools.RestoreFilePlan{{RelPath: "x.go", Reason: "checkpoint evicted (session size limit)"}}},
			want: "✓ rewound to before turn 1 (skipped 1 not restorable)" +
				"\n  [warn] x.go: not restorable (checkpoint evicted (session size limit))",
		},
		{
			name: "nothing to report",
			turn: 2,
			want: "✓ rewound to before turn 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatRewindResult(tc.turn, tc.outcome, tc.conv); got != tc.want {
				t.Errorf("formatRewindResult = %q, want %q", got, tc.want)
			}
		})
	}
}

// Another kode has saved the session meanwhile, so this conversation goes on as a new
// one, with the files of its turns.
func TestRewindWorksAfterTheSessionWasForked(t *testing.T) {
	t.Parallel()
	r := newRewindRig(t)
	r.runTurn(t, "first", turnWrite{"notes.txt", "one\n"})
	r.save(t)
	old := r.active.currentID()
	if _, err := r.app.Sessions.Save(t.Context(), memory.SaveSessionInput{
		ID: old, Revision: r.active.revision, CWD: r.app.Workspace.CWD, WorktreeRoot: r.app.Workspace.WorktreeRoot, Prefix: r.sess.Prefix(),
		History: append(r.sess.History(), llm.Message{Role: llm.RoleUser, Content: "from the other kode"}, llm.Message{Role: llm.RoleAssistant, Content: "done there"}),
	}); err != nil {
		t.Fatal(err)
	}
	r.runTurn(t, "second", turnWrite{"other.txt", "two\n"})
	r.save(t)
	if r.active.currentID() == old {
		t.Fatal("the session was not forked")
	}
	turns := r.ui().turns()
	for i, prompt := range []string{"second", "first"} {
		at := slices.IndexFunc(turns, func(e rewindTurnEntry) bool { return e.prompt == prompt })
		if at < 0 || turns[at].changedFiles != 1 {
			t.Fatalf("%d: %q is listed as %+v", i, prompt, turns)
		}
		plan, err := r.app.Tools.PlanRestore(r.active.currentID(), turns[at].turn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.ui().applyRewind(t.Context(), turns[at], ui.RewindCodeOnly, plan); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"notes.txt", "other.txt"} {
		if _, err := os.Stat(filepath.Join(r.repo, name)); err == nil {
			t.Errorf("%s is still there", name)
		}
	}
	if counts := r.app.Checkpoints.TurnCounts(old); len(counts) == 0 {
		t.Error("the other kode has lost its files")
	}
}
