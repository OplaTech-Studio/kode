package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// opener opens a background session for a user who resumes it: here, or where it runs
// once the session of this REPL is over.
type opener struct{ repl *repl }

// open gives the user the session of row, whose process has the transcript. here says
// that the process has ended and this kode may take it.
func (o *opener) open(ctx context.Context, row fleet.Session) (here bool, err error) {
	r := o.repl
	if waits := []fleet.State{fleet.Idle, fleet.Completed, fleet.Failed, fleet.Stopped}; slices.Contains(waits, row.State) && row.AttachedBy == "" {
		ends := "its process ends, with what it has left running"
		if launchOf(row).Remote {
			ends += " and with remote control"
		}
		choice, ok, err := loopPrompter{r.prompter, r.pressed}.Pick(ctx, "This session waits in the background", []ui.PickItem{
			{Label: "Go on with it here", Note: ends},
			{Label: "Open it where it runs"},
		})
		if err != nil || !ok {
			return false, cmp.Or(err, errNotOpened)
		}
		if choice == 0 {
			s := newSupervisor(r.app.Workspace.HomeDir)
			defer s.Close()
			_, err := s.end(ctx, row, fleet.AskToYield)
			return err == nil, err
		}
	}
	o.there(row)
	return false, nil
}

// there has row opened where it runs, once this REPL is over.
func (o *opener) there(row fleet.Session) {
	r := o.repl
	r.mover.moved, r.mover.id, r.opts.after.attach = true, row.ID, row.ID
}

var errNotOpened = errors.New("not opened")

// hold takes the transcript for this kode. opens says that the session is opened where it
// runs instead.
func (r *appSessionResumer) hold(ctx context.Context, transcriptID string) (opens bool, err error) {
	if row, away := r.away(ctx, transcriptID); away {
		return true, r.openAway(row)
	}
	err = r.app.holdTranscript(ctx, transcriptID)
	held, isHeld := errors.AsType[errHeld](err)
	if !isHeld || r.opener == nil || openElsewhere(held.row) {
		return false, err
	}
	here, err := r.opener.open(ctx, held.row)
	if err != nil || !here {
		return err == nil, err
	}
	return false, r.app.holdTranscript(ctx, transcriptID)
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
var doingNow = map[fleet.State]string{fleet.Working: "at work in the background", fleet.NeedsInput: "waits for you in the background"}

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
	if r.opener == nil {
		return fmt.Errorf("this session works in a worktree of its own; kode attach %s opens it", row.ID)
	}
	r.opener.there(row)
	return nil
}

// attachAfterwards opens the session that the user has resumed where it runs.
func attachAfterwards(ctx context.Context, id string, stdin io.Reader, stdout io.Writer) error {
	home, err := config.DefaultHomeDir()
	if err != nil {
		return err
	}
	s := newSupervisor(home)
	defer s.Close()
	said, err := newAttacher(stdin, stdout).attach(ctx, s, id)
	if err == nil {
		_, err = io.WriteString(stdout, termSafe(said)+"\n")
	}
	return err
}
