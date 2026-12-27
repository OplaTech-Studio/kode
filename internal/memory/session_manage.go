package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// SessionMatch is a session in which the words of a search were found.
type SessionMatch struct {
	SessionSummary
	// Excerpt is the part of the last matching message around the first word
	// found; empty when only the name of the session matched.
	Excerpt string
}

// Find returns the session of cwd that selector stands for, as Resume reads it.
func (s *SessionStore) Find(ctx context.Context, cwd, selector string) (SessionSummary, error) {
	cleanedCWD := cleanCWD(cwd)
	if s == nil || s.dbProv == nil || cleanedCWD == "" {
		return SessionSummary{}, ErrSessionNotFound
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return SessionSummary{}, err
	}
	id, err := s.resolveSessionID(ctx, db, cleanedCWD, selector)
	if err != nil {
		return SessionSummary{}, err
	}
	found, err := querySummaries(ctx, db, `SELECT `+summaryColumns+`, '' FROM sessions WHERE id = ?;`, id)
	if err != nil {
		return SessionSummary{}, err
	}
	if len(found) == 0 {
		return SessionSummary{}, ErrSessionNotFound
	}
	return found[0].SessionSummary, nil
}

// Revision returns how often the stored session id was saved.
func (s *SessionStore) Revision(ctx context.Context, id string) (rev int64, err error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `SELECT revision FROM sessions WHERE id = ?;`, id).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrSessionNotFound
	}
	return rev, err
}

// History returns the messages of the stored session id of cwd.
func (s *SessionStore) History(ctx context.Context, cwd, id string) ([]llm.Message, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}
	stored, _, err := loadStoredSession(ctx, db, cleanCWD(cwd), id)
	return stored.History, err
}

// Move makes the stored session id one of another working directory, where it
// can be resumed when its own is gone.
func (s *SessionStore) Move(ctx context.Context, id, cwd, worktreeRoot string) error {
	return s.changeOne(ctx, `UPDATE sessions SET cwd = ?, worktree_root = ? WHERE id = ?;`, cleanCWD(cwd), worktreeRoot, id)
}

// Rename gives the stored session id of cwd a name, which later saves keep.
func (s *SessionStore) Rename(ctx context.Context, cwd, id, name string) error {
	name, err := NewSessionName(name)
	if err != nil {
		return err
	}
	return s.changeOne(ctx, `UPDATE sessions SET name = ? WHERE id = ? AND cwd = ?;`, name, id, cleanCWD(cwd))
}

// Remove deletes the stored session id of cwd for good: its messages and the
// summaries its compactions left in this database, also those still waiting to
// be sent to a server. Facts learned in it stay. The database is then rewritten,
// so that its files keep none of that text.
func (s *SessionStore) Remove(ctx context.Context, cwd, id string) error {
	if err := s.changeOne(ctx, `DELETE FROM sessions WHERE id = ? AND cwd = ?;`, id, cleanCWD(cwd)); err != nil {
		return err
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM mem_episodes WHERE session_id = ?;`, id); err != nil {
		return fmt.Errorf("delete the summaries of session %s: %w", id, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM mem_sync_outbox WHERE op = ? AND json_extract(payload_json, '$.session_id') = ?;`,
		OutboxOpAddEpisode, id); err != nil {
		return fmt.Errorf("delete the unsent summaries of session %s: %w", id, err)
	}
	scrubDeleted(ctx, db)
	return nil
}

// scrubDeleted takes deleted text out of the database files. The search index
// only marks a row as gone until its segments are merged, VACUUM leaves out the
// free space where deleted and replaced rows still are, and the checkpoint
// empties the log of earlier page versions. The session is already deleted, so
// none of this may fail the deletion: while another process uses the database,
// old text can stay in the files until SQLite reuses the space.
func scrubDeleted(ctx context.Context, db *sql.DB) {
	for _, stmt := range []string{
		`INSERT INTO session_messages_fts(session_messages_fts) VALUES ('optimize');`,
		`VACUUM;`,
		`PRAGMA wal_checkpoint(TRUNCATE);`,
	} {
		_, _ = db.ExecContext(ctx, stmt)
	}
}

// changeOne runs a statement about one stored session.
func (s *SessionStore) changeOne(ctx context.Context, stmt string, args ...any) error {
	if s == nil || s.dbProv == nil {
		return ErrSessionNotFound
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, stmt, args...)
	if err != nil {
		return fmt.Errorf("change saved session: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("change saved session: %w", err)
	} else if n == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// foldName is a name in small letters and without accents, as people type it.
func foldName(name string) string {
	bare := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsMark(r):
			return -1
		case r == '\u0111': // the Vietnamese d with a stroke is one letter
			return 'd'
		}
		return r
	}, norm.NFD.String(strings.ToLower(name)))
	return norm.NFC.String(bare)
}

// sessionsNamed returns the sessions of cwd whose folded name is wanted.
func sessionsNamed(ctx context.Context, db *sql.DB, cwd string, wanted func(folded string) bool) (ids []string, err error) {
	rows, err := db.QueryContext(ctx, `SELECT id, name FROM sessions WHERE cwd = ? AND name != '' ORDER BY updated_at DESC;`, cwd)
	if err != nil {
		return nil, fmt.Errorf("read the names of the sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("read the name of a session: %w", err)
		}
		if wanted(foldName(name)) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// HasWords reports whether text has every word of query, however they are accented.
func HasWords(text, query string) bool {
	folded, words := foldName(text), strings.Fields(foldName(query))
	return len(words) > 0 && !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(folded, w) })
}

// Search returns the sessions of cwd whose name or one of whose messages
// (what the user and the model wrote, not what tools returned) has every word
// of query, the last used first. A word also finds longer ones it begins.
func (s *SessionStore) Search(ctx context.Context, cwd, query string, limit int) ([]SessionMatch, error) {
	words := strings.FieldsFunc(query, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r) })
	cleanedCWD := cleanCWD(cwd)
	if len(words) == 0 || s == nil || s.dbProv == nil || cleanedCWD == "" {
		return nil, nil
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}

	named, err := sessionsNamed(ctx, db, cleanedCWD, func(folded string) bool {
		return !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(folded, foldName(w)) })
	})
	if err != nil {
		return nil, err
	}
	nameArgs := make([]any, len(named))
	for i, id := range named {
		nameArgs[i] = id
	}
	var inMessage []string
	var messageArgs []any
	var spaced []string
	unspaced := UnspacedTokens(words)
	for _, w := range words {
		like := "%" + EscapeLike(w) + "%"
		if slices.Contains(unspaced, w) {
			// ponytail: this reads every message of cwd; use a trigram index
			// if searches in Chinese, Japanese or Thai get slow.
			inMessage = append(inMessage, `json_extract(m.message_json, '$.role') IN ('user', 'assistant')
				AND json_extract(m.message_json, '$.content') LIKE ? ESCAPE '\'`)
			messageArgs = append(messageArgs, like)
			continue
		}
		spaced = append(spaced, `"`+strings.NewReplacer("đ", "d", "Đ", "D").Replace(w)+`"*`)
	}
	if len(spaced) > 0 {
		inMessage = append(inMessage, `m.id IN (SELECT rowid FROM session_messages_fts WHERE session_messages_fts MATCH ?)`)
		messageArgs = append(messageArgs, strings.Join(spaced, " AND "))
	}

	args := slices.Concat(messageArgs, []any{cleanedCWD}, nameArgs, []any{min(max(limit, 1), maxListSessionsLimit)})
	found, err := querySummaries(ctx, db, `
		SELECT `+summaryColumns+`, coalesce((
			SELECT m.message_json FROM session_messages m
			WHERE m.session_id = sessions.id AND `+strings.Join(inMessage, " AND ")+`
			ORDER BY m.seq DESC LIMIT 1), '') AS message
		FROM sessions
		WHERE cwd = ? AND (message != '' OR id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(named)), ",")+`))
		ORDER BY updated_at DESC, id DESC
		LIMIT ?;`, args...)
	if err != nil {
		return nil, err
	}
	for i := range found {
		if found[i].Excerpt == "" {
			continue
		}
		var msg llm.Message
		if err := json.Unmarshal([]byte(found[i].Excerpt), &msg); err != nil {
			return nil, fmt.Errorf("decode message of session %s: %w", found[i].ID, err)
		}
		found[i].Excerpt = excerptAround(ui.TypedText(msg.Content), words)
	}
	return found, nil
}

// querySummaries runs a query of summaryColumns and one more text.
func querySummaries(ctx context.Context, db *sql.DB, query string, args ...any) ([]SessionMatch, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query saved sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SessionMatch
	for rows.Next() {
		var m SessionMatch
		if m.SessionSummary, err = scanSummary(rows, &m.Excerpt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate saved sessions: %w", err)
	}
	return out, nil
}

// Runes an excerpt shows before the word it is about, and in all.
const (
	excerptLead  = 24
	excerptRunes = 120
)

// excerptAround is text on one line, from a little before the first of words
// found in it. A word found without its accents is not, and then the text is
// shown from its start.
func excerptAround(text string, words []string) string {
	line := []rune(strings.Join(strings.Fields(text), " "))
	lower := make([]rune, len(line)) // rune by rune, so that positions stay the same
	for i, r := range line {
		lower[i] = unicode.ToLower(r)
	}
	at := len(line)
	for _, w := range words {
		if before, _, ok := strings.Cut(string(lower), strings.ToLower(w)); ok {
			at = min(at, len([]rune(before)))
		}
	}
	if at == len(line) {
		at = 0
	}
	from := max(0, at-excerptLead)
	for i := from; i > 0 && i < at; i++ { // begin with a whole word
		if line[i] == ' ' {
			from = i + 1
			break
		}
	}
	to := min(len(line), from+excerptRunes)
	out := string(line[from:to])
	if from > 0 {
		out = "…" + out
	}
	if to < len(line) {
		out += "…"
	}
	return out
}

// UnspacedTokens returns the tokens in scripts that put no space between words.
// FTS5 indexes a run of them as one word, of which it finds only the start.
func UnspacedTokens(tokens []string) []string {
	var out []string
	for _, tok := range tokens {
		if strings.ContainsFunc(tok, func(r rune) bool {
			return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
		}) {
			out = append(out, tok)
		}
	}
	return out
}
