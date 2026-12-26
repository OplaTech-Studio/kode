package remotesync

import (
	"context"
	"time"
)

// refreshAfter is how old the last sync may be when a turn begins.
const refreshAfter = time.Minute

// Refresh starts a background sync unless one has just ended, so that a long
// session hears what other machines have saved. It never blocks.
func (s *Syncer) Refresh() {
	if !s.Enabled() {
		return
	}
	s.runMu.Lock()
	due := !s.running && s.now().Sub(s.lastRun) >= refreshAfter
	s.runMu.Unlock()
	if due {
		s.Kick()
	}
}

// SyncNow is a sync that the user asked for and waits for: it does not sit out
// the pause after a failure, and sends again what the server failed at.
func (s *Syncer) SyncNow(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	s.mu.Lock()
	s.resent = false
	s.mu.Unlock()
	err := s.Sync(ctx)
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.recordLocked(err)
	return err
}
