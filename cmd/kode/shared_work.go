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

// wishNews is what changed on another machine in the memory of every project, until the
// conversation that is open hears of it: a session reads that memory only as it begins.
type wishNews struct {
	mu         sync.Mutex
	came, gone []string
}

func (w *wishNews) add(came, gone []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.came, w.gone = append(w.came, came...), append(w.gone, gone...)
}

// take returns the news for the model, or "" when there is none, and forgets it.
func (w *wishNews) take() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var b strings.Builder
	if len(w.came) > 0 {
		b.WriteString("The user wants this in every project from now on, as they said on another machine:\n" + strings.Join(w.came, "\n") + "\n")
	}
	if len(w.gone) > 0 {
		b.WriteString("They took this back there:\n" + strings.Join(w.gone, "\n") + "\n")
	}
	w.came, w.gone = nil, nil
	if b.Len() == 0 {
		return ""
	}
	return ui.ContextBlock("memory_note", strings.TrimSpace(b.String()))
}
