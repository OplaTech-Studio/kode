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
// "done", or "failed" with the reason. A server that cannot tell answers 404,
// and its word at the time it took the episode has to do.
func (c *Client) Job(ctx context.Context, id string) (state, reason string, err error) {
	var wire struct {
		Job struct {
			State string `json:"state"`
			Error string `json:"error"`
		} `json:"job"`
	}
	err = c.DoJSON(ctx, http.MethodGet, "/memory/jobs/"+url.PathEscape(id), nil, &wire)
	if statusCode(err) == http.StatusNotFound {
		return "done", "", nil
	}
	return wire.Job.State, wire.Job.Error, err
}

// settleLocked follows up on taken, the facts the server took in an earlier
// sync. It works through them on its own time, and one it fails at is lost there
// unless it is sent again. That happens once per session: what stops a server,
// such as a used up quota, seldom passes within minutes. s.mu is held.
func (s *Syncer) settleLocked(ctx context.Context, key, projectID string, taken []memory.OutboxEntry) error {
	ctx, cancel := context.WithTimeout(ctx, s.syncTimeout())
	defer cancel()
	again := false
	for _, item := range taken {
		state, reason, err := s.client.Job(ctx, item.JobID)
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
