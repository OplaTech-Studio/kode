package remotesync

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
)

const (
	// featureWork is a server that keeps the work which the machines of a user share.
	featureWork = "work"
	// inlineWork is how long the content of an item may be to come with a list: a
	// summary always, a session never.
	inlineWork = 32 << 10
	// AfterTurn and DuringTurn are how often the conversation at work is sent, all of
	// it each time: a turn in auto mode may last the night.
	AfterTurn  = time.Minute
	DuringTurn = 10 * time.Minute
	// maxWorkBodyBytes bounds an answer with the content of one item.
	maxWorkBodyBytes = 16 << 20
)

// ErrNoSharedWork is returned when the server is too old to keep shared work.
var ErrNoSharedWork = errors.New("the memory server is too old to keep conversations")

// WorkPlans are the plans and reports of the project, which are files.
type WorkPlans interface {
	// OwnPlans returns the plans made on this machine with their version. Content
	// packs one.
	OwnPlans(ctx context.Context) ([]memory.WorkItem, error)
	PlanContent(id string) (string, error)
	// PutPlan keeps a plan of another machine to be read, and RemovePlan forgets it.
	PutPlan(it memory.WorkItem) error
	RemovePlan(id string) error
}

type wireWork struct {
	Kind      string          `json:"kind"`
	ID        string          `json:"id"`
	Title     string          `json:"title"`
	Meta      memory.WorkMeta `json:"meta"`
	Content   *string         `json:"content"`
	UpdatedAt *string         `json:"updated_at"`
	Deleted   bool            `json:"deleted"`
}

func (w wireWork) item() memory.WorkItem {
	it := memory.WorkItem{Kind: w.Kind, ID: w.ID, Title: w.Title, Meta: w.Meta, UpdatedAt: parseWireTime(w.UpdatedAt), Deleted: w.Deleted}
	if w.Content != nil {
		it.Content = *w.Content
	}
	return it
}

func workRoute(projectID, kind, id string) string {
	return "/projects/" + url.PathEscape(projectID) + "/work/" + url.PathEscape(kind) + "/" + url.PathEscape(id)
}

// roomy is c for requests with the content of an item.
func (c *Client) roomy() *Client {
	wide := *c
	wide.timeout, wide.maxBody = max(c.timeout, FactsTimeout), maxWorkBodyBytes
	return &wide
}

// workPage is one page of GET /projects/{id}/work.
type workPage struct {
	Instance  string            `json:"instance"`
	NextAfter int64             `json:"next_after"`
	HasMore   bool              `json:"has_more"`
	Items     []json.RawMessage `json:"items"` // each by itself: one may be nothing that kode knows
}

// readWork reads an item of a list. Of one that kode does not know it returns what it can
// tell, for the user.
func readWork(raw json.RawMessage) (memory.WorkItem, error) {
	var w wireWork
	if err := json.Unmarshal(raw, &w); err != nil {
		return w.item(), fmt.Errorf("%w: %w", memory.ErrUnusableWork, err)
	}
	return w.item(), nil
}

func (c *Client) listWork(ctx context.Context, projectID string, after int64) (page workPage, err error) {
	q := url.Values{"after": {strconv.FormatInt(after, 10)}, "limit": {"100"}, "inline": {strconv.Itoa(inlineWork)}}
	err = c.roomy().DoJSON(ctx, http.MethodGet, "/projects/"+url.PathEscape(projectID)+"/work?"+q.Encode(), nil, &page)
	return page, err
}

func (c *Client) getWork(ctx context.Context, projectID, kind, id string) (memory.WorkItem, error) {
	var raw json.RawMessage
	err := c.roomy().DoJSON(ctx, http.MethodGet, workRoute(projectID, kind, id), nil, &raw)
	if refusesItem(err) || errors.Is(err, httpclient.ErrBodyTooLarge) {
		err = fmt.Errorf("%w: %w", memory.ErrUnusableWork, err)
	}
	if err != nil {
		return memory.WorkItem{}, err
	}
	return readWork(raw)
}

func (c *Client) putWork(ctx context.Context, projectID string, it memory.WorkItem) error {
	body := map[string]any{"title": it.Title, "meta": it.Meta, "content": it.Content}
	return c.roomy().DoJSON(ctx, http.MethodPut, workRoute(projectID, it.Kind, it.ID), body, nil)
}

// refusesItem reports whether the server says of an item itself that it will never do. Any
// other refusal is about the key, the route or the server, and may be gone the next time.
func refusesItem(err error) bool {
	return slices.Contains([]int{http.StatusBadRequest, http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}, statusCode(err))
}

// deleteWork takes an item from the server, which may have it no more either.
func (c *Client) deleteWork(ctx context.Context, projectID, kind, id string) error {
	err := c.DoJSON(ctx, http.MethodDelete, workRoute(projectID, kind, id), nil, nil)
	if statusCode(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// SharesWork reports whether the conversations and plans of this project go to the
// server, and whether that was decided.
func (s *Syncer) SharesWork(ctx context.Context) (on, decided bool) {
	if !s.Enabled() || s.work == nil { // also when s is nil
		return false, true
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return false, true
	}
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	rec, err := loadRemoteTrust(filepath.Join(s.ws.ProjectStateDir, remoteTrustFileName))
	if err != nil || !rec.Trusted || rec.RemoteRepoKey != key {
		return false, true
	}
	return rec.Work == workOn && rec.ServerURL == s.remote.URL, rec.Work == workOn || rec.Work == workOff
}

// ShareWork turns the sharing of conversations and plans on or off for this project.
// Off, those that were sent are deleted on the server with the next sync.
func (s *Syncer) ShareWork(ctx context.Context, on bool) error {
	work := workOff
	if on {
		work = workOn
	}
	_, err := s.setWork(ctx, func(string) string { return work })
	return err
}

// HintAtWork reports, once for a project, that conversations and plans could be shared
// and nobody has decided about it.
func (s *Syncer) HintAtWork(ctx context.Context) bool {
	if !s.Enabled() {
		return false
	}
	s.mu.Lock()
	keeps := slices.Contains(s.server.Features, featureWork)
	s.mu.Unlock()
	if !keeps {
		return false
	}
	was, err := s.setWork(ctx, func(work string) string { return cmp.Or(work, workHinted) })
	return err == nil && was == ""
}

// setWork writes what next makes of the decision about this project, and returns what
// it was.
func (s *Syncer) setWork(ctx context.Context, next func(string) string) (was string, err error) {
	if !s.Enabled() || s.work == nil {
		return "", ErrRemoteRepoNotTrusted
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return "", err
	}
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	path := filepath.Join(s.ws.ProjectStateDir, remoteTrustFileName)
	rec, err := loadRemoteTrust(path)
	if err != nil {
		return "", err
	}
	if !rec.Trusted || rec.RemoteRepoKey != key {
		return "", ErrRemoteRepoNotTrusted
	}
	was = rec.Work
	if rec.Work = next(was); rec.Work == was {
		return was, nil
	}
	return was, writeRemoteTrust(path, rec)
}

// WorkChanged has a conversation that was saved sent, when the last sync is as old as
// every, AfterTurn or DuringTurn. It never blocks.
func (s *Syncer) WorkChanged(every time.Duration) {
	if !s.Enabled() || s.work == nil {
		return
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	due := s.lastRun.Add(every)
	if s.closed || s.workTimer != nil && !s.workDue.After(due) {
		return
	}
	if s.workTimer != nil {
		s.workTimer.Stop()
	}
	s.workDue = due
	s.workTimer = time.AfterFunc(max(0, due.Sub(s.now())), func() {
		s.runMu.Lock()
		s.workTimer = nil
		s.runMu.Unlock()
		s.Kick()
	})
}

// Leave sends what is not there yet before kode ends, for as long as ctx lets it. A
// server that did not answer last time is not waited for.
func (s *Syncer) Leave(ctx context.Context) {
	if last := s.LastError(); !s.Enabled() || s.work == nil || last != nil && !onlyFacts(last) {
		return
	}
	if on, _ := s.SharesWork(ctx); !on {
		return
	}
	if unsent, err := s.work.UnsentSessions(ctx, s.ws.WorktreeRoot); err != nil || len(unsent) == 0 {
		return
	}
	if err := s.Sync(ctx); err != nil && !onlyFacts(err) && s.onError != nil {
		s.onError(err)
	}
}

// syncWorkLocked reads what the other machines have shared and sends what this one
// has. s.mu is held.
func (s *Syncer) syncWorkLocked(ctx context.Context, projectID string) error {
	if s.work == nil || !slices.Contains(s.server.Features, featureWork) {
		return nil
	}
	if err := s.pullWorkLocked(ctx, projectID); err != nil {
		return fmt.Errorf("read shared work: %w", err)
	}
	if err := s.pushWorkLocked(ctx, projectID); err != nil {
		return fmt.Errorf("share work: %w", err)
	}
	return nil
}

func (s *Syncer) pullWorkLocked(ctx context.Context, projectID string) error {
	source := s.remote.URL + " " + s.server.Instance + " " + projectID
	after, err := s.work.WorkSeen(ctx, source)
	if err != nil {
		return err
	}
	if err := s.tryLeftOut(ctx, projectID, after); err != nil {
		return err
	}
	for range maxPagesPerSync {
		page, err := s.client.listWork(ctx, projectID, after)
		if err != nil {
			return err
		}
		if page.NextAfter < after {
			// A backup from before, or the project was deleted: all is new there.
			return s.work.ForgetWork(ctx, source)
		}
		items := make([]memory.WorkItem, 0, len(page.Items))
		for _, raw := range page.Items {
			it, err := readWork(raw)
			if err == nil {
				err = s.takePlan(ctx, projectID, it)
			}
			switch {
			case errors.Is(err, memory.ErrUnusableWork): // all that comes after it is still news
				s.leaveOut(it, err)
				if it.LeftOut = true; it.Kind == memory.WorkPlan && it.ID != "" {
					items = append(items, it)
				}
			case err != nil:
				return err
			default:
				items = append(items, it)
			}
		}
		if page.NextAfter > after {
			after = page.NextAfter
			if err := s.work.ApplyWork(ctx, after, items); err != nil {
				return err
			}
		}
		if !page.HasMore {
			return nil
		}
	}
	return nil
}

// tryLeftOut asks once more, at the first sync of a process, for the plans that were left
// out: this kode may be a newer one, or the server have been in the way.
func (s *Syncer) tryLeftOut(ctx context.Context, projectID string, after int64) error {
	if s.triedLeftOut {
		return nil
	}
	items, err := s.work.LeftOutPlans(ctx)
	if err != nil {
		return err
	}
	for _, it := range items {
		err := s.takePlan(ctx, projectID, it)
		if errors.Is(err, memory.ErrUnusableWork) {
			continue // the user knows
		}
		if err == nil {
			it.LeftOut = false
			err = s.work.ApplyWork(ctx, after, []memory.WorkItem{it})
		}
		if err != nil {
			return err
		}
	}
	s.triedLeftOut = true
	return nil
}

// leaveOut tells once that an item of another machine stays on the server.
func (s *Syncer) leaveOut(it memory.WorkItem, why error) {
	key := it.Kind + "/" + it.ID
	if s.leftOut[key] {
		return
	}
	if s.leftOut == nil {
		s.leftOut = map[string]bool{}
	}
	s.leftOut[key] = true
	if s.onLeftOut != nil {
		s.onLeftOut(it, why)
	}
}

func (s *Syncer) takePlan(ctx context.Context, projectID string, it memory.WorkItem) error {
	if it.Kind != memory.WorkPlan || s.plans == nil {
		return nil
	}
	if it.Deleted {
		return s.plans.RemovePlan(it.ID)
	}
	if it.Content == "" {
		full, err := s.client.getWork(ctx, projectID, it.Kind, it.ID)
		if statusCode(err) == http.StatusNotFound {
			return nil // it is gone by now, and the list will say so
		}
		if err != nil {
			return err
		}
		it = full
	}
	return s.plans.PutPlan(it)
}

func (s *Syncer) pushWorkLocked(ctx context.Context, projectID string) error {
	send, err := s.work.UnsentSummaries(ctx)
	if err != nil {
		return err
	}
	gone, err := s.work.DeletedWork(ctx)
	if err != nil {
		return err
	}
	on, decided := s.SharesWork(ctx)
	if !decided && s.confirmer != nil && s.confirmer.ShareUnasked(s.remote.URL) {
		if err := s.ShareWork(ctx, true); err != nil {
			return err
		}
		on = true
	}
	switch {
	case on:
		more, plansGone, err := s.unsentWork(ctx)
		if err != nil {
			return err
		}
		send, gone = append(send, more...), append(gone, plansGone...)
	case decided:
		if gone, err = s.withdrawn(ctx, gone); err != nil {
			return err
		}
	}
	for _, it := range gone {
		if err := s.client.deleteWork(ctx, projectID, it.Kind, it.ID); err != nil {
			return err
		}
		if err := s.work.WorkGone(ctx, it.Kind, it.ID); err != nil {
			return err
		}
	}
	return s.sendWork(ctx, projectID, send)
}

func (s *Syncer) sendWork(ctx context.Context, projectID string, items []memory.WorkItem) error {
	if len(items) == 0 {
		return nil
	}
	place := memory.WorkMeta{}
	if s.place != nil {
		place = s.place(ctx)
	}
	for _, it := range items {
		it.Meta.Machine, it.Meta.Folder = place.Machine, place.Folder
		var err error
		switch it.Kind {
		case memory.WorkSession:
			it.Meta.Branch, it.Meta.Changed = place.Branch, place.Changed
			it.Content, err = s.work.SessionContent(ctx, it.ID)
		case memory.WorkPlan:
			it.Content, err = s.plans.PlanContent(it.ID)
		}
		if err == nil {
			err = s.client.putWork(ctx, projectID, it)
		}
		if statusCode(err) == http.StatusNotFound {
			s.ensuredProjectKey = "" // the project is gone on the server: provision it again next run
			return err
		}
		// One that the server will never take does not keep the others here.
		if err != nil && !errors.Is(err, memory.ErrWorkTooLarge) && !refusesItem(err) {
			return err
		}
		if err := s.work.WorkSent(ctx, it); err != nil {
			return err
		}
	}
	return nil
}

// unsentWork returns the conversations and plans that the server does not have as they
// are, and the plans that it has and this machine has not.
func (s *Syncer) unsentWork(ctx context.Context) (send, gone []memory.WorkItem, err error) {
	if send, err = s.work.UnsentSessions(ctx, s.ws.WorktreeRoot); err != nil || s.plans == nil {
		return send, nil, err
	}
	plans, err := s.plans.OwnPlans(ctx)
	if err != nil {
		return nil, nil, err
	}
	sent, err := s.work.SentWork(ctx, memory.WorkPlan)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range plans {
		if sent[p.ID] != p.Stamp {
			send = append(send, p)
		}
		delete(sent, p.ID)
	}
	for id := range sent {
		gone = append(gone, memory.WorkItem{Kind: memory.WorkPlan, ID: id})
	}
	return send, gone, nil
}

// withdrawn adds the conversations and plans that were sent before the user stopped
// sharing them.
func (s *Syncer) withdrawn(ctx context.Context, gone []memory.WorkItem) ([]memory.WorkItem, error) {
	for _, kind := range []string{memory.WorkSession, memory.WorkPlan} {
		sent, err := s.work.SentWork(ctx, kind)
		if err != nil {
			return nil, err
		}
		for id := range sent {
			gone = append(gone, memory.WorkItem{Kind: kind, ID: id})
		}
	}
	return gone, nil
}

// OpenSession fetches the conversation id of another machine.
func (s *Syncer) OpenSession(ctx context.Context, id string) (out memory.SharedSession, err error) {
	if !s.Enabled() || s.work == nil {
		return out, ErrNoSharedWork
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return out, err
	}
	it, err := s.client.getWork(ctx, ProjectIDForKey(key), memory.WorkSession, id)
	if statusCode(err) == http.StatusNotFound {
		return out, errors.Join(errors.New("it is not on the server any more"), s.work.WorkGone(ctx, memory.WorkSession, id))
	}
	if err != nil {
		return out, err
	}
	return out, memory.UnpackWork(it.Content, &out)
}
