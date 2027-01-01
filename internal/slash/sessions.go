package slash

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func (r *Router) handleResume(ctx context.Context, args string) (string, error) {
	if r.opts.Resumer == nil {
		return "", errors.New("session persistence is not initialized")
	}
	sel := strings.TrimSpace(args)
	switch verb, rest, _ := strings.Cut(sel, " "); strings.ToLower(verb) {
	case "search":
		return r.searchSessions(ctx, strings.TrimSpace(rest))
	case "delete":
		return r.deleteSession(ctx, strings.TrimSpace(rest))
	}
	if sel != "" {
		return r.opts.Resumer.Resume(ctx, sel)
	}
	list, err := r.savedSessions(ctx)
	if err != nil {
		return "", err
	}
	if len(list) > 0 && r.canPick() {
		return r.resumePicked(ctx, "Resume a session", list)
	}
	return r.listSessions(list), nil
}

// searchSessions shows the sessions that have all of words, to resume one.
func (r *Router) searchSessions(ctx context.Context, words string) (string, error) {
	if words == "" {
		return "", errors.New("usage: /resume search <words>")
	}
	found, err := r.opts.Resumer.Search(ctx, words)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "no saved session has " + ui.TermSafe(words) + "; tool output is not searched", nil
	}
	if r.canPick() {
		return r.resumePicked(ctx, "Sessions with "+ui.TermSafe(words), found)
	}
	var b strings.Builder
	b.WriteString("sessions with " + ui.TermSafe(words) + ":")
	for _, s := range found {
		b.WriteString("\n  " + sessionLine(s.SessionSummary))
		if s.Excerpt != "" {
			b.WriteString("\n    " + ui.TermSafe(s.Excerpt))
		}
	}
	b.WriteString("\nuse /resume <id> to restore a session")
	return b.String(), nil
}

// deleteSession deletes the session sel stands for, or one picked from the
// list, after the user confirms it.
func (r *Router) deleteSession(ctx context.Context, sel string) (string, error) {
	if !r.canPick() {
		return "", errors.New("deleting a session needs a terminal to confirm it")
	}
	var chosen memory.SessionSummary
	if sel == "" {
		list, err := r.savedSessions(ctx)
		if err != nil {
			return "", err
		}
		if len(list) == 0 {
			return r.listSessions(nil), nil
		}
		idx, ok, err := r.pick(ctx, "Delete a session", sessionItems(list, time.Now()))
		if err != nil || !ok {
			return pickCancelled, err
		}
		chosen = list[idx].SessionSummary
	} else {
		var err error
		if chosen, err = r.opts.Resumer.Find(ctx, sel); err != nil {
			return "", err
		}
	}
	title := ui.TermSafe(ui.TypedText(chosen.Title))
	yes, err := r.opts.Picker.Confirm(ctx, fmt.Sprintf("Delete %q (%d %s) for good?",
		title, chosen.MessageCount, textutil.Plural(chosen.MessageCount, "message", "messages")))
	if errors.Is(err, ui.ErrInputInterrupted) || err == nil && !yes {
		return pickCancelled, nil
	}
	if err != nil {
		return "", err
	}
	if err := r.opts.Resumer.Remove(ctx, chosen.ID); err != nil {
		return "", err
	}
	return "deleted session " + title, nil
}

// handleRename names the session; without a name it asks for one.
func (r *Router) handleRename(ctx context.Context, args string) (string, error) {
	name := strings.TrimSpace(args)
	if name == "" && r.opts.Conversation.Rename != nil && r.canPick() {
		typed, ok, err := r.opts.Picker.AskLine(ctx, "session name", "")
		if errors.Is(err, ui.ErrInputInterrupted) || err == nil && (!ok || strings.TrimSpace(typed) == "") {
			return pickCancelled, nil
		}
		if err != nil {
			return "", err
		}
		name = typed
	}
	if strings.TrimSpace(name) == "" {
		return "", errors.New("usage: /rename <name>")
	}
	return runOnSession(ctx, r.opts.Conversation.Rename, name)
}

// savedSessions lists the sessions of the working directory, as matches
// without an excerpt.
func (r *Router) savedSessions(ctx context.Context) ([]memory.SessionMatch, error) {
	list, err := r.opts.Resumer.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]memory.SessionMatch, len(list))
	for i, s := range list {
		out[i].SessionSummary = s
	}
	return out, nil
}

// listSessions is the numbered list of sessions for output that nobody can
// pick from; /resume takes the numbers.
func (r *Router) listSessions(list []memory.SessionMatch) string {
	if len(list) == 0 {
		return "no other saved session in this folder"
	}
	var b strings.Builder
	b.WriteString("saved sessions for " + r.shortPath(r.opts.Workspace.CWD) + ":")
	for i, s := range list {
		_, _ = fmt.Fprintf(&b, "\n  %2d. %s", i+1, sessionLine(s.SessionSummary))
	}
	b.WriteString("\nuse /resume <id|#|latest> to restore a session")
	return b.String()
}

func sessionLine(s memory.SessionSummary) string {
	stamp := "unknown"
	if !s.UpdatedAt.IsZero() {
		stamp = s.UpdatedAt.Local().Format(time.DateTime)
	}
	return fmt.Sprintf("%-13s  %s  (%d msgs)  %s%s", memory.ShortSessionID(s.ID), stamp, s.MessageCount, ui.TermSafe(s.Title), whereItIs(s))
}

// whereItIs marks a session of another machine, and one that runs.
func whereItIs(s memory.SessionSummary) string {
	switch {
	case s.From != "":
		return " · on " + ui.TermSafe(s.From)
	case s.Now != "":
		return " · " + s.Now
	}
	return ""
}

// resumePicked lets the user choose one of list and restores it the way
// "/resume <id>" does. Esc or ctrl+c leaves the session as it is.
func (r *Router) resumePicked(ctx context.Context, title string, list []memory.SessionMatch) (string, error) {
	idx, ok, err := r.pick(ctx, title, sessionItems(list, time.Now()))
	if err != nil || !ok {
		return pickCancelled, err
	}
	return r.opts.Resumer.Resume(ctx, list[idx].ID)
}

// pickTitleRunes is how much of a title is shown before an excerpt, so that
// both fit on the row.
const pickTitleRunes = 32

// sessionItems are the rows of list. Of several that read the same each says when it began.
func sessionItems(list []memory.SessionMatch, now time.Time) []ui.PickItem {
	items := make([]ui.PickItem, len(list))
	same := map[string]int{}
	for _, s := range list {
		same[ui.TypedText(s.Title)]++
	}
	for i, s := range list {
		label := ui.TypedText(s.Title)
		began := ""
		if same[label] > 1 {
			began = " · begun " + s.CreatedAt.Local().Format("Jan 2 15:04")
			if s.CreatedAt.Local().Format(time.DateOnly) == now.Local().Format(time.DateOnly) {
				began = " · begun at " + s.CreatedAt.Local().Format("15:04")
			}
		}
		if s.Excerpt == label { // the match is the title itself
			s.Excerpt = ""
		}
		if s.Excerpt != "" {
			label = ui.ClipOneLine(label, pickTitleRunes)
		}
		items[i] = ui.PickItem{
			Detail: fmt.Sprintf("%-9s %3d %s", relativeTime(s.UpdatedAt, now), s.MessageCount, textutil.Plural(s.MessageCount, "msg", "msgs")),
			Label:  label,
			Note:   strings.TrimPrefix(s.Excerpt+whereItIs(s.SessionSummary)+began, " · "),
		}
	}
	return items
}
