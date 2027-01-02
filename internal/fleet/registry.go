// Package fleet keeps the background sessions of kode: the registry in
// ~/.kode/fleet.db that every kode process of the user shares, the lease that
// says which process runs a session, and the socket on which a terminal attaches
// to it. Each session is a process of its own, so there is no other process that
// has to be alive.
package fleet

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// State is what a session is doing for the user. Whether its process runs is
// something else, see Session.Alive.
type State string

const (
	Queued     State = "queued"      // waits for others to finish their turn
	Working    State = "working"     // in a turn
	NeedsInput State = "needs_input" // cannot go on without the user
	Idle       State = "idle"        // has not been asked anything yet
	Completed  State = "completed"   // its last turn ended well
	Failed     State = "failed"      // its last turn ended in an error
	Stopped    State = "stopped"     // stopped by the user, or its process died in a turn
)

// What a session that needs input waits for, and the last one a session at work.
const (
	WaitQuestion   = "question"
	WaitPermission = "permission"
	WaitLimit      = "limit"
	// WaitBlocked is what a part of its work waits for, while the rest goes on.
	WaitBlocked = "blocked"
	// WaitProvider is what a session at work waits for while the provider of its model refuses it.
	WaitProvider = "provider"
)

var (
	ErrNotFound = errors.New("no such background session")
	// ErrAmbiguous is returned for a selector that several sessions match.
	ErrAmbiguous = errors.New("several background sessions match")
	// ErrAnswered is returned for an answer to a question that is not open any
	// more.
	ErrAnswered = errors.New("that question was answered already")
	// ErrAnswerWaits is the one while the session has not taken that answer, which may be
	// taken back yet.
	ErrAnswerWaits = fmt.Errorf("%w, and the session has not taken the answer yet", ErrAnswered)
)

// Usage is what a session has used so far, over all of its processes.
type Usage struct {
	Steps             int     `json:"steps"`
	InputTokens       int     `json:"input_tokens"`
	CachedInputTokens int     `json:"cached_input_tokens"`
	OutputTokens      int     `json:"output_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	HasCost           bool    `json:"has_cost"`
}

// Limits end a turn once they are reached; 0 is no limit. Steps and Time count
// one turn, the others the whole session.
type Limits struct {
	Steps        int           `json:"steps,omitempty"`
	InputTokens  int           `json:"input_tokens,omitempty"`
	OutputTokens int           `json:"output_tokens,omitempty"`
	CostUSD      float64       `json:"cost_usd,omitempty"`
	Time         time.Duration `json:"time,omitempty"`
}

// Option is an answer that a question offers.
type Option struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// QuestionPart is one of the things a Question asks.
type QuestionPart struct {
	Header  string   `json:"header,omitempty"`
	Text    string   `json:"text"`
	Options []Option `json:"options,omitempty"`
	Multi   bool     `json:"multi,omitempty"`
}

// Question is what the agent asked with ask_user. ID tells it from one asked
// before or after it.
type Question struct {
	ID    string         `json:"id"`
	Parts []QuestionPart `json:"parts"`
}

// Session is a row of the registry. The process that has the lease writes what
// the session does; name, pin and position belong to the user.
type Session struct {
	ID string
	// SessionID is the id of its transcript, which --resume takes.
	SessionID string
	Name      string
	Prompt    string // the beginning of its first message
	// Origin is the directory it was started for and CWD where it works. They
	// differ once it has a worktree of its own.
	Origin, CWD      string
	Worktree, Branch string

	State   State
	Waiting string // one of the Wait constants, "" for nothing
	// InTurn is set from the start of a turn to its end. Without a live process
	// the turn was cut short.
	InTurn   bool
	Summary  string // one line: what it does, asks or found
	Result   string // its last answer
	Question *Question
	// AsksFor is the id of the question or approval that is open, "" for none.
	AsksFor string
	Since   time.Time // when it came into State

	Model, Provider, Effort string
	Mode                    string
	// Unwatched records that the user agreed to auto mode without watching.
	Unwatched bool
	Usage     Usage
	Limits    Limits
	// Launch is how kode was started, for the next process of the session. Only
	// cmd/kode reads it.
	Launch json.RawMessage

	Pinned   bool
	Position int64
	Created  time.Time
	Updated  time.Time
	// PID and Birth name the process that was up last, and only together: Birth
	// is when it began, as its number may belong to another one by now.
	PID        int
	Birth      string
	Started    time.Time // when a process was started that is not up yet
	AttachedBy string    // the terminal that shows it, "" for none

	// Alive is whether a process has the lease. It is asked for with every read
	// and not stored. The process may not be up yet, see Starting.
	Alive bool
	// CutOff is whether the process has ended although there was something to go on with, and
	// the user had not stopped it. The next process goes on. It is not stored either.
	CutOff bool

	socket, key string
}

// startGrace is how long a process that was started may take to get the lease.
const startGrace = 20 * time.Second

// Starting reports whether a process was started that is not up yet, whether or
// not it has the lease already. Nobody knows until then which process it is.
func (s Session) Starting(now time.Time) bool {
	return (!s.Alive || s.PID == 0 || s.socket == "") && !s.Started.IsZero() && now.Sub(s.Started) < startGrace
}

// AtWork reports whether there is something to go on with for who comes after the process that wrote r:
// a turn, work beside the conversation, or a question of either.
func (r Report) AtWork() bool {
	return r.InTurn || r.State == Working || r.State == NeedsInput && r.Waiting != WaitLimit
}

// AtWork is that of the last report.
func (s Session) AtWork() bool {
	return Report{State: s.State, Waiting: s.Waiting, InTurn: s.InTurn}.AtWork()
}

// honest is s as it is: one that was in a turn when its process ended does not
// work or wait any more, whatever that process wrote last. It says what it stands still at, and
// what helps, as nothing else starts a process by itself.
func (s Session) honest(now time.Time) Session {
	if s.Alive || !s.AtWork() && s.State != Queued || s.Starting(now) {
		return s
	}
	s.CutOff = true
	if s.State == Failed { // and the summary says why
		return s
	}
	const opened = "; it goes on when you open it"
	if s.State == Working && !s.InTurn {
		s.Summary = "its process ended" + opened + ": " + s.Summary
	} else {
		doing := map[State]string{Queued: " before it could begin", NeedsInput: " while it waited for you"}[s.State]
		s.Summary = "its process ended" + cmp.Or(doing, " in the middle of a turn") + opened
	}
	s.State, s.Waiting, s.Question, s.AsksFor = Stopped, "", nil, ""
	return s
}

// Message is something the user sent to a session from outside of it.
type Message struct {
	// Resume asks for the rest of a turn that was cut off, instead of a new one.
	Resume bool
	Text   string
	Images []llm.Image
	// QuestionID names the question that Text answers.
	QuestionID string

	row int64 // of the inbox, when it was taken from there
}

// Store is the registry. Nothing is opened before it is used.
type Store struct {
	db   *sqlite.LazyDB
	dir  string // of the files that belong to one session each
	path string
	now  func() time.Time

	protect sync.Once
}

// Open returns the registry of the kode home directory.
func Open(homeDir string) *Store {
	path := filepath.Join(homeDir, "fleet.db")
	return &Store{db: sqlite.NewLazy(path, Migrations()), path: path, dir: filepath.Join(homeDir, "fleet"), now: time.Now}
}

func (s *Store) Close() error { return s.db.Close() }

// open returns the database. Only the user may read it, whatever the mode of the
// directory it is in: who knows the key of a session can type into it.
func (s *Store) open(ctx context.Context) (*sql.DB, error) {
	s.protect.Do(func() {
		_ = os.MkdirAll(filepath.Dir(s.path), 0o700)
		if f, err := os.OpenFile(s.path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
			_ = f.Chmod(0o600) // its log files get the same mode
			_ = f.Close()
		} // SQLite says what is wrong
	})
	return s.db.DB(ctx)
}

// Empty reports whether no session was ever in the background, without creating
// the registry.
func (s *Store) Empty() bool {
	_, err := os.Stat(s.path)
	return errors.Is(err, fs.ErrNotExist)
}

// Dir is where the files of session id are: its log and, if the path is short
// enough, its socket. The lease is a lock on the directory itself.
func (s *Store) Dir(id string) string { return filepath.Join(s.dir, id) }

// Hold takes the lease of session id, which the end of the process gives back
// too. A process that has it may write the transcript. config.ErrLocked means
// that another one does. Whatever the registry says of the process before is
// forgotten.
func (s *Store) Hold(ctx context.Context, id string) (release func(), err error) {
	dir := s.Dir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create directory of session %s: %w", id, err)
	}
	// Whoever asks whether the lease is free has it for a moment.
	for range 50 {
		release, err = config.TryLockDir(dir)
		if err == nil {
			if err = s.forgetProcess(ctx, id); err != nil {
				release()
				return nil, err
			}
			return release, nil
		}
		if !errors.Is(err, config.ErrLocked) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil, err
}

func (s *Store) forgetProcess(ctx context.Context, id string) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	var socket string
	if err := db.QueryRowContext(ctx, `SELECT socket FROM sessions WHERE id = ?;`, id).Scan(&socket); err == nil {
		removeSocket(socket)
	}
	if _, err := db.ExecContext(ctx, `UPDATE sessions SET pid = 0, birth = '', socket = '', key = '', attached_by = '',
		slot = 0, queued_at = 0 WHERE id = ?;`, id); err != nil {
		return fmt.Errorf("take over background session %s: %w", id, err)
	}
	return nil
}

func (s *Store) held(id string) bool { return config.IsLocked(s.Dir(id)) }

const columns = `id, session_id, name, prompt, origin, cwd, worktree, branch,
	state, waiting, in_turn, summary, result, question, question_id, since,
	model, provider, effort, mode, unwatched, usage, limits, launch,
	pinned, position, created, updated, pid, birth, started, attached_by, socket, key`

func scanSession(row interface{ Scan(dest ...any) error }) (Session, error) {
	var s Session
	var question, usage, limits, launch string
	var since, created, updated, started int64
	err := row.Scan(&s.ID, &s.SessionID, &s.Name, &s.Prompt, &s.Origin, &s.CWD, &s.Worktree, &s.Branch,
		&s.State, &s.Waiting, &s.InTurn, &s.Summary, &s.Result, &question, &s.AsksFor, &since,
		&s.Model, &s.Provider, &s.Effort, &s.Mode, &s.Unwatched, &usage, &limits, &launch,
		&s.Pinned, &s.Position, &created, &updated, &s.PID, &s.Birth, &started, &s.AttachedBy, &s.socket, &s.key)
	if err != nil {
		return Session{}, err
	}
	s.Since, s.Created, s.Updated, s.Started = fromMillis(since), fromMillis(created), fromMillis(updated), fromMillis(started)
	s.Launch = json.RawMessage(launch)
	err = errors.Join(json.Unmarshal([]byte(usage), &s.Usage), json.Unmarshal([]byte(limits), &s.Limits))
	if question != "" {
		err = errors.Join(err, json.Unmarshal([]byte(question), &s.Question))
	}
	if err != nil {
		return Session{}, fmt.Errorf("read background session %s: %w", s.ID, err)
	}
	return s, nil
}

func toMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func encode(v any) string {
	raw, _ := json.Marshal(v) // plain structs always encode
	return string(raw)
}

// Create adds a session together with the first message for it, if there is one.
func (s *Store) Create(ctx context.Context, n Session, first *Message) error {
	now := s.now()
	n.Created, n.Updated, n.Since = now, now, now
	return s.change(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, session_id, name, prompt, origin, cwd, worktree, branch,
			state, summary, since, model, provider, effort, mode, unwatched, usage, limits, launch, position, created, updated)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			n.ID, n.SessionID, n.Name, n.Prompt, n.Origin, n.CWD, n.Worktree, n.Branch,
			n.State, n.Summary, toMillis(now), n.Model, n.Provider, n.Effort, n.Mode, n.Unwatched,
			encode(n.Usage), encode(n.Limits), string(n.Launch), -now.UnixMilli(), toMillis(now), toMillis(now),
		); err != nil {
			return fmt.Errorf("add background session: %w", err)
		}
		detail := "mode " + n.Mode
		if n.Unwatched {
			detail += ", which the user agreed to without watching"
		}
		if err := s.note(ctx, tx, n.ID, "created", detail); err != nil {
			return err
		}
		if first == nil {
			return nil
		}
		return s.enqueue(ctx, tx, n.ID, *first)
	})
}

// change runs do in a transaction.
func (s *Store) change(ctx context.Context, do func(tx *sql.Tx) error) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("change background sessions: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// List returns every session, each as it is now: the pinned ones first, then in
// the user's order, which begins as newest first.
func (s *Store) List(ctx context.Context) ([]Session, error) {
	return s.query(ctx, `SELECT `+columns+` FROM sessions ORDER BY pinned DESC, position, id;`)
}

func (s *Store) query(ctx context.Context, stmt string, args ...any) ([]Session, error) {
	if s.Empty() {
		return nil, nil
	}
	db, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("list background sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Session
	for rows.Next() {
		n, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		n.Alive = s.held(n.ID)
		out = append(out, n.honest(s.now()))
	}
	return out, rows.Err()
}

// Find returns the session with that id, that name, or an id that begins so.
func (s *Store) Find(ctx context.Context, selector string) (Session, error) {
	all, err := s.List(ctx)
	if err != nil {
		return Session{}, err
	}
	selector = strings.TrimSpace(selector)
	for _, matches := range []func(Session) bool{
		func(n Session) bool { return n.ID == selector },
		func(n Session) bool { return strings.EqualFold(n.Name, selector) },
		func(n Session) bool { return selector != "" && strings.HasPrefix(n.ID, selector) },
	} {
		var found []Session
		for _, n := range all {
			if matches(n) {
				found = append(found, n)
			}
		}
		switch len(found) {
		case 0:
		case 1:
			return found[0], nil
		default:
			return Session{}, fmt.Errorf("%w %q; use the id", ErrAmbiguous, selector)
		}
	}
	return Session{}, fmt.Errorf("%w: %q", ErrNotFound, selector)
}

// OfTranscript returns the session whose transcript has that id.
func (s *Store) OfTranscript(ctx context.Context, sessionID string) (Session, bool, error) {
	found, err := s.query(ctx, `SELECT `+columns+` FROM sessions WHERE session_id = ? LIMIT 1;`, sessionID)
	if err != nil || len(found) == 0 {
		return Session{}, false, err
	}
	return found[0], true, nil
}

// set changes columns of one session; assign is written in the code.
func (s *Store) set(ctx context.Context, id, assign string, args ...any) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `UPDATE sessions SET `+assign+` WHERE id = ?;`, append(args, id)...)
	if err != nil {
		return fmt.Errorf("change background session %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	return nil
}

func (s *Store) Rename(ctx context.Context, id, name string) error {
	return s.set(ctx, id, `name = ?`, name)
}

func (s *Store) Pin(ctx context.Context, id string, pinned bool) error {
	return s.set(ctx, id, `pinned = ?`, pinned)
}

// Swap exchanges the places of two sessions in the list.
func (s *Store) Swap(ctx context.Context, a, b string) error {
	return s.change(ctx, func(tx *sql.Tx) error {
		var atA, atB int64
		if err := tx.QueryRowContext(ctx, `SELECT a.position, b.position FROM sessions a, sessions b WHERE a.id = ? AND b.id = ?;`,
			a, b).Scan(&atA, &atB); err != nil {
			return fmt.Errorf("reorder background sessions: %w", err)
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET position = CASE id WHEN ? THEN ? ELSE ? END WHERE id IN (?, ?);`, a, atB, atA, a, b)
		return err
	})
}

// SetLimits changes how much a session may use.
func (s *Store) SetLimits(ctx context.Context, id string, l Limits) error {
	return s.set(ctx, id, `limits = ?`, encode(l))
}

// SetTranscript notes that the session goes on in another transcript.
func (s *Store) SetTranscript(ctx context.Context, id, sessionID string) error {
	return s.set(ctx, id, `session_id = ?`, sessionID)
}

// SetPlace notes where the session works from now on.
func (s *Store) SetPlace(ctx context.Context, id, cwd, worktree, branch string) error {
	return s.set(ctx, id, `cwd = ?, worktree = ?, branch = ?`, cwd, worktree, branch)
}

// SetSettings notes the model and the permission mode the session uses now.
func (s *Store) SetSettings(ctx context.Context, id, provider, model, effort, mode string) error {
	return s.set(ctx, id, `provider = ?, model = ?, effort = ?, mode = ?`, provider, model, effort, mode)
}

// SetLaunch changes what the next process of the session is started with.
func (s *Store) SetLaunch(ctx context.Context, id string, launch json.RawMessage, unwatched bool) error {
	return s.set(ctx, id, `launch = ?, unwatched = ?`, string(launch), unwatched)
}

// Launched notes that a process is being started for the session.
func (s *Store) Launched(ctx context.Context, id string) error {
	return s.set(ctx, id, `started = ?`, toMillis(s.now()))
}

// WorkStopped notes that the user stopped a session whose process could not say so itself, in
// a turn or while it waited to go on. It does nothing once another process is up.
func (s *Store) WorkStopped(ctx context.Context, id string) error {
	if s.held(id) {
		return nil
	}
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE sessions SET in_turn = 0, state = ?, waiting = '', question = '', question_id = '',
		summary = 'stopped by you' WHERE id = ? AND (in_turn = 1 OR state IN (?, ?) OR state = ? AND waiting <> ?);`,
		Stopped, id, Working, Queued, NeedsInput, WaitLimit) // see AtWork
	return err
}

// NotLaunched notes that the process could not be started after all.
func (s *Store) NotLaunched(ctx context.Context, id string) error {
	return s.set(ctx, id, `started = 0`)
}

// Remove takes a session off the list. Its transcript is not touched. The caller
// holds its lease.
func (s *Store) Remove(ctx context.Context, id string) error {
	if err := s.change(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?;`, id) // the inbox and events go with it
		return err
	}); err != nil {
		return err
	}
	return os.RemoveAll(s.Dir(id))
}
