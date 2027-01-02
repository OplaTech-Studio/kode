package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Sessions is what the page shows and does. cmd/kode has it, from the registry of background
// sessions and the saved conversations. Every id that it is asked about comes from outside.
type Sessions interface {
	// List returns the sessions, those that changed last first.
	List(ctx context.Context) ([]Row, error)
	// Folders are the places where a new session can begin.
	Folders(ctx context.Context) ([]Folder, error)
	// Follow keeps feed as the conversation of a session is, until ctx ends.
	Follow(ctx context.Context, id string, feed *fleet.Feed)
	// Send gives a session a message, which reads it once. now is the id of the session from
	// then on: a saved conversation gets one that runs.
	Send(ctx context.Context, id string, m Message) (now string, err error)
	// Stop ends the turn of a session.
	Stop(ctx context.Context, id string) error
	// Start begins a session and returns its id.
	Start(ctx context.Context, folder string, m Message) (id string, err error)
	// Answer gives a session the answer to a question that it asks. fleet.ErrAnswered says
	// that it is not open any more, or is another one than was shown.
	Answer(ctx context.Context, id, question string, a ui.OutsideAnswer) error
	// Question returns the question that a session currently asks, or fleet.ErrAnswered when it
	// asks none.
	Question(ctx context.Context, id string) (ui.PageQuestion, error)
	// Recap returns what happened in a session since the user last wrote, or in all of it.
	Recap(ctx context.Context, id string, all bool) (Recap, error)
	// Changes are what has changed in the files of a session.
	Changes(ctx context.Context, id string) (Changes, error)
	Rename(ctx context.Context, id, name string) error
	// SetMode gives a session another mode at once, also while it works.
	SetMode(ctx context.Context, id, mode string) error
	// SetModel gives a session another model, for this session only.
	SetModel(ctx context.Context, id, name string) error
	// Offers are the models that a session can have and the commands that work on the page. Without an
	// ID they are those for a new session in folder.
	Offers(ctx context.Context, id, folder string) (Offers, error)
	// End ends a session for good. Its conversation stays saved.
	End(ctx context.Context, id string) error
}

// Row is a session in the list.
type Row struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Place string `json:"place"`          // the folder and the branch
	State string `json:"state"`          // one of the Row constants
	Now   string `json:"now"`            // what it wants, does or has found
	When  int64  `json:"when"`           // of its last change, in milliseconds
	Next  int64  `json:"next,omitempty"` // when it asks a provider again that has refused, if it is known
	Mode  string `json:"mode"`
	Model string `json:"model,omitempty"`
	// Waiting are the messages that it has not read yet.
	Waiting []string `json:"waiting,omitempty"`
	// AsksID is the id of the question that is open now, when it can be answered from the page.
	AsksID string `json:"asksId,omitempty"`
	// CopyFiles is how many changed files wait in a copy of the folder, not yet applied.
	CopyFiles int `json:"copyFiles,omitempty"`
	// Asked is the question that is open.
	Asked string `json:"-"`
	// Name and Wants are what a notification says, which lies on a locked phone: the short name
	// of the session, as Title has much of what the user wrote, and what it wants or that it is
	// done, without a word of a command or of what it found.
	Name  string `json:"-"`
	Wants string `json:"-"`
	// Team is how the team stands that is at work for it, if there is one.
	Team *ui.PageTeam `json:"team,omitempty"`
	// ByTeam says that it waits for the user with what its team waits for, and with nothing else.
	ByTeam bool `json:"byTeam,omitempty"`
	// Only says that it can only be read here, and why.
	Only string `json:"only,omitempty"`
}

const (
	RowAsks  = "asks"
	RowWorks = "works"
	RowDone  = "done"
	RowWrong = "wrong"
)

// Folder is a place for a new session.
type Folder struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Copy bool   `json:"copy,omitempty"` // a session there works in a copy of it
}

// Offers is what the page lists for a session to choose from.
type Offers struct {
	Models   []Offer `json:"models"`
	Commands []Offer `json:"commands"` // those of kode and the skills of the user
}

// Offer is one of them, by its name and with what it says of itself. Takes is what a command has
// behind its name.
type Offer struct {
	Name  string `json:"name"`
	Takes string `json:"takes,omitempty"`
	Does  string `json:"does,omitempty"`
}

// Message is what the user sends from the page.
type Message struct {
	Text   string
	Mode   string // that the session is to have from then on, "" for the one it has
	Images [][]byte
	Model  string // that it is to have, "" for the one it has
	Agreed string // the title of a ConfirmError to which the user has said yes
}

// Changes are what has changed in files.
type Changes struct {
	Summary string         `json:"summary"`
	Files   []ui.PageBlock `json:"files"`
}

// Recap is what happened in a session while the user was away, or in the whole session,
// built from the same story as /recap.
type Recap struct {
	Since   string         `json:"since"`
	All     bool           `json:"all,omitempty"`
	Before  bool           `json:"before,omitempty"`
	Empty   bool           `json:"empty,omitempty"`
	Folder  string         `json:"folder,omitempty"`
	Copy    *RecapCopy     `json:"copy,omitempty"`
	Waits   []RecapWait    `json:"waits,omitempty"`
	Done    []string       `json:"done,omitempty"`
	Failed  []string       `json:"failed,omitempty"`
	Place   []string       `json:"place,omitempty"`
	Refused []RecapRefusal `json:"refused,omitempty"`
	Sandbox bool           `json:"sandbox,omitempty"`
	Figures []string       `json:"figures,omitempty"`
}

// RecapCopy is the state of a session's separate copy relative to the user's folder.
type RecapCopy struct {
	Files   []RecapFile `json:"files,omitempty"`
	Commits int         `json:"commits,omitempty"`
	Applied bool        `json:"applied,omitempty"`
	Note    string      `json:"note,omitempty"`
	More    int         `json:"more,omitempty"`
}

// RecapFile is one changed file with its line counts.
type RecapFile struct {
	Path    string `json:"path"`
	Added   int    `json:"added,omitempty"`
	Deleted int    `json:"deleted,omitempty"`
}

// RecapWait is something that waits for the user before it can go on.
type RecapWait struct {
	Text   string `json:"text"`
	Action string `json:"action,omitempty"` // "goal" or "team"
}

// RecapRefusal is a command or call that was refused, kept whole for the user to read.
type RecapRefusal struct {
	Command string `json:"command"`
	By      string `json:"by,omitempty"`
	Why     string `json:"why,omitempty"`
	Times   int    `json:"times,omitempty"`
	Allow   int    `json:"allow,omitempty"`
	Status  string `json:"status,omitempty"`
}

// ConfirmError is a question that the user has to say yes to first, such as whether they trust a
// folder. The page shows all of it, as a terminal does.
type ConfirmError struct {
	Title string   `json:"title"`
	Asks  string   `json:"asks"`
	Notes []string `json:"notes"`
}

func (e ConfirmError) Error() string { return e.Title + ": " + e.Asks }

// RefusedError is why something was not done, in words for the user.
type RefusedError struct{ Why string }

func (e RefusedError) Error() string { return e.Why }

const (
	listEvery       = 700 * time.Millisecond // how soon a change that another process made shows
	listRarely      = 7                      // looks for one, while nobody sees a page and only a hidden one or a phone waits for news
	maxMessageBytes = 24 << 20               // with the pictures in it, as text
	maxText         = 200 << 10
	maxPictures     = 8
	keptKeys        = 500
)

// watchList tells the pages when the list of the sessions is another one. The sessions are
// processes of their own, and what they write can only be looked at.
func (s *Server) watchList(ctx context.Context) {
	tick := time.NewTicker(listEvery)
	defer tick.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		switch seen, heard := s.wanted(); {
		case seen || heard && n%listRarely == 0:
			s.lookAtList(ctx)
		case !heard:
			s.alerts = alerts{} // what happens meanwhile is no news later
		}
	}
}

// lookAtList looks once.
func (s *Server) lookAtList(ctx context.Context) {
	rows, err := s.opts.Sessions.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.opts.Log("list the sessions: " + err.Error())
		}
		return
	}
	if news := s.alerts.next(rows, time.Now()); len(news) > 0 {
		s.notify(ctx, news)
	}
	body, err := json.Marshal(map[string]any{"sessions": rows})
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if string(body) == string(s.list) {
		return
	}
	s.list = body
	for st := range s.streams {
		s.push(st, event{kind: "list", body: body})
	}
}

// sent remembers what was sent, so that a message which the page sends again, as it has heard
// nothing of the first time, counts once.
type sent struct {
	mu   sync.Mutex
	keys []string // the oldest first
	done map[string]*sentOnce
}

type sentOnce struct {
	over chan struct{} // closed once id and err are there
	id   string
	err  error
}

// once does what goes by key, unless that was done. What failed may be tried again.
func (s *sent) once(ctx context.Context, key string, do func() (string, error)) (string, error) {
	s.mu.Lock()
	if one, ok := s.done[key]; ok {
		s.mu.Unlock()
		select {
		case <-one.over:
			return one.id, one.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	if s.done == nil {
		s.done = map[string]*sentOnce{}
	}
	one := &sentOnce{over: make(chan struct{})}
	s.keys, s.done[key] = append(s.keys, key), one
	if len(s.keys) > keptKeys {
		delete(s.done, s.keys[0])
		s.keys = slices.Delete(s.keys, 0, 1)
	}
	s.mu.Unlock()
	one.id, one.err = do()
	close(one.over)
	if one.err != nil {
		s.mu.Lock()
		if s.done[key] == one {
			delete(s.done, key)
			s.keys = slices.DeleteFunc(s.keys, func(k string) bool { return k == key }) // the next try has a place of its own
		}
		s.mu.Unlock()
	}
	return one.id, one.err
}

type messageBody struct {
	Session string   `json:"session"`
	Folder  string   `json:"folder"`
	Key     string   `json:"key"` // of this message, made by the page
	Text    string   `json:"text"`
	Mode    string   `json:"mode"`
	Images  [][]byte `json:"images"`
	Agreed  string   `json:"agreed"`
	Model   string   `json:"model"`
}

// message reads one, for a session that is there or for a new one.
func (s *Server) message(w http.ResponseWriter, r *http.Request, in *messageBody) bool {
	if !read(w, r, in) {
		return false
	}
	if len(in.Key) < 16 || len(in.Key) > 64 || len(in.Text) > maxText || len(in.Images) > maxPictures || strings.TrimSpace(in.Text) == "" && len(in.Images) == 0 {
		refuse(w, http.StatusBadRequest, "form", "A message needs a text of at most 200 KB, and has room for 8 pictures.")
		return false
	}
	return true
}

func (s *Server) send(w http.ResponseWriter, r *http.Request, _ Device) {
	var in messageBody
	if !s.message(w, r, &in) {
		return
	}
	id, err := s.sent.once(r.Context(), in.Session+" "+in.Key, func() (string, error) {
		return s.opts.Sessions.Send(context.WithoutCancel(r.Context()), in.Session, Message{Text: in.Text, Mode: in.Mode, Images: in.Images, Agreed: in.Agreed, Model: in.Model})
	})
	s.done(w, "send the message", err, map[string]string{"session": id})
}

func (s *Server) begin(w http.ResponseWriter, r *http.Request, _ Device) {
	var in messageBody
	if !s.message(w, r, &in) {
		return
	}
	id, err := s.sent.once(r.Context(), " "+in.Key, func() (string, error) {
		return s.opts.Sessions.Start(context.WithoutCancel(r.Context()), in.Folder, Message{Text: in.Text, Mode: in.Mode, Images: in.Images, Agreed: in.Agreed})
	})
	s.done(w, "start the session", err, map[string]string{"session": id})
}

// answerQuestion takes the answer to what a session asks. One that comes twice from a page
// counts once, and so does one from two devices: the first of them.
func (s *Server) answerQuestion(w http.ResponseWriter, r *http.Request, dev Device) {
	var in struct {
		Session  string
		Question string
		ui.OutsideAnswer
	}
	if !read(w, r, &in) {
		return
	}
	// A No after a Yes is not the same answer, so it must not hear what became of the Yes.
	raw, err := json.Marshal(in)
	if err != nil {
		s.done(w, "answer the question", err, nil)
		return
	}
	_, err = s.sent.once(r.Context(), "answer "+dev.ID+" "+string(raw), func() (string, error) {
		s.answers.RLock()
		defer s.answers.RUnlock()
		// It goes on without the page, but not without kode web: then it is taken back.
		ctx, stop := context.WithCancel(context.WithoutCancel(r.Context()))
		defer stop()
		s.mu.Lock()
		life := s.life
		s.mu.Unlock()
		if life != nil {
			defer context.AfterFunc(life, stop)()
			if err := life.Err(); err != nil {
				return "", err
			}
		}
		return "", s.opts.Sessions.Answer(ctx, in.Session, in.Question, in.OutsideAnswer)
	})
	s.done(w, "answer the question", err, struct{}{})
}

func (s *Server) question(w http.ResponseWriter, r *http.Request, _ Device) {
	q, err := s.opts.Sessions.Question(r.Context(), r.URL.Query().Get("session"))
	s.done(w, "read the question", err, q)
}

func (s *Server) recap(w http.ResponseWriter, r *http.Request, _ Device) {
	q := r.URL.Query()
	recap, err := s.opts.Sessions.Recap(r.Context(), q.Get("session"), q.Get("all") == "1")
	s.done(w, "read the recap", err, recap)
}

func (s *Server) changes(w http.ResponseWriter, r *http.Request, _ Device) {
	changes, err := s.opts.Sessions.Changes(r.Context(), r.URL.Query().Get("session"))
	s.done(w, "list the changes", err, changes)
}

func (s *Server) offers(w http.ResponseWriter, r *http.Request, _ Device) {
	about := r.URL.Query()
	offers, err := s.opts.Sessions.Offers(r.Context(), about.Get("session"), about.Get("folder"))
	s.done(w, "list the models and commands", err, offers)
}

// about reads a request that names a session and does something with it.
func (s *Server) about(what string, do func(ctx context.Context, id, text string) error) func(http.ResponseWriter, *http.Request, Device) {
	return func(w http.ResponseWriter, r *http.Request, _ Device) {
		var in struct{ Session, Text string }
		if read(w, r, &in) {
			s.done(w, what, do(r.Context(), in.Session, in.Text), struct{}{})
		}
	}
}

func (s *Server) folders(w http.ResponseWriter, r *http.Request, _ Device) {
	folders, err := s.opts.Sessions.Folders(r.Context())
	s.done(w, "list the folders", err, map[string]any{"folders": folders})
}

// done answers with v, or with why it was not done.
func (s *Server) done(w http.ResponseWriter, what string, err error, v any) {
	refused, isRefused := errors.AsType[RefusedError](err)
	asks, isQuestion := errors.AsType[ConfirmError](err)
	switch {
	case err == nil:
		answer(w, http.StatusOK, v)
	case isQuestion:
		answer(w, http.StatusConflict, problem{Code: "confirm", Text: asks.Asks, ConfirmError: &asks})
	case isRefused:
		refuse(w, http.StatusConflict, "refused", refused.Why)
	case errors.Is(err, fleet.ErrAnswered):
		refuse(w, http.StatusConflict, "answered", "This was answered elsewhere, or kode does not ask it any more.")
	case errors.Is(err, fleet.ErrNotFound):
		refuse(w, http.StatusNotFound, "gone", "That session is not there any more.")
	default:
		s.failed(w, what, err)
	}
}
