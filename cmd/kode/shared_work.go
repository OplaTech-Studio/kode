package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// leaveTimeout is how long kode waits at its end for the server to take the
	// conversation.
	leaveTimeout = 4 * time.Second
	// leftRecently is how fresh a conversation on another machine has to be for a
	// notice at the start.
	leftRecently = 24 * time.Hour
)

// place is this machine and the state of the worktree, for the other machines.
func (a *app) place(ctx context.Context) memory.WorkMeta {
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	m := memory.WorkMeta{Machine: cmp.Or(host, "a machine without a name"), Folder: filepath.Base(a.Workspace.WorktreeRoot)}
	if st, ok, err := a.gitStatus(ctx); err == nil && ok {
		m.Branch, m.Changed = st.Branch, st.Changed
	}
	return m
}

// openSession is the id of the conversation that is open, "" before there is one.
func (a *app) openSession() string {
	if a.sessionID == nil {
		return ""
	}
	return a.sessionID()
}

// syncSoon starts a sync with the memory server, if there is one.
func (a *app) syncSoon() { a.currentRemoteSync().Kick() }

// shareWork turns the sharing of conversations and plans on or off for this repository.
func (a *app) shareWork(ctx context.Context, on bool) error {
	rs := a.currentRemoteSync()
	if err := rs.ShareWork(ctx, on); err != nil {
		return err
	}
	rs.Kick()
	return nil
}

// leftElsewhere tells of a conversation that was left on another machine a short while
// ago, and later than any here.
func (a *app) leftElsewhere(ctx context.Context) string {
	theirs, err := a.Work.SharedSessions(ctx)
	if err != nil || len(theirs) == 0 || time.Since(theirs[0].UpdatedAt) > leftRecently {
		return ""
	}
	mine, err := a.Sessions.ListByCWD(ctx, a.Workspace.CWD, 1)
	if err != nil || len(mine) > 0 && mine[0].UpdatedAt.After(theirs[0].UpdatedAt) {
		return ""
	}
	s := theirs[0]
	return fmt.Sprintf("on %s %s: %q · /resume goes on with it here", s.From, ago(s.UpdatedAt, time.Now()), ui.ClipOneLine(ui.TypedText(s.Title), 60))
}

// withShared adds the sessions of other machines to those of this one.
func (r *appSessionResumer) withShared(ctx context.Context, mine []memory.SessionSummary) []memory.SessionSummary {
	if r.app.Work == nil || r.app.currentRemoteSync() == nil {
		return mine
	}
	theirs, err := r.app.Work.SharedSessions(ctx)
	if err != nil {
		r.app.warnOnce("the sessions of your other machines: " + err.Error())
		return mine
	}
	all := append(mine, theirs...)
	slices.SortStableFunc(all, func(x, y memory.SessionSummary) int { return y.UpdatedAt.Compare(x.UpdatedAt) })
	return all
}

// takeOver brings a session of another machine here, as a new one, and returns its id
// with what the user has to know about the files.
func (r *appSessionResumer) takeOver(ctx context.Context, from memory.SessionSummary) (id, note string, err error) {
	rs := r.app.currentRemoteSync()
	if rs == nil {
		return "", "", errors.New("the session is on " + from.From + ", and kode is not connected to memory-zone")
	}
	content, err := rs.OpenSession(ctx, from.ID)
	if err != nil {
		return "", "", fmt.Errorf("open the session of %s: %w", from.From, err)
	}
	ws := r.app.Workspace
	id, err = r.app.Work.TakeSession(ctx, r.app.Sessions, from, content, ws.CWD, ws.WorktreeRoot)
	if err != nil {
		return "", "", err
	}
	if err := r.app.Artifacts.TakePlans(ctx, from.ID, id); err != nil {
		r.app.warnOnce("the plans of the session: " + err.Error())
	}
	return id, r.filesThere(ctx, from), nil
}

// filesThere says how the files of the worktree there can differ from those here: the
// conversation comes through the server, and the files through git.
func (r *appSessionResumer) filesThere(ctx context.Context, from memory.SessionSummary) string {
	left := from.Left
	var parts []string
	if left.Changed > 0 {
		parts = append(parts, fmt.Sprintf("%d %s there %s not committed, so %s not here",
			left.Changed, plural(left.Changed, "file", "files"), plural(left.Changed, "was", "were"), plural(left.Changed, "it is", "they are")))
	}
	if st, ok, err := r.app.gitStatus(ctx); err == nil && ok && left.Branch != "" && st.Branch != left.Branch {
		parts = append(parts, fmt.Sprintf("it was on branch %s, and this is %s", left.Branch, st.Branch))
	}
	note := "went on from " + from.From
	if len(parts) > 0 {
		note += ": " + strings.Join(parts, "; ")
	}
	return note
}

// wishNews tells an open conversation what changed in the memory of every project since
// its system prompt was made: a session may be open for days or be resumed after weeks,
// and another machine, another kode or the user themselves may change that memory.
type wishNews struct {
	mu    sync.Mutex
	of    string   // the prompt that known is about
	known []string // what the conversation has heard
}

// take returns what the model has to hear before its next turn, "" for nothing. now is
// that memory as it is.
func (w *wishNews) take(prompt agent.PrefixSnapshot, now string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.of != prompt.SystemSHA256 {
		w.of, w.known = prompt.SystemSHA256, wishLines(prompt.UserMemory())
	}
	before, lines := w.known, wishLines(now)
	w.known = lines
	var b strings.Builder
	for _, part := range []struct {
		title       string
		lines, less []string
	}{
		{"The user wants this in every project from now on:\n", lines, before},
		{"The user took this back, so it no longer counts:\n", before, lines},
	} {
		if news := slices.DeleteFunc(slices.Clone(part.lines), func(l string) bool { return slices.Contains(part.less, l) }); len(news) > 0 {
			b.WriteString(part.title + strings.Join(news, "\n") + "\n")
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return ui.ContextBlock("memory_note", strings.TrimSpace(b.String()))
}

// heard notes that the conversation itself made that memory what it is now.
func (w *wishNews) heard(now string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.known = wishLines(now)
}

func wishLines(text string) (lines []string) {
	for l := range strings.SplitSeq(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}
