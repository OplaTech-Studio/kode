package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// savedConversation is an app in a session that holds hist and is saved.
func savedConversation(t *testing.T, hist []llm.Message) (*appSessionResumer, *rewindUI) {
	t.Helper()
	homeDir, repoDir := newTUITestRepo(t, "http://127.0.0.1:1", "")
	inst, err := newApp(cliOptions{CWD: repoDir, HomeDir: homeDir})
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
	sess.Restore(sess.Prefix(), hist)
	active := newActiveSession()
	if err := active.save(context.Background(), inst, sess); err != nil {
		t.Fatal(err)
	}
	return &appSessionResumer{app: inst, session: sess, active: active}, &rewindUI{app: inst, session: sess, active: active}
}

func threeTurns() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleUser, Content: "first"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "todo_write", Arguments: `{"items":[{"id":"1","content":"look","status":"in_progress"}]}`}}},
		{Role: llm.RoleTool, ToolCallID: "c1", Content: "ok"},
		{Role: llm.RoleAssistant, Content: "one"},
		{Role: llm.RoleUser, Content: "second\nrequest"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c2", Name: "bash", Arguments: `{"command":"ls && pwd"}`}}},
		{Role: llm.RoleTool, ToolCallID: "c2", Content: "a ```` b\n", IsError: true},
		{Role: llm.RoleAssistant, Content: "two"},
		{Role: llm.RoleUser, Content: "third", Images: []llm.Image{{MediaType: "image/png", Data: []byte{1, 2}}}},
		{Role: llm.RoleAssistant, Content: "three", ReasoningContent: "hm"},
	}
}

func storedSession(t *testing.T, r *appSessionResumer, id string) memory.StoredSession {
	t.Helper()
	res, err := r.app.Sessions.Resume(context.Background(), r.app.Workspace.CWD, id, r.session.PrefixOptionsSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	return res.Session
}

func TestForkLeavesTheOldSessionAsItIs(t *testing.T) {
	t.Parallel()
	hist := threeTurns()
	r, u := savedConversation(t, hist)
	ctx := context.Background()
	r.active.usageBase = memory.SessionUsage{InputTokens: 100}
	if _, err := r.rename(ctx, "my\nwork"); err != nil {
		t.Fatal(err)
	}
	var handedBack []string
	u.onConversationRewound = func(prompt string, _ []llm.Image) { handedBack = append(handedBack, prompt) }
	prefix, oldID := r.session.Prefix(), r.active.currentID()

	out, err := u.fork(ctx, "2")
	if err != nil || !strings.Contains(out, "before turn 2") || !strings.Contains(out, "/resume "+memory.ShortSessionID(oldID)) {
		t.Fatalf("/fork 2 = %q, %v", out, err)
	}
	newID := r.active.currentID()
	if newID == oldID || !reflect.DeepEqual(r.session.History(), hist[:4]) || !reflect.DeepEqual(r.session.Prefix(), prefix) {
		t.Errorf("the fork has id %s and %d messages, want a new id, the first turn and the same prefix", newID, len(r.session.History()))
	}
	if todos := r.app.Todos.MainItems(); len(todos) != 1 || todos[0].Status != ui.TodoInProgress {
		t.Errorf("todos of the fork = %+v", todos)
	}
	if !reflect.DeepEqual(handedBack, []string{"second\nrequest"}) {
		t.Errorf("prompts handed back = %q", handedBack)
	}
	if r.active.currentTurnCount() != 1 {
		t.Errorf("the fork counts %d turns, want 1", r.active.currentTurnCount())
	}
	old, forked := storedSession(t, r, oldID), storedSession(t, r, newID)
	if !reflect.DeepEqual(old.History, hist) || old.Summary.Title != "my work" || old.Summary.Usage.InputTokens != 100 {
		t.Errorf("the old session changed: %+v with %d messages", old.Summary, len(old.History))
	}
	if !reflect.DeepEqual(forked.History, hist[:4]) || forked.Summary.Title != "fork: my work" || forked.Summary.Usage.InputTokens != 0 {
		t.Errorf("the saved fork = %+v with %d messages", forked.Summary, len(forked.History))
	}
}

func TestForkFromHereAndFromTheStart(t *testing.T) {
	t.Parallel()
	hist := threeTurns()
	r, u := savedConversation(t, hist)
	ctx := context.Background()
	u.onConversationRewound = func(prompt string, _ []llm.Image) {
		if prompt != "first" {
			t.Errorf("handed back %q", prompt)
		}
	}

	// Without a terminal to pick a turn on, all of the conversation goes along.
	for range 2 {
		before := r.active.currentID()
		if out, err := u.fork(ctx, ""); err != nil || !strings.Contains(out, "from here") {
			t.Fatalf("/fork = %q, %v", out, err)
		}
		got := storedSession(t, r, r.active.currentID())
		if got.Summary.ID == before || len(got.History) != len(hist) || got.Summary.Title != "fork: first" {
			t.Errorf("the fork = %+v with %d messages", got.Summary, len(got.History))
		}
	}

	id := r.active.currentID()
	if _, err := u.fork(ctx, "7"); err == nil || r.active.currentID() != id {
		t.Errorf("forking from a turn that is not there: %v", err)
	}

	// Before the first turn nothing is left to save yet, but the name is kept.
	if _, err := u.fork(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if _, saved := r.active.savedID(); saved || len(r.session.History()) != 0 {
		t.Errorf("a fork without messages was saved")
	}
	r.session.Restore(r.session.Prefix(), hist[:4])
	if err := r.active.save(ctx, r.app, r.session); err != nil {
		t.Fatal(err)
	}
	if got := storedSession(t, r, r.active.currentID()).Summary.Title; got != "fork: first" {
		t.Errorf("name of the fork saved later = %q", got)
	}
}

// What the turns of a conversation changed can be taken back in its copy too, and in both.
func TestAForkCanPutTheFilesBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, before, want string }{
		{name: "from here", want: "one\n"},
		// The files stay as they are, so what the turns that stay behind changed belongs to the first.
		{name: "before a turn", before: "2", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRewindRig(t)
			r.runTurn(t, "first", turnWrite{"a.txt", "one\n"})
			r.runTurn(t, "second", turnWrite{"a.txt", "two\n"})
			u, old := r.ui(), r.active.currentID()
			if _, err := u.fork(t.Context(), tc.before); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{r.active.currentID(), old} {
				turns := u.turns()
				plan, err := u.rewindPlan(id, turns[0])
				if err != nil {
					t.Fatal(err)
				}
				if len(plan.Files) != 1 || plan.RestorableCount() != 1 {
					t.Errorf("rewind of %s to before turn %d = %+v, want a.txt", id, turns[0].turn, plan.Files)
				}
			}
			turns := u.turns()
			plan, err := u.rewindPlan(r.active.currentID(), turns[0])
			if err != nil {
				t.Fatal(err)
			}
			if _, err := u.applyRewind(t.Context(), turns[0], ui.RewindBoth, plan); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(filepath.Join(r.repo, "a.txt")); string(got) != tc.want {
				t.Errorf("a.txt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestForkOfASessionThatCannotBeSavedIsRefused(t *testing.T) {
	t.Parallel()
	r, u := savedConversation(t, threeTurns())
	r.app.Sessions = nil
	id := r.active.currentID()
	if out, err := u.fork(context.Background(), "2"); err == nil {
		t.Errorf("/fork 2 = %q, want an error", out)
	}
	if r.active.currentID() != id || len(r.session.History()) != len(threeTurns()) {
		t.Error("the refused fork changed the conversation")
	}
}

func TestRemoveSessionTakesItsCheckpointsAlong(t *testing.T) {
	t.Parallel()
	r, u := savedConversation(t, threeTurns())
	ctx := context.Background()
	oldID := r.active.currentID()
	if err := r.Remove(ctx, oldID); err == nil {
		t.Error("the session in use was deleted")
	}
	if _, err := u.fork(ctx, "2"); err != nil {
		t.Fatal(err)
	}
	snapshots := filepath.Join(r.app.Checkpoints.Dir(), oldID, "1")
	if err := os.MkdirAll(snapshots, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(ctx, oldID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Dir(snapshots)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkpoints remain: %v", err)
	}
	if list, err := r.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("sessions to resume = %+v, %v; want none but the open one, which is not listed", list, err)
	}
	if left, err := r.app.Sessions.ListByCWD(ctx, r.app.Workspace.CWD, 5); err != nil || len(left) != 1 || left[0].ID != r.active.currentID() {
		t.Errorf("sessions left = %+v, %v", left, err)
	}
	if found, err := r.Search(ctx, "second"); err != nil || len(found) != 0 {
		t.Errorf("the deleted session is found: %+v, %v", found, err)
	}
}

func TestNameGivenBeforeTheFirstTurn(t *testing.T) {
	t.Parallel()
	r, _ := savedConversation(t, nil)
	ctx := context.Background()
	if _, err := r.rename(ctx, "early"); err != nil {
		t.Fatal(err)
	}
	r.session.Restore(r.session.Prefix(), threeTurns())
	if err := r.active.save(ctx, r.app, r.session); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Find(ctx, "early"); err != nil || got.ID != r.active.currentID() {
		t.Errorf("Find(early) = %+v, %v", got, err)
	}
	r.active.reset()
	if err := r.active.save(ctx, r.app, r.session); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Find(ctx, "latest"); err != nil || got.Title != "first" {
		t.Errorf("the session after /clear is called %q, %v", got.Title, err)
	}
}

// A second process that saved the same session keeps it; this conversation
// goes on under a new id and the same name.
func TestNameOfAResumedSessionStaysWithTheConversation(t *testing.T) {
	t.Parallel()
	r, _ := savedConversation(t, threeTurns())
	ctx := context.Background()
	if _, err := r.rename(ctx, "shared"); err != nil {
		t.Fatal(err)
	}
	id := r.active.currentID()
	r.active.reset()
	if _, err := r.Resume(ctx, "shared"); err != nil {
		t.Fatal(err)
	}
	other := newActiveSession()
	other.resumed(r.app, storedSession(t, r, id))
	if err := other.save(ctx, r.app, r.session); err != nil {
		t.Fatal(err)
	}
	if err := r.active.save(ctx, r.app, r.session); err != nil {
		t.Fatal(err)
	}
	if now := r.active.currentID(); now == id || storedSession(t, r, now).Summary.Name != "shared" {
		t.Errorf("session %s became %s with the name %q", id, now, storedSession(t, r, now).Summary.Name)
	}
}

func TestForkDoesNotRecordACompactionAgain(t *testing.T) {
	t.Parallel()
	r, u := savedConversation(t, append(compacted("we fixed the bug"), threeTurns()...))
	if _, err := u.fork(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	db, err := r.app.StateDB.DB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT count(*) FROM mem_episodes;`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the compaction was recorded %d times, %v", n, err)
	}
}

func compacted(summary string) []llm.Message {
	return []llm.Message{{Role: llm.RoleUser, Content: "[Session Compaction Checkpoint]\nx\n<checkpoint>\n" + summary + "\n</checkpoint>\nrest"}}
}

func TestExportedJSONReadsBackAsTheConversation(t *testing.T) {
	t.Parallel()
	r, _ := savedConversation(t, threeTurns())
	ctx := context.Background()
	out, err := r.export(ctx, "talk.JSON")
	if err != nil || !strings.Contains(out, "wrote 10 messages to talk.JSON") {
		t.Fatalf("/export = %q, %v", out, err)
	}
	path := filepath.Join(r.app.Workspace.CWD, "talk.JSON")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got exportedSession
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Messages, threeTurns()) {
		t.Errorf("messages read back = %+v", got.Messages)
	}
	if got.Format != "kode-session" || got.Version != 1 || got.ID != r.active.currentID() || got.Title != "first" || got.ExportedAt.IsZero() {
		t.Errorf("header = %+v", got)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", st.Mode(), err)
	}
	if _, err := r.export(ctx, path); err == nil || !strings.Contains(err.Error(), "exists already") {
		t.Errorf("a second export = %v", err)
	}
	if again, _ := os.ReadFile(path); string(again) != string(raw) {
		t.Error("the second export changed the file")
	}
}

func TestExportedMarkdown(t *testing.T) {
	t.Parallel()
	r, _ := savedConversation(t, append(compacted("we fixed the bug"), threeTurns()...))
	ctx := context.Background()
	if out, err := r.export(ctx, ""); err != nil || !strings.Contains(out, "kode-session-"+memory.ShortSessionID(r.active.currentID())+".md") {
		t.Fatalf("/export = %q, %v", out, err)
	}
	files, err := filepath.Glob(filepath.Join(r.app.Workspace.CWD, "kode-session-*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %q, %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	at := 0
	for _, want := range []string{
		"# first\n",
		"## Summary of the conversation so far\n\nwe fixed the bug\n",
		"## User\n\nfirst\n",
		"## User\n\nsecond\nrequest\n",
		"## Assistant\n\n**bash**\n\n```json\n{\"command\":\"ls && pwd\"}\n```\n",
		"**bash error**\n\n`````\na ```` b\n`````\n",
		"## Assistant\n\ntwo\n",
	} {
		i := strings.Index(string(raw[at:]), want)
		if i < 0 {
			t.Fatalf("missing %q after byte %d in:\n%s", want, at, raw)
		}
		at += i
	}
}

func TestExportLeavesSecretsOut(t *testing.T) {
	t.Parallel()
	const token = "ghp_" + "0123456789abcdefghijABCDEFGHIJ012345"
	const key = "held-by-kode-itself"
	args, err := json.Marshal(map[string]string{"command": `curl -H "Authorization: Bearer ` + token + `" x`, "note": key})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := savedConversation(t, []llm.Message{
		{Role: llm.RoleUser, Content: "use " + token + " and " + key},
		{Role: llm.RoleAssistant, Content: "ok " + key, ReasoningContent: token, ToolCalls: []llm.ToolCall{{ID: "1", Name: "bash", Arguments: string(args)}},
			State: &llm.ProviderState{Protocol: "p", Model: "m", Data: []byte(`"opaque"`)}},
		{Role: llm.RoleTool, ToolCallID: "1", Content: "TOKEN=" + token + " " + key},
	})
	r.app.Config.Providers = map[string]config.ProviderConfig{"p": {APIKey: config.NewSecret(key)}}
	for _, name := range []string{"out.md", "out.json"} {
		if _, err := r.export(context.Background(), name); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(r.app.Workspace.CWD, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), token) || strings.Contains(string(raw), key) {
			t.Errorf("%s holds a secret", name)
		}
		if strings.Contains(string(raw), "provider_state") || strings.Contains(string(raw), "opaque") {
			t.Errorf("%s holds what only the provider can read", name)
		}
		if !strings.Contains(string(raw), "curl -H") {
			t.Errorf("%s lost the command", name)
		}
	}
	if hist := r.session.History(); !strings.Contains(hist[0].Content, token) || hist[1].State == nil || hist[1].ToolCalls[0].Arguments != string(args) {
		t.Error("exporting changed the conversation")
	}
}

// A name is refused before the session is saved too, when nothing is stored yet
// that would refuse it.
func TestRefusedNameBeforeTheFirstTurnIsNotKept(t *testing.T) {
	t.Parallel()
	r, _ := savedConversation(t, nil)
	ctx := context.Background()
	if _, err := r.rename(ctx, "kept"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"1", " Latest ", "delete x"} {
		if _, err := r.rename(ctx, name); err == nil {
			t.Errorf("/rename %q was accepted", name)
		}
	}
	r.session.Restore(r.session.Prefix(), threeTurns())
	if err := r.active.save(ctx, r.app, r.session); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Find(ctx, "kept"); err != nil || got.ID != r.active.currentID() {
		t.Errorf("Find(kept) = %+v, %v", got, err)
	}
}

// talkTo types lines into a kode of its own, leaves it, and returns what it printed.
func talkTo(t *testing.T, repoDir, homeDir, lines string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runApp(t.Context(), cliOptions{CWD: repoDir, HomeDir: homeDir}, strings.NewReader(lines+"/quit\n"), &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("a session with %q: %v", lines, err)
	}
	return out.String()
}

// Two sessions of one name can only be told apart in the list of /resume, which whoever
// gives the name has to know.
func TestANameThatAnotherSessionHasIsToldSo(t *testing.T) {
	t.Parallel()
	r, _ := savedConversation(t, nil)
	repo, home := r.app.Workspace.CWD, r.app.Workspace.HomeDir
	const twins = "another one here has that name too"
	if first, second := talkTo(t, repo, home, "one\n/rename twin\n"), talkTo(t, repo, home, "two\n/rename twin\n"); strings.Contains(first, twins) || !strings.Contains(second, twins) {
		t.Errorf("the first name says\n%q\nthe second\n%q", first, second)
	}
}

func TestAnswersForCopy(t *testing.T) {
	t.Parallel()
	const key = "held-by-kode-itself"
	r, _ := savedConversation(t, append(threeTurns(),
		llm.Message{Role: llm.RoleUser, Content: "fourth"},
		llm.Message{Role: llm.RoleAssistant, Content: "I look first.", ToolCalls: []llm.ToolCall{{ID: "c4", Name: "bash", Arguments: `{}`}}},
		llm.Message{Role: llm.RoleTool, ToolCallID: "c4", Content: "ok"},
		llm.Message{Role: llm.RoleAssistant, Content: "\nthe key is " + key + "\n"}))
	r.app.Config.Providers = map[string]config.ProviderConfig{"p": {APIKey: config.NewSecret(key)}}
	var got []string
	for _, a := range r.answers() {
		got = append(got, a.Text)
		if a.Redacted != (len(got) == 1) {
			t.Errorf("%q says redacted: %v", a.Text, a.Redacted)
		}
	}
	if want := []string{"the key is " + redactedToken, "three", "two", "one"}; !slices.Equal(got, want) {
		t.Errorf("answers %q, want %q", got, want)
	}
	stopped, _ := savedConversation(t, []llm.Message{{Role: llm.RoleUser, Content: "go"},
		{Role: llm.RoleAssistant, Content: "I look first.", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "bash", Arguments: `{}`}}}, {Role: llm.RoleTool, ToolCallID: "c1", Content: "ok"}})
	if got := stopped.answers(); len(got) != 1 || got[0].Text != "I look first." {
		t.Errorf("of a turn that never ended: %+v", got)
	}
}
