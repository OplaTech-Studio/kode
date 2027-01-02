package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// shareAge is how long after its last change an artifact is still sent to the other
// machines.
const shareAge = 90 * 24 * time.Hour

// sharedPlan is an artifact as it goes to other machines: its latest revision and the
// comments on it.
type sharedPlan struct {
	Meta     Meta      `json:"meta"`
	Text     string    `json:"text"`
	Comments []Comment `json:"comments,omitempty"`
}

// cutPlanNote ends a plan that was cut to what an artifact may hold.
const cutPlanNote = "\n\n[the rest is left out: an artifact holds no more]\n"

// fit cuts p to what an artifact may hold. What stands in the place of a credential may be
// longer than that was, so a plan near a limit grows over it when it is shared.
func (p *sharedPlan) fit() {
	p.Meta.Name, p.Meta.SessionID = textutil.TruncateUTF8(p.Meta.Name, MaxNameBytes), textutil.TruncateUTF8(p.Meta.SessionID, MaxNameBytes)
	p.Meta.Reason = textutil.TruncateUTF8(p.Meta.Reason, MaxCommentBytes)
	if len(p.Text) > MaxContentBytes {
		p.Text = textutil.TruncateUTF8(p.Text, MaxContentBytes-len(cutPlanNote)) + cutPlanNote
	}
	p.Comments = p.Comments[:min(len(p.Comments), MaxComments)]
	for i, c := range p.Comments {
		p.Comments[i].Body, p.Comments[i].Quote = textutil.TruncateUTF8(c.Body, MaxCommentBytes), textutil.TruncateUTF8(c.Quote, MaxQuoteBytes)
		p.Comments[i].SessionID = textutil.TruncateUTF8(c.SessionID, MaxNameBytes)
		if p.Comments[i].ID = textutil.TruncateUTF8(c.ID, MaxNameBytes); c.Author != AuthorAgent {
			p.Comments[i].Author = AuthorUser
		}
	}
}

// own is Get for an artifact that is about to be changed, which only the machine may
// do that it is from.
func (s *Store) own(id string) (Meta, error) {
	m, err := s.Get(id)
	if err == nil && m.From != "" {
		err = fmt.Errorf("%q is from %s and can only be read here; /resume its conversation to go on with it", m.Name, m.From)
	}
	return m, err
}

// OwnPlans returns the plans and reports that were made on this machine. Media stays.
func (s *Store) OwnPlans(ctx context.Context) ([]memory.WorkItem, error) {
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []memory.WorkItem
	for _, m := range all {
		if m.From != "" || m.Kind == KindMedia || s.now().Sub(m.UpdatedAt) > shareAge {
			continue
		}
		comments, err := s.Comments(m.ID)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal([]any{m, comments})
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		out = append(out, memory.WorkItem{
			Kind: memory.WorkPlan, ID: m.ID, Title: memory.ScrubSecrets(m.Name), UpdatedAt: m.UpdatedAt, Stamp: hex.EncodeToString(sum[:8]),
			Meta: memory.WorkMeta{Session: m.SessionID, CreatedAt: m.CreatedAt},
		})
	}
	return out, nil
}

// PlanContent packs the artifact id for other machines, without credentials.
func (s *Store) PlanContent(id string) (string, error) {
	m, err := s.Get(id)
	if err != nil {
		return "", err
	}
	text, err := s.Content(id)
	if err != nil {
		return "", err
	}
	comments, err := s.Comments(id)
	if err != nil {
		return "", err
	}
	for i, c := range comments {
		comments[i].Body, comments[i].Quote = memory.ScrubSecrets(c.Body), memory.ScrubSecrets(c.Quote)
	}
	m.Name, m.Reason = memory.ScrubSecrets(m.Name), memory.ScrubSecrets(m.Reason)
	p := sharedPlan{Meta: m, Text: memory.ScrubSecrets(text), Comments: comments}
	p.fit()
	return memory.PackWork(p)
}

// PutPlan keeps an artifact of another machine, to be read here. One of this machine
// with the same id stays as it is. The error is memory.ErrUnusableWork for one that can
// never be kept.
func (s *Store) PutPlan(it memory.WorkItem) error {
	var p sharedPlan
	if err := memory.UnpackWork(it.Content, &p); err != nil {
		return err
	}
	// An older kode sends a name that has grown, see fit.
	name, err := checkName(textutil.TruncateUTF8(p.Meta.Name, MaxNameBytes))
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", memory.ErrUnusableWork, err)
	case !validID(it.ID) || p.Meta.Kind == KindMedia:
		return fmt.Errorf("%w: it is no plan or report", memory.ErrUnusableWork)
	case len(p.Text) > MaxContentBytes || len(p.Comments) > MaxComments:
		return fmt.Errorf("%w: it is longer than can be kept", memory.ErrUnusableWork)
	}
	p.fit() // the other kode may have had other limits
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	if old, err := s.Get(it.ID); err == nil && old.From == "" {
		return nil
	}
	m := p.Meta
	m.ID, m.Name, m.From, m.MediaFile = it.ID, name, textutil.TruncateUTF8(it.Meta.Machine, MaxNameBytes), ""
	if m.From == "" {
		m.From = "another machine"
	}
	if err := s.putLocked(m, p.Text, p.Comments); err != nil {
		if errors.Is(err, errCommentsTooLarge) {
			return fmt.Errorf("%w: %w", memory.ErrUnusableWork, err)
		}
		return err
	}
	return nil
}

// putLocked writes an artifact with one revision, whose comments the agent has been
// given already.
func (s *Store) putLocked(m Meta, text string, comments []Comment) error {
	m.Revision, m.Lines, m.Size = 1, CountLines(text), int64(len(text))
	for i := range comments {
		comments[i].Revision, comments[i].Delivered = 1, true
	}
	commentsData, err := encodeComments(comments, true)
	if err != nil {
		return err
	}
	dir := filepath.Join(s.dir, m.ID)
	if err := os.MkdirAll(filepath.Join(dir, "revisions"), 0o700); err != nil {
		return fmt.Errorf("create artifact: %w", err)
	}
	if err := writeAtomic(filepath.Join(dir, "comments.jsonl"), commentsData); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, "revisions", strconv.Itoa(m.Revision)+".md"), []byte(text)); err != nil {
		return err
	}
	return s.writeMetaLocked(m)
}

// RemovePlan forgets an artifact of another machine.
func (s *Store) RemovePlan(id string) error {
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	if m, err := s.Get(id); err != nil || m.From == "" {
		return nil
	}
	return os.RemoveAll(filepath.Join(s.dir, id))
}

// TakePlans copies the artifacts of a conversation of another machine for the session
// here that goes on with it.
func (s *Store) TakePlans(ctx context.Context, from, session string) error {
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	all, err := s.List(ctx)
	if err != nil {
		return err
	}
	for _, m := range all {
		if m.From == "" || m.SessionID != from {
			continue
		}
		text, err := s.Content(m.ID)
		if err != nil {
			return err
		}
		comments, err := s.Comments(m.ID)
		if err != nil {
			return err
		}
		if m.ID, err = newID(s.now()); err != nil {
			return err
		}
		m.From, m.SessionID = "", session
		if err := s.putLocked(m, text, comments); err != nil {
			return err
		}
	}
	return nil
}
