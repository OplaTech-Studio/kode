package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// summaryWriter answers every request with a summary.
type summaryWriter struct{ llm.Client }

func (summaryWriter) StreamChat(context.Context, llm.ChatRequest, func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "## Goal\n- what was asked"}, FinishReason: "stop"}, nil
}

func (w summaryWriter) Compact() (llm.Client, config.ModelSpec, error) {
	return w, config.ModelSpec{Model: "m", ContextWindow: 100_000}, nil
}

func (summaryWriter) RecordUsage(config.ModelSpec, llm.TokenUsage) { /* nothing asks what it cost */ }

// compactedTwice is a saved conversation of six turns with a summary after the
// third and one after the sixth. It returns the messages that were said.
func compactedTwice(t *testing.T) (*appSessionResumer, *rewindUI, []llm.Message) {
	t.Helper()
	r, u := savedConversation(t, threeTurns())
	r.app.sessionID = r.active.currentID
	all := threeTurns()
	for _, more := range [][]llm.Message{nil, {
		{Role: llm.RoleUser, Content: "fourth: password=hunter2hunter2\nand more"},
		{Role: llm.RoleAssistant, Content: "set API_TOKEN=hunter3hunter3"},
	}} {
		r.session.Restore(r.session.Prefix(), append(r.session.History(), more...))
		all = append(all, more...)
		if _, err := r.session.Compact(t.Context(), summaryWriter{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.active.save(t.Context(), r.app, r.session); err != nil {
		t.Fatal(err)
	}
	return r, u, all
}

func exported(t *testing.T, r *appSessionResumer, name string) (said, raw string, msgs []llm.Message) {
	t.Helper()
	said, err := r.export(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(r.app.Workspace.CWD, name))
	if err != nil {
		t.Fatal(err)
	}
	var got exportedSession
	if strings.HasSuffix(name, ".json") {
		if err := json.Unmarshal(text, &got); err != nil {
			t.Fatal(err)
		}
	}
	return said, string(text), got.Messages
}

func TestAnExportHasWhatWasCompacted(t *testing.T) {
	t.Parallel()
	r, _, all := compactedTwice(t)
	if n := len(r.session.History()); n != 2 {
		t.Fatalf("%d messages in the conversation, want the checkpoint", n)
	}
	r.session.Restore(r.session.Prefix(), storedSession(t, r, r.active.currentID()).History) // as another process has it

	out, _, msgs := exported(t, r, "all.json")
	if strings.Contains(out, "missing") {
		t.Errorf("/export says %q", out)
	}
	isSummary := func(m llm.Message) bool {
		return strings.HasPrefix(m.Content, sessionCompactionPrefix) || strings.HasPrefix(m.Content, "Checkpoint loaded")
	}
	talk := slices.DeleteFunc(slices.Clone(msgs), isSummary)
	if len(msgs) != len(all)+4 || len(talk) != len(all) {
		t.Fatalf("%d messages, %d of them no summary, want %d and %d", len(msgs), len(talk), len(all)+4, len(all))
	}
	all[8].Images, all[8].Content = nil, "third"+agent.AgedImagesNote
	all[10].Content, all[11].Content = "fourth: password=[redacted]\nand more", "set API_TOKEN=[redacted]"
	for i := range all {
		if !reflect.DeepEqual(talk[i], all[i]) {
			t.Errorf("message %d = %+v, want %+v", i, talk[i], all[i])
		}
	}

	_, markdown, _ := exported(t, r, "all.md")
	at := 0
	for _, want := range []string{"\n\nfirst\n", "second\nrequest", "Summary of the conversation so far", "fourth", "Summary of the conversation so far"} {
		i := strings.Index(markdown[at:], want)
		if i < 0 {
			t.Fatalf("missing %q after byte %d in:\n%s", want, at, markdown)
		}
		at += i + len(want)
	}
}

// Another process has only what is stored: the next compaction there goes on from
// the checkpoint.
func TestAResumedSessionKeepsTheFirstRequestAndTheTaskList(t *testing.T) {
	t.Parallel()
	r, u, _ := compactedTwice(t)
	id := r.active.currentID()
	r.active.reset()
	if err := r.session.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	r.app.Todos.Clear()
	if _, err := r.Resume(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if list, err := r.app.Sessions.ListByCWD(t.Context(), r.app.Workspace.CWD, 1); err != nil || len(list) != 1 || list[0].Title != "first" {
		t.Errorf("the list of sessions has %+v, %v", list, err)
	}
	// Who judges in auto mode knows them too.
	if said := r.app.Authorizer.Said(); !strings.Contains(said, "first\n") || !strings.Contains(said, "second\nrequest") || strings.Contains(said, "what was asked") {
		t.Errorf("the judge is told that the user said %q", said)
	}
	r.session.Restore(r.session.Prefix(), append(r.session.History(), llm.Message{Role: llm.RoleUser, Content: "fifth"}, llm.Message{Role: llm.RoleAssistant, Content: "five"}))
	if _, err := r.session.Compact(t.Context(), summaryWriter{}, ""); err != nil {
		t.Fatal(err)
	}
	checkpoint := r.session.History()[0].Content
	for _, want := range []string{"\nfirst\n", "\nsecond\nrequest\n", "\nfourth: ", "\nfifth\n", `{"id":"1","content":"look","status":"in_progress"}`} {
		if strings.Count(checkpoint, want) != 1 {
			t.Errorf("%q is %d times in the checkpoint:\n%s", want, strings.Count(checkpoint, want), checkpoint)
		}
	}
	if turns := u.turns(); len(turns) != 0 {
		t.Errorf("a request in the checkpoint counts as a turn: %+v", turns)
	}
}

func TestTheModelCanReadWhatWasCompacted(t *testing.T) {
	t.Parallel()
	r, _, _ := compactedTwice(t)
	file := agent.ReplacedIn(r.session.History())
	args, _ := json.Marshal(map[string]string{"path": file})
	out, err := r.app.Tools.Execute(t.Context(), "read_file", args)
	if err != nil || out.IsError || !strings.Contains(out.Content, "\tfourth: password=[redacted]") {
		t.Errorf("read_file(%q) = %+v, %v", file, out, err)
	}
	if strings.Contains(out.Content, "hunter") {
		t.Errorf("a secret is in the file: %s", out.Content)
	}
}

// The steps of a turn that was compacted while it ran are in the export once.
func TestAnExportOfATurnThatWasCompactedWhileItRan(t *testing.T) {
	t.Parallel()
	r, _ := savedConversation(t, nil)
	r.app.sessionID = r.active.currentID
	hist := []llm.Message{{Role: llm.RoleUser, Content: "write the files"}}
	for _, id := range []string{"a", "b", "c", "d"} {
		hist = append(hist, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: "write_file", Arguments: `{"content":"` + strings.Repeat("x := 1; ", 500) + `"}`}}},
			llm.Message{Role: llm.RoleTool, ToolCallID: id, Content: "wrote it"})
	}
	hist = append(hist, llm.Message{Role: llm.RoleUser, Content: "with tabs"})
	compacted, action, err := agent.NewBudgetTracker().MaybeMaintain(t.Context(), agent.PrefixSnapshot{}, hist, agent.EstimateMessagesTokens(hist),
		agent.Compaction{Provider: summaryWriter{}, Keeper: r.app.keeper(r.app.Tools, nil)})
	if err != nil || action.Kind != agent.BudgetActionCompacted {
		t.Fatalf("%+v, %v", action, err)
	}
	whole, lost := r.app.wholeConversation(compacted)
	if lost != nil || strings.Count(encodeConversation(whole), "write the files\n") != 1 || len(whole) != len(hist)+2 {
		t.Errorf("%d messages, %v", len(whole), lost)
	}
}

func TestADeletedSessionLeavesNoConversationBehind(t *testing.T) {
	t.Parallel()
	r, u, _ := compactedTwice(t)
	logs := func() []string {
		found, err := filepath.Glob(filepath.Join(r.app.Workspace.TmpDir, "conversation-*"))
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if len(logs()) != 2 {
		t.Fatalf("files of the conversation: %q", logs())
	}
	r.session.Restore(r.session.Prefix(), append(r.session.History(), llm.Message{Role: llm.RoleUser, Content: "on"}, llm.Message{Role: llm.RoleAssistant, Content: "ok"}))
	oldID := r.active.currentID()
	if _, err := u.fork(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(t.Context(), oldID); err != nil {
		t.Fatal(err)
	}
	if len(logs()) != 0 {
		t.Errorf("left of the deleted session: %q", logs())
	}
	if out, _, msgs := exported(t, r, "fork.json"); len(msgs) != 4 || !strings.Contains(out, "before the first summary in it is missing") {
		t.Errorf("the export of the fork has %d messages and says %q", len(msgs), out)
	}
}

func TestOldConversationsArePruned(t *testing.T) {
	t.Parallel()
	r, _, _ := compactedTwice(t)
	kept := agent.ReplacedIn(r.session.History())
	older := r.app.Checkpoints.SaveConversation("another-session", "x")
	overflow := filepath.Join(r.app.Workspace.TmpDir, "bash-1-x.log")
	if err := os.WriteFile(overflow, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, file := range []string{older, overflow} {
		if err := os.Chtimes(file, now, now.Add(-31*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.app.Checkpoints.PruneSessions(now); err != nil {
		t.Fatal(err)
	}
	for file, stays := range map[string]bool{kept: true, older: false, overflow: true} {
		if _, err := os.Stat(file); (err == nil) != stays {
			t.Errorf("%s: %v", filepath.Base(file), err)
		}
	}
}

func TestADamagedConversationFileIsNoConversation(t *testing.T) {
	t.Parallel()
	whole := encodeConversation(threeTurns())
	for _, text := range []string{"no json\n", whole[:len(whole)-20], `{"role":"user","lines":0}` + "\n\n"} {
		if msgs, err := decodeConversation(text); err == nil {
			t.Errorf("%.40q was read as %d messages", text, len(msgs))
		}
	}
}

// What a provider has in its cache is found by the bytes of the request.
func TestTheRequestOfCompactBeginsLikeTheTurnBeforeIt(t *testing.T) {
	t.Parallel()
	srv := newLoopServer(t, 0)
	send, out, end := openLoopSession(t, srv, "classic", nil)
	send("hello\r")
	waitForOutput(t, out, "answer 1")
	send("/compact the greeting\r")
	waitForOutput(t, out, "conversation compacted")
	end()
	var turn, summary map[string]json.RawMessage
	for i, into := range []*map[string]json.RawMessage{&turn, &summary} {
		if err := json.Unmarshal([]byte(srv.bodies[i]), into); err != nil {
			t.Fatal(err)
		}
	}
	var before, after []json.RawMessage
	if err := errors.Join(json.Unmarshal(turn["messages"], &before), json.Unmarshal(summary["messages"], &after)); err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+2 || !strings.Contains(string(after[len(after)-1]), "in detail: the greeting") {
		t.Fatalf("%d messages after %d", len(after), len(before))
	}
	turn["messages"], summary["messages"] = nil, nil
	if !reflect.DeepEqual(turn, summary) || !reflect.DeepEqual(after[:len(before)], before) {
		t.Errorf("the requests differ before the question:\n%s\n%s", srv.bodies[0], srv.bodies[1])
	}
}
