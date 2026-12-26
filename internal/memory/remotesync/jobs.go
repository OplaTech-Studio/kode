package remotesync

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// maxJobsAsked bounds how many facts one sync asks about.
const maxJobsAsked = 30

// Job asks what became of an episode the server took: "pending", "running",
// "done", or "failed" with the reason.
func (c *Client) Job(ctx context.Context, id string) (state, reason string, err error) {
	var wire struct {
		Job struct {
			State string `json:"state"`
			Error string `json:"error"`
		} `json:"job"`
	}
	err = c.DoJSON(ctx, http.MethodGet, "/memory/jobs/"+url.PathEscape(id), nil, &wire)
	return wire.Job.State, wire.Job.Error, err
}

// settleLocked follows up on taken, the facts the server took in an earlier
// sync. It works through them on its own time, and one it fails at is lost there
// unless it is sent again. That happens once per session: what stops a server,
// such as a used up quota, seldom passes within minutes. s.mu is held.
func (s *Syncer) settleLocked(ctx context.Context, key, projectID string, taken []memory.OutboxEntry) error {
	again := false
	for _, item := range taken {
		state, reason, err := s.client.Job(ctx, item.JobID)
		if statusCode(err) == http.StatusNotFound {
			// A server from before the jobs cannot tell, and its word at the time it
			// took the episode has to do. A newer one has lost it.
			if state, reason, err = "done", "", nil; s.takesFacts() {
				state, reason = "failed", "the server does not know it any more"
			}
		}
		switch {
		case err != nil:
			return fmt.Errorf("ask for job %s: %w", item.JobID, err)
		case state == "done":
			err = s.store.AckOutbox(ctx, item.Seq)
		case state == "failed":
			if reason == "" {
				reason = "no reason given"
			}
			again = again || !s.resent
			err = s.store.FailedOutbox(ctx, item, reason, !s.resent)
		}
		if err != nil {
			return err
		}
	}
	s.resent = true
	if !again {
		return nil
	}
	return s.pushOutboxLocked(ctx, key, projectID)
}
