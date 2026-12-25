package team

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// maxMessageBytes keeps one agent from filling the context of another.
const maxMessageBytes = 16 << 10

// byKode reports whether kode writes such messages, to tell the lead what
// happened. They are not what the limit on messages is for, and must arrive.
func (k MessageKind) byKode() bool { return k == MsgIdle || k == MsgTask }

// Send puts a message into the mailbox of its recipient; it is there when Send
// returns. One with a key that was used before is not sent again.
func (s *Store) Send(ctx context.Context, run Run, m Message) error {
	switch {
	case strings.TrimSpace(m.Body) == "":
		return errors.New("the message is empty")
	case len(m.Body) > maxMessageBytes && m.From != User:
		return fmt.Errorf("the message has %d bytes, over the limit of %d; put the rest where the other can read it", len(m.Body), maxMessageBytes)
	case m.From == m.To:
		return errors.New("a message to yourself")
	}
	return s.change(ctx, run.ID, func(c *change) error {
		if _, err := c.member(m.To); err != nil {
			return err
		}
		if limit := run.Limits.Messages; limit > 0 && m.From != User && !m.Kind.byKode() {
			var sent int
			if err := c.QueryRowContext(ctx, `SELECT count(*) FROM team_messages WHERE run_id = ? AND sender <> ? AND kind NOT IN (?, ?)`,
				run.ID, User, MsgIdle, MsgTask).Scan(&sent); err != nil {
				return err
			}
			if sent >= limit {
				return fmt.Errorf("the team has written all of its %d messages; go on with what you know", limit)
			}
		}
		sent, err := c.exec(`INSERT OR IGNORE INTO team_messages (run_id, sender, recipient, kind, body, dedupe_key, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			run.ID, m.From, m.To, m.Kind, c.scrub(m.Body), m.Key, c.at)
		if err != nil || !sent {
			return err
		}
		return c.log("message_sent", m.From, 0, fmt.Sprintf("%s to %s", m.Kind, m.To))
	})
}

// Unread returns the messages to an agent that it has not read, oldest first.
func (s *Store) Unread(ctx context.Context, runID, to string) ([]Message, error) {
	return query(ctx, s, scanMessage, `SELECT id, sender, recipient, kind, body, dedupe_key, created_at FROM team_messages
		WHERE run_id = ? AND recipient = ? AND delivered_at IS NULL ORDER BY id`, runID, to)
}

// Messages returns the latest messages of a run, whoever they are to, the newest
// last.
func (s *Store) Messages(ctx context.Context, runID string, limit int) ([]Message, error) {
	return query(ctx, s, scanMessage, `SELECT id, sender, recipient, kind, body, dedupe_key, created_at FROM
		(SELECT * FROM team_messages WHERE run_id = ? ORDER BY id DESC LIMIT ?) ORDER BY id`, runID, limit)
}

func scanMessage(rows *sql.Rows) (m Message, err error) {
	var at int64
	err = rows.Scan(&m.ID, &m.From, &m.To, &m.Kind, &m.Body, &m.Key, &at)
	m.At = time.UnixMilli(at)
	return m, err
}

// MarkRead records that the recipient's saved conversation has every message to
// it up to the one with the id last.
func (s *Store) MarkRead(ctx context.Context, runID, to string, last int64) error {
	return s.change(ctx, runID, func(c *change) error {
		_, err := c.exec(`UPDATE team_messages SET delivered_at = ? WHERE run_id = ? AND recipient = ? AND id <= ? AND delivered_at IS NULL`,
			c.at, runID, to, last)
		return err
	})
}
