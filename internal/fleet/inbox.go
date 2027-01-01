package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// A message goes from the inbox into the transcript exactly once. The two are in
// different databases, so a message that is taken stays until it is settled,
// together with the revision that the saved transcript had. The first save after
// that holds the message: when a process died in between, a higher revision says
// that the message arrived, and the same one that it has to be sent again.

// Send puts a message into the inbox of session id, where it waits for the
// process of the session, also for one that starts later.
func (s *Store) Send(ctx context.Context, id string, m Message) error {
	return s.change(ctx, func(tx *sql.Tx) error {
		var open string
		if err := tx.QueryRowContext(ctx, `SELECT question_id FROM sessions WHERE id = ?;`, id).Scan(&open); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %q", ErrNotFound, id)
			}
			return err
		}
		if m.QuestionID != "" {
			var answers, waiting int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE taken = 0) FROM inbox WHERE session = ? AND question_id = ?;`,
				id, m.QuestionID).Scan(&answers, &waiting); err != nil {
				return err
			}
			switch {
			case open == m.QuestionID && waiting > 0:
				return ErrAnswerWaits
			case open != m.QuestionID || answers > 0:
				return ErrAnswered
			}
		}
		return s.enqueue(ctx, tx, id, m)
	})
}

func (s *Store) enqueue(ctx context.Context, tx *sql.Tx, id string, m Message) error {
	images := ""
	if len(m.Images) > 0 {
		images = encode(m.Images)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO inbox (session, resume, text, images, question_id, sent)
		VALUES (?, ?, ?, ?, ?, ?);`, id, m.Resume, m.Text, images, m.QuestionID, toMillis(s.now())); err != nil {
		return fmt.Errorf("keep message for background session %s: %w", id, err)
	}
	return nil
}

// Take takes the next message for the prompt, or with questionID the answer to
// that question. revision is that of the saved transcript.
func (s *Store) Take(ctx context.Context, id, questionID string, revision int64) (Message, bool, error) {
	db, err := s.open(ctx)
	if err != nil {
		return Message{}, false, err
	}
	var m Message
	var images string
	err = db.QueryRowContext(ctx, `UPDATE inbox SET taken = ?, taken_rev = ? WHERE id =
		(SELECT id FROM inbox WHERE session = ? AND taken = 0 AND (? = '' OR question_id = ?) ORDER BY id LIMIT 1)
		RETURNING id, resume, text, images, question_id;`,
		toMillis(s.now()), revision, id, questionID, questionID,
	).Scan(&m.row, &m.Resume, &m.Text, &images, &m.QuestionID)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err == nil && images != "" {
		err = json.Unmarshal([]byte(images), &m.Images)
	}
	if err != nil {
		return Message{}, false, fmt.Errorf("take message for background session %s: %w", id, err)
	}
	return m, true, nil
}

// TakeText takes the next message when it is one of text alone, which a turn that runs can
// read between two steps. The order of the messages stays: one that is something else, such as
// one with a picture, or a command of kode, holds up those behind it.
func (s *Store) TakeText(ctx context.Context, id string, revision int64) (text string, ok bool, err error) {
	err = s.change(ctx, func(tx *sql.Tx) error {
		var message int64
		err := tx.QueryRowContext(ctx, `SELECT id, text FROM inbox WHERE id = (SELECT MIN(id) FROM inbox WHERE session = ? AND taken = 0)
			AND resume = 0 AND question_id = '' AND images = '';`, id).Scan(&message, &text)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (textutil.IsCommand(text) || strings.HasPrefix(strings.TrimSpace(text), "!")) {
			return nil
		}
		if err != nil {
			return err
		}
		ok = true
		_, err = tx.ExecContext(ctx, `UPDATE inbox SET taken = ?, taken_rev = ? WHERE id = ?;`, toMillis(s.now()), revision, message)
		return err
	})
	if err != nil {
		return "", false, fmt.Errorf("take message for background session %s: %w", id, err)
	}
	return text, ok, nil
}

// TakeCommand takes the oldest message of text alone that is lets through, whatever waits before
// it, for a session that answers it beside its turn. No transcript will have it, so it counts as
// arrived at once.
func (s *Store) TakeCommand(ctx context.Context, id string, is func(text string) bool) (text string, ok bool, err error) {
	err = s.change(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, text FROM inbox WHERE session = ? AND taken = 0 AND resume = 0 AND question_id = '' AND images = '' ORDER BY id;`, id)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var message int64
		for rows.Next() && !ok {
			if err := rows.Scan(&message, &text); err != nil {
				return err
			}
			ok = textutil.IsCommand(text) && is(text)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || !ok {
			return err
		}
		now := toMillis(s.now())
		_, err = tx.ExecContext(ctx, `UPDATE inbox SET taken = ?, done = ?, text = '' WHERE id = ?;`, now, now, message)
		return err
	})
	if err != nil {
		return "", false, fmt.Errorf("take a command for background session %s: %w", id, err)
	}
	return text, ok, nil
}

// Pending returns the messages that no process has taken yet, oldest first, without their
// pictures.
func (s *Store) Pending(ctx context.Context, id string) (texts []string, err error) {
	db, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT text FROM inbox WHERE session = ? AND taken = 0 AND question_id = '' AND resume = 0 ORDER BY id;`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		texts = append(texts, text)
	}
	return texts, rows.Err()
}

// Answer returns the answer to a question that waits for the session. It stays there: whoever
// sent it hears that it counts once it is taken, so it is read before.
func (s *Store) Answer(ctx context.Context, id, questionID string) (text string, ok bool, err error) {
	db, err := s.open(ctx)
	if err != nil {
		return "", false, err
	}
	err = db.QueryRowContext(ctx, `SELECT text FROM inbox WHERE session = ? AND question_id = ? AND taken = 0;`, id, questionID).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return text, err == nil, err
}

// AnswerArrived reports whether the session has taken the answer to a question.
// The error is ErrAnswered when it came too late: the session has another one.
func (s *Store) AnswerArrived(ctx context.Context, id, questionID string) (arrived bool, err error) {
	db, err := s.open(ctx)
	if err != nil {
		return false, err
	}
	err = db.QueryRowContext(ctx, `SELECT taken > 0 FROM inbox WHERE session = ? AND question_id = ?;`, id, questionID).Scan(&arrived)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrAnswered
	}
	return arrived, err
}

// DropAnswer removes an answer from outside that the session did not use, as the
// question was answered in the session itself.
func (s *Store) DropAnswer(ctx context.Context, id, questionID string) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM inbox WHERE session = ? AND question_id = ? AND done = 0;`, id, questionID)
	return err
}

// SettleAnswer marks the answer to a question as used. It is for one that no transcript will
// have.
func (s *Store) SettleAnswer(ctx context.Context, id, questionID string) error {
	return s.settle(ctx, id, `taken > 0 AND question_id = ?`, questionID)
}

// SettleTaken marks m, which Take has given, as dealt with. It is for one that no transcript will
// have; what was taken before it may still wait to be saved.
func (s *Store) SettleTaken(ctx context.Context, id string, m Message) error {
	return s.settle(ctx, id, `taken > 0 AND id = ?`, m.row)
}

// TakeBack removes a message that was sent last, unless a process has taken it: then it counts,
// and back is false.
func (s *Store) TakeBack(ctx context.Context, id string, m Message) (back bool, err error) {
	db, err := s.open(ctx)
	if err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `DELETE FROM inbox WHERE id = (SELECT MAX(id) FROM inbox
		WHERE session = ? AND taken = 0 AND resume = ? AND question_id = ? AND text = ?);`, id, m.Resume, m.QuestionID, m.Text)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Settle marks what was taken as arrived.
func (s *Store) Settle(ctx context.Context, id string) error {
	return s.settle(ctx, id, `taken > 0`)
}

// Recover puts back what an earlier process took and did not save, given the
// revision of the saved transcript.
func (s *Store) Recover(ctx context.Context, id string, revision int64) error {
	if err := s.settle(ctx, id, `taken > 0 AND taken_rev < ?`, revision); err != nil {
		return err
	}
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE inbox SET taken = 0 WHERE session = ? AND done = 0;`, id)
	return err
}

func (s *Store) settle(ctx context.Context, id, which string, args ...any) error {
	db, err := s.open(ctx)
	if err != nil {
		return err
	}
	// The text has served its purpose: the transcript has it now.
	_, err = db.ExecContext(ctx, `UPDATE inbox SET done = ?, text = '', images = '' WHERE session = ? AND done = 0 AND `+which+`;`,
		append([]any{toMillis(s.now()), id}, args...)...)
	return err
}

// Waiting counts the messages that no process has taken yet.
func (s *Store) Waiting(ctx context.Context, id string) (n int, err error) {
	db, err := s.open(ctx)
	if err != nil {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox WHERE session = ? AND taken = 0;`, id).Scan(&n)
	return n, err
}
