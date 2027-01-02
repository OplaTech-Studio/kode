package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

// opener opens a background session for a user who resumes it, once the session of this REPL is over.
type opener struct{ repl *repl }

// there has row opened where it runs: with its model and its mode, with what kode has said in it, and for
// the phone that is in it as well. Who leaves it then finds the others in the list.
func (o *opener) there(row fleet.Session) {
	r := o.repl
	r.mover.moved, r.mover.id, r.opts.after.attach, r.opts.after.list = true, row.ID, row.ID, true
}

// hold takes the transcript for this kode. opens says that the session is opened where it
// runs instead.
func (r *appSessionResumer) hold(ctx context.Context, transcriptID string) (opens bool, err error) {
	if row, away := r.away(ctx, transcriptID); away {
		return true, r.openAway(row)
	}
	err = r.app.holdTranscript(ctx, transcriptID)
	held, isHeld := errors.AsType[errHeld](err)
	if !isHeld || openElsewhere(held.row) || r.opener == nil && r.app.background == nil {
		return false, err
	}
	return true, r.openAway(held.row)
}

// away returns the session that was started for this folder in the background and works in a
// worktree of its own, where it has to be opened: its files are there.
func (r *appSessionResumer) away(ctx context.Context, transcriptID string) (row fleet.Session, ok bool) {
	if r.app.fleet == nil || r.app.fleet.Empty() {
		return row, false
	}
	row, ok, err := r.app.fleet.OfTranscript(ctx, transcriptID)
	return row, err == nil && ok && r.isAway(row)
}

func (r *appSessionResumer) isAway(row fleet.Session) bool {
	here := r.app.Workspace.CWD
	return row.Origin == here && row.CWD != "" && row.CWD != here
}

// doingNow is what /resume says of a session whose process runs.
var doingNow = map[fleet.State]string{fleet.Working: "working in the background", fleet.NeedsInput: "needs you"}

// withAway adds the sessions of away to mine, the newest first, and says which are at work.
func (r *appSessionResumer) withAway(ctx context.Context, mine []memory.SessionSummary) []memory.SessionSummary {
	if r.app.fleet == nil || r.app.fleet.Empty() {
		return mine
	}
	rows, err := r.app.fleet.List(ctx)
	if err != nil {
		r.app.warnOnce("the sessions in the background: " + err.Error())
		return mine
	}
	now := map[string]string{}
	for _, row := range rows {
		if row.Alive {
			now[row.SessionID] = doingNow[row.State]
		}
		if !r.isAway(row) {
			continue
		}
		if sum, err := r.app.Sessions.Find(ctx, row.CWD, row.SessionID); err == nil { // it may have said nothing yet
			mine = append(mine, sum)
		}
	}
	for i := range mine {
		mine[i].Now = now[mine[i].ID]
	}
	slices.SortStableFunc(mine, func(x, y memory.SessionSummary) int { return y.UpdatedAt.Compare(x.UpdatedAt) })
	return mine
}

// openAway opens row where it runs.
func (r *appSessionResumer) openAway(row fleet.Session) error {
	switch {
	case r.opener != nil:
		r.opener.there(row)
	case r.app.background != nil: // a session in the background shows itself, and the list the others
		return fmt.Errorf("%s runs in the background, too: ← goes to the list, and enter opens it there", termSafe(row.Name))
	default:
		return fmt.Errorf("this session works in a copy of the folder; kode attach %s opens it", row.ID)
	}
	return nil
}

// goAfterwards goes where the user wants to be once their own session is over.
func goAfterwards(ctx context.Context, opts cliOptions, stdin io.Reader, stdout io.Writer) (err error) {
	view := opts.after.view
	if opts.after.attach != "" {
		view, err = attachAfterwards(ctx, *opts.after, stdin, stdout)
	}
	if err != nil || !view {
		return err
	}
	return viewAfterwards(ctx, opts, stdin, stdout)
}

// attachAfterwards opens the session of after where it runs. toList says that the list of sessions is
// what the user goes back to.
func attachAfterwards(ctx context.Context, after afterwards, stdin io.Reader, stdout io.Writer) (toList bool, err error) {
	home, err := config.DefaultHomeDir()
	if err != nil {
		return false, err
	}
	s := newSupervisor(home)
	defer s.Close()
	t := newAttacher(stdin, stdout)
	said, err := t.attach(ctx, s, after.attach)
	if err != nil || after.list && !t.quit {
		return err == nil, err
	}
	_, err = io.WriteString(stdout, t.inRows(termSafe(said))+"\n")
	return false, err
}
