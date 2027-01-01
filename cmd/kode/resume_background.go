package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/fleet"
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
	r.mover.moved, r.mover.id, r.opts.after.attach = true, row.ID, row.ID
	return false, nil
}

var errNotOpened = errors.New("not opened")

// hold takes the transcript for this kode. opens says that the session is opened where it
// runs instead.
func (r *appSessionResumer) hold(ctx context.Context, transcriptID string) (opens bool, err error) {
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
