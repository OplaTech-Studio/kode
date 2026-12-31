package fleet

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Event is something that happened to a session.
type Event struct {
	At           time.Time
	Kind, Detail string
}

// maxEvents is how many events are kept of one session.
const maxEvents = 200

func (s *Store) note(ctx context.Context, tx *sql.Tx, id, kind, detail string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO events (session, at, kind, detail) VALUES (?, ?, ?, ?);`,
		id, toMillis(s.now()), kind, detail); err != nil {
		return fmt.Errorf("note %s of background session: %w", kind, err)
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM events WHERE session = ? AND id <=
		(SELECT id FROM events WHERE session = ? ORDER BY id DESC LIMIT 1 OFFSET ?);`, id, id, maxEvents)
	return err
}

// Events returns what happened to a session, the oldest first.
func (s *Store) Events(ctx context.Context, id string) ([]Event, error) {
	db, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT at, kind, detail FROM events WHERE session = ? ORDER BY id;`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&at, &e.Kind, &e.Detail); err != nil {
			return nil, err
		}
		e.At = fromMillis(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// The methods below are for the process that has the lease of the session.

// Process is how a running session is known and reached.
type Process struct {
	PID         int
	Birth       string
	Socket, Key string
}

// Up notes the process that runs the session now.
func (s *Store) Up(ctx context.Context, id string, p Process) error {
	return s.change(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET pid = ?, birth = ?, socket = ?, key = ?, started = 0, updated = ?
			WHERE id = ?;`, p.PID, p.Birth, p.Socket, p.Key, toMillis(s.now()), id); err != nil {
			return err
		}
		return s.note(ctx, tx, id, "started", fmt.Sprintf("process %d", p.PID))
	})
}

// Rest closes the session to messages from outside, for a process that ends as
// there is nothing to do, unless one has come, also when the process has taken it
// since it looked: that one is worked on. Whoever sends one later sees that
// it cannot be reached and waits to start the next process.
func (s *Store) Rest(ctx context.Context, id string) (ok bool, err error) {
	db, err := s.open(ctx)
	if err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `UPDATE sessions SET socket = '', key = '' WHERE id = ? AND pinned = 0
		AND NOT EXISTS (SELECT 1 FROM inbox WHERE session = ? AND done = 0);`, id, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Down notes that the process ends in good order. It has the lease yet, so its
// number stays until somebody else takes that.
func (s *Store) Down(ctx context.Context, id string) error {
	return s.change(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET socket = '', key = '', started = 0, attached_by = '',
			slot = 0, queued_at = 0 WHERE id = ?;`, id); err != nil {
			return err
		}
		return s.note(ctx, tx, id, "ended", "")
	})
}

// Attached notes which terminal shows the session, "" for none any more.
func (s *Store) Attached(ctx context.Context, id, by string) error {
	return s.change(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET attached_by = ? WHERE id = ?;`, by, id); err != nil {
			return err
		}
		if by == "" {
			return s.note(ctx, tx, id, "detached", "")
		}
		return s.note(ctx, tx, id, "attached", by)
	})
}

// Report is what a session does now.
type Report struct {
	State    State
	Waiting  string
	InTurn   bool
	Summary  string
	Result   string // "" keeps the last one
	Question *Question
	// AsksFor is the id of an approval that is open, which an answer has. What it is about
	// is in the feed of the session.
	AsksFor string
	Usage   Usage
}

// Publish writes r and, when the state is another one than before, the time and
// an event.
func (s *Store) Publish(ctx context.Context, id string, r Report) error {
	question, questionID := "", r.AsksFor
	if r.Question != nil {
		question, questionID = encode(r.Question), r.Question.ID
	}
	now := toMillis(s.now())
	return s.change(ctx, func(tx *sql.Tx) error {
		var state State
		var waiting string
		if err := tx.QueryRowContext(ctx, `SELECT state, waiting FROM sessions WHERE id = ?;`, id).Scan(&state, &waiting); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %q", ErrNotFound, id)
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET state = ?, waiting = ?, in_turn = ?, summary = ?,
			result = CASE WHEN ? = '' THEN result ELSE ? END, question = ?, question_id = ?, usage = ?, updated = ? WHERE id = ?;`,
			r.State, r.Waiting, r.InTurn, r.Summary, r.Result, r.Result, question, questionID, encode(r.Usage), now, id); err != nil {
			return fmt.Errorf("publish background session %s: %w", id, err)
		}
		if state == r.State && waiting == r.Waiting {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET since = ? WHERE id = ?;`, now, id); err != nil {
			return err
		}
		detail := string(state) + " to " + string(r.State)
		if r.Waiting != "" {
			detail += ", waits for " + r.Waiting
		}
		return s.note(ctx, tx, id, "state", detail)
	})
}

// TakeSlot takes one of limit places for a turn, or says that the session has to
// wait. Who asked first gets the next free one, and a place that a dead process
// had is free.
func (s *Store) TakeSlot(ctx context.Context, id string, limit int) (ok bool, err error) {
	err = s.change(ctx, func(tx *sql.Tx) error {
		if ok, err = s.slotFree(ctx, tx, id, limit); err != nil {
			return err
		}
		if ok {
			_, err = tx.ExecContext(ctx, `UPDATE sessions SET slot = 1, queued_at = 0 WHERE id = ?;`, id)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE sessions SET queued_at = ? WHERE id = ? AND queued_at = 0;`, s.now().UnixNano(), id)
		}
		return err
	})
	return ok && err == nil, err
}

func (s *Store) slotFree(ctx context.Context, tx *sql.Tx, id string, limit int) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE id <> ? AND (slot = 1 OR queued_at > 0 AND queued_at <
		(SELECT CASE queued_at WHEN 0 THEN 9223372036854775807 ELSE queued_at END FROM sessions WHERE id = ?));`, id, id)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	before := 0
	for rows.Next() {
		var other string
		if err := rows.Scan(&other); err != nil {
			return false, err
		}
		if s.held(other) {
			before++
		}
	}
	return before < limit, rows.Err()
}

// GiveSlot gives the place back, or stops waiting for one.
func (s *Store) GiveSlot(ctx context.Context, id string) error {
	return s.set(ctx, id, `slot = 0, queued_at = 0`)
}
