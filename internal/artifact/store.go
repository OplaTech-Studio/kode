// Package artifact keeps kode's artifacts: plans and documents the agent
// writes for the user to read, comment on and (for plans) approve, plus media
// files imported from the workspace. Everything stays on this machine under
// <kode home>/projects/<repo-id>/artifacts/<id>/: meta.json, content.md (or
// the media file), comments.jsonl and revisions/<n>.md, files 0600 and
// directories 0700, each written atomically. Text is stored as written; it is
// made terminal-safe when it is shown.
package artifact

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Kind is what an artifact holds.
type Kind string

const (
	KindPlan  Kind = "plan"
	KindDoc   Kind = "doc"
	KindMedia Kind = "media"
)

// Status is where an artifact stands with the user.
type Status string

const (
	StatusDraft            Status = "draft"
	StatusSubmitted        Status = "submitted"
	StatusApproved         Status = "approved"
	StatusRejected         Status = "rejected"
	StatusChangesRequested Status = "changes_requested"
)

// Authors of a comment.
const (
	AuthorUser  = "user"
	AuthorAgent = "agent"
)

// Size bounds. A store refuses anything larger.
const (
	MaxContentBytes = 1 << 20
	MaxMediaBytes   = 20 << 20
	MaxCommentBytes = 4 << 10
	// MaxQuoteBytes bounds the quoted source a comment keeps.
	MaxQuoteBytes = 512
	MaxNameBytes  = 200
	// MaxComments bounds the comments of one artifact; MaxRevisions its
	// revisions.
	MaxComments  = 500
	MaxRevisions = 200
	// maxMetaBytes and maxCommentsFileBytes bound what is read back.
	maxMetaBytes         = 64 << 10
	maxCommentsFileBytes = MaxComments * (MaxCommentBytes + MaxQuoteBytes + 1024)
)

// ErrNotFound reports an artifact or comment that does not exist.
var ErrNotFound = errors.New("artifact not found")

var errCommentsTooLarge = errors.New("artifact comments exceed the file size limit")

// Meta describes one artifact.
type Meta struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Kind      Kind      `json:"kind"`
	SessionID string    `json:"session_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Status    Status    `json:"status"`
	// From names the machine that an artifact was made on, when it was not this one.
	From string `json:"from,omitempty"`
	// Reason is why a plan was rejected.
	Reason   string `json:"reason,omitempty"`
	Revision int    `json:"revision"`
	// Lines counts the lines of the latest revision; Size is its size in
	// bytes (the media file's for media).
	Lines int   `json:"lines"`
	Size  int64 `json:"size"`
	// MediaFile is the media file's name inside the artifact's directory.
	MediaFile string `json:"media_file,omitempty"`
}

// Comment is a note on a line range of one revision.
type Comment struct {
	ID        string    `json:"id"`
	Revision  int       `json:"revision"`
	LineStart int       `json:"line_start"`
	LineEnd   int       `json:"line_end"`
	Quote     string    `json:"quote,omitempty"`
	Body      string    `json:"body"`
	Author    string    `json:"author"`
	SessionID string    `json:"session_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Resolved  bool      `json:"resolved,omitempty"`
	// Delivered marks a comment the agent has been given.
	Delivered bool `json:"delivered,omitempty"`
}

// Store reads and writes the artifacts of one project. A change holds a lock that other kode
// processes take too, see hold.
type Store struct {
	dir string
	now func() time.Time

	mu      sync.Mutex
	session func() string
}

// NewStore keeps artifacts under dir (created on the first write).
func NewStore(dir string) *Store {
	return &Store{dir: dir, now: time.Now}
}

// SetClock replaces the clock that stamps CreatedAt/UpdatedAt (tests).
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// SetSession names the session new artifacts belong to; Write looks for an
// artifact of the same name in that session to add a revision to.
func (s *Store) SetSession(fn func() string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session = fn
}

// hold takes the store for a change, from the first read to the last write of it: against
// other goroutines, and against other kode processes in the same project.
func (s *Store) hold() (release func(), err error) {
	s.mu.Lock()
	unlock, err := config.LockFile(filepath.Join(s.dir, "store"))
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		unlock()
		s.mu.Unlock()
	}, nil
}

// Dir is where the artifacts live.
func (s *Store) Dir() string { return s.dir }

func (s *Store) sessionID() string {
	if s.session == nil {
		return ""
	}
	return s.session()
}

// List returns every artifact, newest first, media after the documents.
func (s *Store) List(ctx context.Context) ([]Meta, error) {
	return s.list(ctx.Err)
}

// list reads every meta.json, calling stop between artifacts.
func (s *Store) list(stop func() error) ([]Meta, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list artifacts: %w", err)
	}
	var out []Meta
	for _, e := range entries {
		if err := stop(); err != nil {
			return nil, err
		}
		if !e.IsDir() || !validID(e.Name()) {
			continue
		}
		m, err := s.readMeta(e.Name())
		if err != nil {
			// A half-written or foreign directory is not an artifact.
			continue
		}
		out = append(out, m)
	}
	slices.SortStableFunc(out, func(a, b Meta) int {
		if am, bm := a.Kind == KindMedia, b.Kind == KindMedia; am != bm {
			if am {
				return 1
			}
			return -1
		}
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), cmp.Compare(b.ID, a.ID))
	})
	return out, nil
}

// Get returns the artifact with id.
func (s *Store) Get(id string) (Meta, error) {
	if !validID(id) {
		return Meta{}, ErrNotFound
	}
	return s.readMeta(id)
}

// Find returns the newest artifact named name, preferring the current
// session's.
func (s *Store) Find(ctx context.Context, name string) (Meta, error) {
	all, err := s.List(ctx)
	if err != nil {
		return Meta{}, err
	}
	s.mu.Lock()
	sid := s.sessionID()
	s.mu.Unlock()
	var found *Meta
	for i := range all {
		if all[i].Name != name {
			continue
		}
		if sid != "" && all[i].SessionID == sid {
			return all[i], nil
		}
		if found == nil {
			found = &all[i]
		}
	}
	if found == nil {
		return Meta{}, fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	return *found, nil
}

// Content returns the latest revision's text.
func (s *Store) Content(id string) (string, error) {
	m, err := s.Get(id)
	if err != nil {
		return "", err
	}
	return s.Revision(id, m.Revision)
}

// Revision returns the text of revision n.
func (s *Store) Revision(id string, n int) (string, error) {
	if !validID(id) || n <= 0 {
		return "", ErrNotFound
	}
	b, err := readBounded(filepath.Join(s.dir, id, "revisions", strconv.Itoa(n)+".md"), MaxContentBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	}
	return string(b), err
}

// MediaPath is the file of a media artifact.
func (s *Store) MediaPath(id string) (string, error) {
	m, err := s.Get(id)
	if err != nil {
		return "", err
	}
	if m.Kind != KindMedia || m.MediaFile == "" {
		return "", fmt.Errorf("artifact %q is not media", m.Name)
	}
	return filepath.Join(s.dir, id, m.MediaFile), nil
}

// ParseKind accepts plan or doc ("" is doc).
func ParseKind(s string) (Kind, error) {
	switch Kind(strings.TrimSpace(s)) {
	case "", KindDoc:
		return KindDoc, nil
	case KindPlan:
		return KindPlan, nil
	case KindMedia:
		return KindMedia, nil
	}
	return "", fmt.Errorf("unknown artifact kind %q (plan, doc or media)", s)
}

// Write stores content as a new artifact, or as the next revision of the
// session's artifact of the same name. Content equal to the latest revision
// adds nothing. A new revision of a plan is a draft again.
func (s *Store) Write(kind Kind, name, content string) (Meta, error) {
	if kind != KindPlan && kind != KindDoc {
		return Meta{}, fmt.Errorf("artifact kind must be plan or doc, not %q", kind)
	}
	name, err := checkName(name)
	if err != nil {
		return Meta{}, err
	}
	if len(content) > MaxContentBytes {
		return Meta{}, fmt.Errorf("artifact content is %d bytes; the limit is %d", len(content), MaxContentBytes)
	}
	if !utf8.ValidString(content) {
		return Meta{}, errors.New("artifact content is not valid UTF-8")
	}

	release, err := s.hold()
	if err != nil {
		return Meta{}, fmt.Errorf("create artifact: %w", err)
	}
	defer release()
	now := s.now()
	m, found, err := s.findSessionLocked(name)
	if err != nil {
		return Meta{}, err
	}
	if found {
		if m.Kind == KindMedia {
			return Meta{}, fmt.Errorf("artifact %q is media; pick another name", name)
		}
		return s.reviseLocked(m, kind, content, now)
	}
	id, err := newID(now)
	if err != nil {
		return Meta{}, err
	}
	m = Meta{ID: id, Name: name, SessionID: s.sessionID(), CreatedAt: now}
	if err := os.MkdirAll(filepath.Join(s.dir, id, "revisions"), 0o700); err != nil {
		return Meta{}, fmt.Errorf("create artifact: %w", err)
	}
	return s.reviseLocked(m, kind, content, now)
}

// Revise stores content as the next revision of artifact id, whatever
// session wrote it (the user's own edit, say).
func (s *Store) Revise(id, content string) (Meta, error) {
	if len(content) > MaxContentBytes || !utf8.ValidString(content) {
		return Meta{}, fmt.Errorf("artifact content must be valid UTF-8 of at most %d bytes", MaxContentBytes)
	}
	release, err := s.hold()
	if err != nil {
		return Meta{}, err
	}
	defer release()
	m, err := s.own(id)
	if err != nil {
		return Meta{}, err
	}
	if m.Kind == KindMedia {
		return Meta{}, errors.New("media artifacts have no text to revise")
	}
	return s.reviseLocked(m, m.Kind, content, s.now())
}

// reviseLocked writes content as revision m.Revision+1 (the first for a new
// m); content equal to the latest revision adds nothing.
func (s *Store) reviseLocked(m Meta, kind Kind, content string, now time.Time) (Meta, error) {
	if m.Revision > 0 {
		prev, err := s.Revision(m.ID, m.Revision)
		if err != nil {
			return Meta{}, err
		}
		if prev == content && m.Kind == kind {
			return m, nil
		}
		if m.Revision >= MaxRevisions {
			return Meta{}, fmt.Errorf("artifact %q has %d revisions, the limit", m.Name, MaxRevisions)
		}
	}
	m.Revision++
	m.Kind, m.Status, m.Reason, m.UpdatedAt = kind, StatusDraft, "", now
	m.Lines, m.Size = CountLines(content), int64(len(content))
	dir := filepath.Join(s.dir, m.ID)
	if err := writeAtomic(filepath.Join(dir, "revisions", strconv.Itoa(m.Revision)+".md"), []byte(content)); err != nil {
		return Meta{}, err
	}
	if err := writeAtomic(filepath.Join(dir, "content.md"), []byte(content)); err != nil {
		return Meta{}, err
	}
	return m, s.writeMetaLocked(m)
}

// ImportMedia copies at most MaxMediaBytes from src into a new media
// artifact named name.
func (s *Store) ImportMedia(name string, src io.Reader) (Meta, error) {
	name, err := checkName(name)
	if err != nil {
		return Meta{}, err
	}
	data, err := io.ReadAll(io.LimitReader(src, MaxMediaBytes+1))
	if err != nil {
		return Meta{}, fmt.Errorf("read media: %w", err)
	}
	if len(data) > MaxMediaBytes {
		return Meta{}, fmt.Errorf("media is larger than %d bytes", MaxMediaBytes)
	}
	release, err := s.hold()
	if err != nil {
		return Meta{}, fmt.Errorf("create artifact: %w", err)
	}
	defer release()
	now := s.now()
	id, err := newID(now)
	if err != nil {
		return Meta{}, err
	}
	m := Meta{
		ID: id, Name: name, Kind: KindMedia, SessionID: s.sessionID(),
		CreatedAt: now, UpdatedAt: now, Status: StatusDraft, Revision: 1,
		Size: int64(len(data)), MediaFile: "media" + mediaExt(name),
	}
	dir := filepath.Join(s.dir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Meta{}, fmt.Errorf("create artifact: %w", err)
	}
	if err := writeAtomic(filepath.Join(dir, m.MediaFile), data); err != nil {
		return Meta{}, err
	}
	return m, s.writeMetaLocked(m)
}

// SetStatus records the user's decision on an artifact.
func (s *Store) SetStatus(id string, status Status, reason string) (Meta, error) {
	switch status {
	case StatusDraft, StatusSubmitted, StatusApproved, StatusRejected, StatusChangesRequested:
	default:
		return Meta{}, fmt.Errorf("unknown artifact status %q", status)
	}
	release, err := s.hold()
	if err != nil {
		return Meta{}, err
	}
	defer release()
	m, err := s.own(id)
	if err != nil {
		return Meta{}, err
	}
	m.Status, m.Reason, m.UpdatedAt = status, textutil.TruncateUTF8(reason, MaxCommentBytes), s.now()
	return m, s.writeMetaLocked(m)
}

// Comment adds c to artifact id and returns it with its ID and time. A zero
// Revision means the latest; the line range must lie inside that revision.
func (s *Store) Comment(id string, c Comment) (Comment, error) {
	c.Body = strings.TrimSpace(c.Body)
	switch {
	case c.Body == "":
		return Comment{}, errors.New("comment is empty")
	case len(c.Body) > MaxCommentBytes:
		return Comment{}, fmt.Errorf("comment is %d bytes; the limit is %d", len(c.Body), MaxCommentBytes)
	case !utf8.ValidString(c.Body) || !utf8.ValidString(c.Quote):
		return Comment{}, errors.New("comment is not valid UTF-8")
	}
	if c.Author != AuthorAgent {
		c.Author = AuthorUser
	}
	release, err := s.hold()
	if err != nil {
		return Comment{}, err
	}
	defer release()
	m, err := s.own(id)
	if err != nil {
		return Comment{}, err
	}
	if m.Kind == KindMedia {
		return Comment{}, errors.New("media artifacts take no comments")
	}
	if c.Revision <= 0 {
		c.Revision = m.Revision
	}
	text, err := s.Revision(id, c.Revision)
	if err != nil {
		return Comment{}, err
	}
	lines := strings.Split(text, "\n")
	if c.LineEnd < c.LineStart {
		c.LineStart, c.LineEnd = c.LineEnd, c.LineStart
	}
	if c.LineStart < 1 || c.LineEnd > len(lines) {
		return Comment{}, fmt.Errorf("lines %d-%d are outside revision %d (%d lines)", c.LineStart, c.LineEnd, c.Revision, len(lines))
	}
	if c.Quote == "" {
		c.Quote = strings.Join(lines[c.LineStart-1:c.LineEnd], "\n")
	}
	c.Quote = textutil.TruncateUTF8(c.Quote, MaxQuoteBytes)
	all, err := s.Comments(id)
	if err != nil {
		return Comment{}, err
	}
	if len(all) >= MaxComments {
		return Comment{}, fmt.Errorf("artifact %q has %d comments, the limit", m.Name, MaxComments)
	}
	if c.ID, err = randomHex(6); err != nil {
		return Comment{}, err
	}
	if c.SessionID == "" {
		c.SessionID = s.sessionID()
	}
	c.CreatedAt, c.Resolved, c.Delivered = s.now(), false, false
	return c, s.writeCheckedCommentsLocked(id, append(all, c))
}

// Comments returns the comments of artifact id, oldest first.
func (s *Store) Comments(id string) ([]Comment, error) {
	if !validID(id) {
		return nil, ErrNotFound
	}
	b, err := readBounded(filepath.Join(s.dir, id, "comments.jsonl"), maxCommentsFileBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Comment
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), maxCommentsFileBytes)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var c Comment
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			return nil, fmt.Errorf("read comments: %w", err)
		}
		out = append(out, c)
	}
	return out, sc.Err()
}

// UpdateComment changes comment cid's body (when body is not nil) and its
// resolved state (when resolved is not nil). An edited comment is delivered
// again.
func (s *Store) UpdateComment(id, cid string, body *string, resolved *bool) error {
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	if _, err := s.own(id); err != nil {
		return err
	}
	all, err := s.Comments(id)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(c Comment) bool { return c.ID == cid })
	if i < 0 {
		return ErrNotFound
	}
	if body != nil {
		b := strings.TrimSpace(*body)
		if b == "" || len(b) > MaxCommentBytes || !utf8.ValidString(b) {
			return fmt.Errorf("a comment holds 1 to %d bytes of text", MaxCommentBytes)
		}
		all[i].Body, all[i].Delivered = b, false
		if sid := s.sessionID(); sid != "" {
			all[i].SessionID = sid
		}
	}
	if resolved != nil {
		all[i].Resolved = *resolved
	}
	if body != nil {
		return s.writeCheckedCommentsLocked(id, all)
	}
	return s.writeCommentsLocked(id, all)
}

// DeleteComment removes comment cid.
func (s *Store) DeleteComment(id, cid string) error {
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	if _, err := s.own(id); err != nil {
		return err
	}
	all, err := s.Comments(id)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(c Comment) bool { return c.ID == cid })
	if i < 0 {
		return ErrNotFound
	}
	return s.writeCommentsLocked(id, slices.Delete(all, i, i+1))
}

// Open returns the unresolved comments of id the agent has not been given.
func (s *Store) Open(id string) ([]Comment, error) {
	all, err := s.Comments(id)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(c Comment) bool { return c.Resolved || c.Delivered || c.Author != AuthorUser }), nil
}

// MarkDelivered marks comments cids of id as given to the agent.
func (s *Store) MarkDelivered(id string, cids []string) error {
	if len(cids) == 0 {
		return nil
	}
	release, err := s.hold()
	if err != nil {
		return err
	}
	defer release()
	return s.markDeliveredLocked(id, cids)
}

func (s *Store) markDeliveredLocked(id string, cids []string) error {
	all, err := s.Comments(id)
	if err != nil {
		return err
	}
	for i := range all {
		if slices.Contains(cids, all[i].ID) {
			all[i].Delivered = true
		}
	}
	return s.writeCommentsLocked(id, all)
}

// Pending is an artifact with comments the agent has not been given.
type Pending struct {
	Meta     Meta
	Comments []Comment
}

// Undelivered returns every artifact with open comments for this session that
// the agent has not been given yet.
func (s *Store) Undelivered(ctx context.Context) ([]Pending, error) {
	s.mu.Lock()
	sid := s.sessionID()
	s.mu.Unlock()
	return s.undeliveredLocked(ctx, sid)
}

func (s *Store) undeliveredLocked(ctx context.Context, sid string) ([]Pending, error) {
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []Pending
	var errs []error
	for _, m := range all {
		if m.Kind == KindMedia {
			continue
		}
		open, err := s.Open(m.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("artifact %q: %w", m.Name, err))
			continue
		}
		if sid != "" {
			open = slices.DeleteFunc(open, func(c Comment) bool {
				target := cmp.Or(c.SessionID, m.SessionID)
				return target != "" && target != sid
			})
		}
		if len(open) > 0 {
			out = append(out, Pending{Meta: m, Comments: open})
		}
	}
	return out, errors.Join(errs...)
}

// maxContextBlockBytes bounds the comments one message carries.
const maxContextBlockBytes = 16 << 10

type commentMark struct {
	id   string
	cids []string
}

func commentIDs(comments []Comment) []string {
	ids := make([]string, len(comments))
	for i, c := range comments {
		ids[i] = c.ID
	}
	return ids
}

func (s *Store) markBatchLocked(marks []commentMark) error {
	var errs []error
	for _, m := range marks {
		if err := s.markDeliveredLocked(m.id, m.cids); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// TakeContextBlock returns the block that gives the agent the comments it has
// not seen, and how many it holds, and marks them delivered under the store
// lock. When keep is given, comments are marked delivered only after keep
// reports that the block was durably kept. It is "" when there are none.
// Comments beyond the size of one message wait for the next.
func (s *Store) TakeContextBlock(ctx context.Context, keep ...func(block string) bool) (block string, taken int, err error) {
	release, err := s.hold()
	if err != nil {
		return "", 0, err
	}
	defer release()
	pending, readErr := s.undeliveredLocked(ctx, s.sessionID())
	if len(pending) == 0 {
		return "", 0, readErr
	}
	var save func(string) bool
	if len(keep) > 0 {
		save = keep[0]
	}
	var b strings.Builder
	b.WriteString("The user commented on artifacts (artifact_read shows them in full):")
	waiting := 0
	var marks []commentMark
	for _, p := range pending {
		text, n := firstComments(p.Meta, p.Comments, maxContextBlockBytes-b.Len(), taken == 0)
		waiting += len(p.Comments) - n
		if n == 0 {
			continue
		}
		ids := commentIDs(p.Comments[:n])
		if save != nil {
			marks = append(marks, commentMark{id: p.Meta.ID, cids: ids})
		} else if err := s.markDeliveredLocked(p.Meta.ID, ids); err != nil {
			if taken == 0 {
				return "", 0, errors.Join(readErr, err)
			}
			waiting += n // the next message tries again; those before are marked and must go out
			continue
		}
		b.WriteString("\n" + text)
		taken += n
	}
	if waiting > 0 {
		fmt.Fprintf(&b, "\n(%d more comments come with the next messages)", waiting)
	}
	block = ui.ContextBlock("artifact_comments", b.String())
	if save != nil {
		if !save(block) {
			return "", 0, readErr
		}
		return block, taken, errors.Join(readErr, s.markBatchLocked(marks))
	}
	return block, taken, readErr
}

// firstComments formats as many comments as fit into maxBytes, and with atLeastOne
// the first in any case, and returns how many.
func firstComments(m Meta, comments []Comment, maxBytes int, atLeastOne bool) (text string, n int) {
	for n < len(comments) {
		longer := FormatComments(m, comments[:n+1])
		if len(longer) > maxBytes && (n > 0 || !atLeastOne) {
			break
		}
		text, n = longer, n+1
	}
	return text, n
}

// FormatComments lists comments for the agent: line refs, the quoted
// source and the comment, one entry each.
func FormatComments(m Meta, comments []Comment) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Comments on %s %q (revision %d):", m.Kind, m.Name, m.Revision)
	for _, c := range comments {
		ref := "line " + strconv.Itoa(c.LineStart)
		if c.LineEnd > c.LineStart {
			ref = fmt.Sprintf("lines %d-%d", c.LineStart, c.LineEnd)
		}
		if c.Revision != m.Revision {
			ref += fmt.Sprintf(" of revision %d", c.Revision)
		}
		quote := strings.Join(strings.Fields(c.Quote), " ")
		fmt.Fprintf(&b, "\n- %s: %q\n  %s", ref, textutil.TruncateUTF8(quote, 160), strings.ReplaceAll(c.Body, "\n", "\n  "))
	}
	return b.String()
}

// CountLines counts the lines of text as an editor numbers them.
func CountLines(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(text, "\n"), "\n") + 1
}

func (s *Store) findSessionLocked(name string) (Meta, bool, error) {
	all, err := s.list(func() error { return nil })
	if err != nil {
		return Meta{}, false, err
	}
	sid := s.sessionID()
	for _, m := range all {
		if m.Name == name && m.SessionID == sid {
			return m, true, nil
		}
	}
	return Meta{}, false, nil
}

func (s *Store) readMeta(id string) (Meta, error) {
	b, err := readBounded(filepath.Join(s.dir, id, "meta.json"), maxMetaBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return Meta{}, ErrNotFound
	}
	if err != nil {
		return Meta{}, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return Meta{}, fmt.Errorf("read artifact %s: %w", id, err)
	}
	if m.ID != id {
		return Meta{}, fmt.Errorf("artifact %s: meta names %q", id, m.ID)
	}
	return m, nil
}

func (s *Store) writeMetaLocked(m Meta) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.dir, m.ID, "meta.json"), append(b, '\n'))
}

func encodeComments(all []Comment, reserveFlags bool) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	extra := 0
	for _, c := range all {
		if err := enc.Encode(c); err != nil {
			return nil, err
		}
		if reserveFlags {
			if !c.Resolved {
				extra += len(`,"resolved":true`)
			}
			if !c.Delivered {
				extra += len(`,"delivered":true`)
			}
		}
	}
	if b.Len()+extra > maxCommentsFileBytes {
		return nil, fmt.Errorf("%w (%d bytes; limit %d)", errCommentsTooLarge, b.Len()+extra, maxCommentsFileBytes)
	}
	return b.Bytes(), nil
}

func (s *Store) writeCheckedCommentsLocked(id string, all []Comment) error {
	data, err := encodeComments(all, true)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.dir, id, "comments.jsonl"), data)
}

func (s *Store) writeCommentsLocked(id string, all []Comment) error {
	data, err := encodeComments(all, false)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.dir, id, "comments.jsonl"), data)
}

// checkName trims name and refuses what cannot be one: empty, too long, or
// holding a path separator, NUL or a line break. Other characters are kept
// and made safe when shown.
func checkName(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return "", errors.New("artifact name is empty: pass name, for example \"notes.md\"")
	case len(name) > MaxNameBytes:
		return "", fmt.Errorf("artifact name is longer than %d bytes", MaxNameBytes)
	case !utf8.ValidString(name):
		return "", errors.New("artifact name is not valid UTF-8")
	case strings.ContainsAny(name, "/\\\x00\n\r"):
		return "", errors.New("artifact name may not contain /, \\, NUL or line breaks")
	}
	return name, nil
}

// mediaExt keeps a short alphanumeric extension of name, or ".bin".
func mediaExt(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if len(ext) < 2 || len(ext) > 9 || strings.Trim(ext[1:], "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
		return ".bin"
	}
	return ext
}

// newID is 12 hex digits of milliseconds then 8 random ones, so IDs sort by
// creation time.
func newID(now time.Time) (string, error) {
	r, err := randomHex(4)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%012x", now.UnixMilli()&0xffffffffffff) + r, nil
}

func validID(id string) bool {
	if len(id) != 20 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// readBounded reads a regular file of at most limit bytes without following
// a symlink.
const noFollow = syscall.O_NOFOLLOW

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), limit)
	}
	return b, nil
}

// writeAtomic replaces path with data, and makes the directory it is in.
func writeAtomic(path string, data []byte) error {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = config.AtomicWriteFile(path, data, 0o600)
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}
