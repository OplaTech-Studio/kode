package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func (r *appSessionResumer) Search(ctx context.Context, words string) ([]memory.SessionMatch, error) {
	found, err := r.app.Sessions.Search(ctx, r.app.Workspace.CWD, words, 20)
	if err != nil {
		return nil, err
	}
	// Those on other machines, of which only the title is here, and those in a worktree.
	for _, s := range r.withShared(ctx, r.withAway(ctx, nil)) {
		if memory.HasWords(s.Title, words) {
			found = append(found, memory.SessionMatch{SessionSummary: s})
		}
	}
	return found, nil
}

func (r *appSessionResumer) Find(ctx context.Context, selector string) (memory.SessionSummary, error) {
	// A number is that of the list, which leaves the open session out.
	if n, err := strconv.Atoi(strings.TrimSpace(selector)); err == nil && n > 0 {
		if list, err := r.List(ctx); err == nil && n <= len(list) {
			return list[n-1], nil
		}
	}
	found, err := r.app.Sessions.Find(ctx, r.app.Workspace.CWD, selector)
	if errors.Is(err, memory.ErrSessionNotFound) {
		for _, s := range r.withShared(ctx, r.withAway(ctx, nil)) {
			if sel := strings.TrimSpace(selector); sel != "" && (strings.HasPrefix(s.ID, sel) || strings.EqualFold(s.Title, sel)) {
				return s, nil
			}
		}
	}
	return found, err
}

// Remove deletes a saved session with the file snapshots /rewind kept for it and
// what compactions took out of its conversation.
func (r *appSessionResumer) Remove(ctx context.Context, id string) error {
	if r.active != nil && id == r.active.currentID() {
		return errors.New("this is the session you are in; /clear starts another one first")
	}
	if row, away := r.away(ctx, id); away {
		return fmt.Errorf("this session is on the list of kode agents; kode rm %s takes it off", row.ID)
	}
	for _, s := range r.withShared(ctx, nil) {
		if s.ID == id {
			return errors.New("this session is on " + s.From + "; delete it there")
		}
	}
	if err := r.app.Sessions.Remove(ctx, r.app.Workspace.CWD, id); err != nil {
		return err
	}
	r.app.currentRemoteSync().Kick()
	r.app.diary.forget(id)
	return r.app.Checkpoints.DeleteSession(id)
}

// rename names the session the user is in; before its first turn the name
// waits for the session to be saved.
func (r *appSessionResumer) rename(ctx context.Context, name string) (string, error) {
	name, err := memory.NewSessionName(name)
	if err != nil {
		return "", err
	}
	r.active.mu.Lock()
	r.active.name = name
	r.active.mu.Unlock()
	if id, saved := r.active.savedID(); saved {
		err := r.app.Sessions.Rename(ctx, r.app.Workspace.CWD, id, name)
		// One deleted elsewhere is stored again, with its name, by the next turn.
		if err != nil && !errors.Is(err, memory.ErrSessionNotFound) {
			return "", err
		}
	}
	r.app.background.named(name)
	said := "session named " + ui.TermSafe(name)
	if others, err := r.List(ctx); err == nil && slices.ContainsFunc(others, func(s memory.SessionSummary) bool { return strings.EqualFold(s.Name, name) }) {
		said += "; another one here has that name too, and only /resume tells them apart"
	}
	return said, nil
}

// forkPrefix marks the name of a session made by /fork, which would
// otherwise be listed like the one it was made from.
const forkPrefix = "fork: "

// fork goes on with this conversation, or with the part of it before a turn,
// in a new session. The session it leaves stays saved as it is, and so do the
// files of the worktree.
func (u *rewindUI) fork(ctx context.Context, arg string) (string, error) {
	if crew := u.app.swarm().Crew(); crew != nil && !crew.Ended() {
		// Its mail and its tools belong to the session that would be left.
		return "", errors.New("this session has a team; end it with /swarm stop first")
	}
	turns := slices.DeleteFunc(u.turns(), func(t rewindTurnEntry) bool { return !t.hasConversation })
	if len(turns) == 0 {
		return "nothing to fork yet", nil
	}
	var before *rewindTurnEntry // nil forks from here
	if arg != "" {
		idx := slices.IndexFunc(turns, func(t rewindTurnEntry) bool { return strconv.Itoa(t.turn) == arg })
		if idx < 0 {
			return "", fmt.Errorf("no turn %q in this conversation; /fork alone lists them", ui.TermSafe(arg))
		}
		before = &turns[idx]
	} else if u.prompter != nil && u.prompter.CanAnswer() {
		items := []ui.PickItem{{Detail: "from here", Label: "with the whole conversation"}}
		for _, t := range turns {
			items = append(items, ui.PickItem{Detail: fmt.Sprintf("before turn %d", t.turn), Label: t.prompt})
		}
		idx, ok, err := u.prompter.Pick(ctx, "Fork the conversation", items)
		if err != nil || !ok {
			return leaveRewind(err)
		}
		if idx > 0 {
			before = &turns[idx-1]
		}
	}

	if err := u.active.save(ctx, u.app, u.session); err != nil {
		return "", fmt.Errorf("not forked, because this session could not be saved: %w", err)
	}
	oldID := u.active.currentID()
	old, err := u.app.Sessions.Find(ctx, u.app.Workspace.CWD, oldID)
	if err != nil {
		return "", fmt.Errorf("not forked, because this session is not saved: %w", err)
	}

	from, left := "here", ""
	if before != nil {
		left = u.cutConversation(*before)
		u.active.rewindToBeforeTurn(before.turn)
		from = fmt.Sprintf("before turn %d", before.turn)
	}
	u.active.fork(u.app, old.Title, u.session.History())
	if before != nil {
		u.app.leaveFilesOfTurnsFrom(u.active.currentID(), before.turn)
	}
	u.app.study().goesAlong(oldID)
	u.app.study().wentBack()
	u.active.saveBestEffort(ctx, u.app, u.session)
	if before != nil && u.onConversationRewound != nil {
		u.onConversationRewound(before.typed, before.images)
	}
	return fmt.Sprintf("forked from %s into a new session; files stay as they are\n/resume %s goes back to the one you left",
		from, memory.ShortSessionID(oldID)) + left, nil
}

// exportedSession is a conversation as /export writes it to a JSON file.
type exportedSession struct {
	Format     string        `json:"format"`
	Version    int           `json:"version"`
	ID         string        `json:"id"`
	Title      string        `json:"title,omitempty"`
	ExportedAt time.Time     `json:"exported_at"`
	Messages   []llm.Message `json:"messages"`
}

// exportPath is where /export writes to file, which may be "" for a name of kode's own.
func (r *appSessionResumer) exportPath(file string) (shown, path string) {
	shown = cmp.Or(file, "kode-session-"+memory.ShortSessionID(r.active.currentID())+".md")
	path = shown
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		path = filepath.Join(r.app.Workspace.UserHomeDir, rest)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.app.Workspace.CWD, path)
	}
	return shown, path
}

// mayExport says whether the model may have the conversation written to file, which holds what
// it has said itself: in the project it has the rules of write_file, but that a name of kode's
// own needs no question, and anywhere else the user says yes to the place.
func (r *appSessionResumer) mayExport(ctx context.Context, file string) slash.Ruling {
	_, path := r.exportPath(file)
	rel, inside := pathguard.LexicalRel(r.app.Workspace.WorktreeRoot, path)
	if !inside {
		place, err := pathguard.Resolve(path)
		hidden := slices.ContainsFunc(strings.Split(path+"/"+place, "/"), func(step string) bool { return strings.HasPrefix(step, ".") })
		if ext := strings.ToLower(filepath.Ext(path)); err != nil || hidden || ext != ".md" && ext != ".json" {
			return slash.Ruling{Grant: slash.OnlyUser, Why: "outside the project you may only ask for a .md or .json file that is in no hidden folder"}
		}
		return slash.Ruling{Grant: slash.WithYes, Why: "It writes this conversation to " + ui.TermSafe(place) + ", outside the project."}
	}
	write, _ := r.app.Tools.Get("write_file")
	rules, ok := write.(tools.Denier)
	if !ok {
		return slash.Ruling{Grant: slash.OnlyUser, Why: "this session writes no files"}
	}
	args, _ := json.Marshal(map[string]string{"path": filepath.ToSlash(rel), "content": ""})
	if denied := rules.Deny(ctx, args); denied != nil {
		return slash.Ruling{Grant: slash.OnlyUser, Why: denied.Content}
	}
	if secret, _ := r.app.Authorizer.CheckSecretEdit(rel); secret || file != "" && r.app.Authorizer.CheckEdit(rel) != agent.DecisionAllow {
		return slash.Ruling{Grant: slash.WithYes, Why: "It writes this conversation to that file."}
	}
	return slash.Ruling{Grant: slash.Free}
}

// export writes the conversation to file: JSON when its name ends in .json,
// Markdown otherwise. What compactions replaced is in it, each time before the
// summary. It never writes over a file.
func (r *appSessionResumer) export(ctx context.Context, file string) (string, error) {
	hist := r.session.History() // a copy
	if len(hist) == 0 {
		return "nothing to export yet", nil
	}
	id := r.active.currentID()
	file, path := r.exportPath(file)

	hist, lost := r.app.wholeConversation(hist)
	scrub := r.app.scrubber()
	redactMessages(hist, scrub)
	out := exportedSession{Format: "kode-session", Version: 1, ID: id, ExportedAt: time.Now().UTC(), Messages: hist}
	if saved, err := r.app.Sessions.Find(ctx, r.app.Workspace.CWD, id); err == nil {
		out.Title = scrub.Clean(ui.TypedText(saved.Title))
	}
	var buf bytes.Buffer
	if strings.EqualFold(filepath.Ext(path), ".json") {
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return "", err
		}
	} else {
		out.writeMarkdown(&buf)
	}

	const flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	var f *os.File
	var err error
	if rel, inside := pathguard.LexicalRel(r.app.Workspace.WorktreeRoot, path); inside && slash.IsByModel(ctx) {
		f, err = r.app.WorkspaceRoot.OpenFile(rel, flags, 0o600) // what its commands put in the way leads nowhere else
	} else {
		f, err = os.OpenFile(path, flags, 0o600)
	}
	if errors.Is(err, os.ErrExist) {
		return "", fmt.Errorf("%s exists already; name another file", ui.TermSafe(file))
	}
	if err != nil {
		return "", err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if r.app.Files != nil {
		r.app.Files.Invalidate()
	}
	done := fmt.Sprintf("wrote %d messages to %s; known secrets are left out, but read it before you share it", len(hist), ui.TermSafe(file))
	if lost != nil {
		done += "\nwhat was said before the first summary in it is missing: " + ui.TermSafe(lost.Error())
	}
	return done, nil
}

// answers are what the model said at the end of each turn, the last one first, without the
// secrets that /export leaves out either. Only a model that never came to an end is quoted
// from the middle of its work.
func (r *appSessionResumer) answers() []slash.Answer {
	hist, _ := r.app.wholeConversation(r.session.History())
	scrub := r.app.scrubber()
	var ends, others []slash.Answer
	for _, m := range slices.Backward(hist) {
		if m.Role != llm.RoleAssistant || strings.TrimSpace(m.Content) == "" {
			continue
		}
		text := strings.TrimSpace(scrub.CleanModelText(m.Content))
		answer := slash.Answer{Text: text, Redacted: text != strings.TrimSpace(m.Content)}
		if len(m.ToolCalls) == 0 {
			ends = append(ends, answer)
		} else {
			others = append(others, answer)
		}
	}
	if len(ends) == 0 {
		return others
	}
	return ends
}

// redactMessages replaces in msgs the secrets kode holds and those it
// recognizes, as in the events of -p. What only a provider can read goes: no
// secret in it would be recognized.
func redactMessages(msgs []llm.Message, scrub *eventScrubber) {
	for i, m := range msgs {
		if m.Role == llm.RoleAssistant {
			msgs[i].Content = scrub.CleanModelText(m.Content)
		} else {
			msgs[i].Content = scrub.Clean(m.Content)
		}
		msgs[i].ReasoningContent = scrub.CleanModelText(m.ReasoningContent)
		msgs[i].State = nil
		for j, call := range m.ToolCalls {
			var args any
			clean := scrub.ParseAndCleanToolInput(call.Arguments)
			if json.Unmarshal([]byte(call.Arguments), &args) == nil && reflect.DeepEqual(args, clean) {
				continue // as the model wrote them
			}
			var b strings.Builder
			_ = newJSONLineWriter(&b).Write(clean) // plain JSON values always encode
			m.ToolCalls[j].Arguments = strings.TrimSpace(b.String())
		}
	}
}

func (s exportedSession) writeMarkdown(w io.Writer) {
	code := func(lang, text string) {
		fence := textutil.CodeFence(text)
		_, _ = fmt.Fprintf(w, "%s%s\n%s\n%s\n\n", fence, lang, strings.TrimRight(text, "\n"), fence)
	}
	_, _ = fmt.Fprintf(w, "# %s\n\nkode session %s, exported %s\n\n", cmp.Or(ui.TermSafe(s.Title), "Conversation"), s.ID, s.ExportedAt.Format(time.DateTime+" UTC"))
	names := map[string]string{}
	for _, m := range s.Messages {
		switch m.Role {
		case llm.RoleTool:
			outcome := "result"
			if m.IsError {
				outcome = "error"
			}
			_, _ = fmt.Fprintf(w, "**%s %s**\n\n", names[m.ToolCallID], outcome)
			code("", m.Content)
		case llm.RoleAssistant:
			_, _ = fmt.Fprint(w, "## Assistant\n\n")
			if text := strings.TrimSpace(m.Content); text != "" {
				_, _ = fmt.Fprintf(w, "%s\n\n", text)
			}
			for _, call := range m.ToolCalls {
				names[call.ID] = call.Name
				_, _ = fmt.Fprintf(w, "**%s**\n\n", call.Name)
				code("json", call.Arguments)
			}
		default:
			heading, text := "User", typedTurnPrompt(m.Content)
			if summary := memory.CheckpointSummary([]llm.Message{m}); summary != "" {
				heading, text = "Summary of the conversation so far", summary
			}
			_, _ = fmt.Fprintf(w, "## %s\n\n%s\n\n", heading, text)
		}
	}
}
