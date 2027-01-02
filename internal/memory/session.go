package memory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultListSessionsLimit = 20
	maxSessionMatches        = 500
	maxSessionTitleRunes     = 96
)

var (
	// ErrSessionNotFound is returned when /resume or --resume finds no matching session for cwd.
	ErrSessionNotFound = errors.New("no saved session found for current working directory")
	// ErrAmbiguousSessionPrefix is returned when an ID prefix or a name matches multiple sessions in cwd.
	ErrAmbiguousSessionPrefix = errors.New("more than one session of this directory is called or numbered so; /resume lists them, and a longer id tells them apart")
)

// SessionUsage records cumulative token counts stored with a persisted session.
type SessionUsage struct {
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
}

// SessionSummary describes a persisted session row listed by /resume. Title is
// the Name the user gave, or else the beginning of the conversation.
type SessionSummary struct {
	ID           string
	CWD          string
	Title        string
	Name         string
	MessageCount int
	Usage        SessionUsage
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// From names the machine of a session that is not on this one (SharedSessions),
	// and Left is the state in which it was left there.
	From string
	Left WorkMeta
	// Now is what its process in the background is at, "" for none.
	Now string
}

// StoredSession holds the full persisted prefix snapshot and message history of a session.
type StoredSession struct {
	Summary      SessionSummary
	Revision     int64
	WorktreeRoot string
	Prefix       agent.PrefixSnapshot
	History      []llm.Message
	Todos        []ui.TodoItem
	Mode         agent.Mode // the permission mode at the last save; "" when unknown
	Model        string     // "name level" of the main model at the last save; "" when unknown
}

// SaveSessionInput bundles active session state for atomic persistence in state.db.
type SaveSessionInput struct {
	ID string
	// Revision is the stored revision this process last loaded or saved (0 for
	// a session it has never saved). A different stored revision means another
	// process saved the session meanwhile.
	Revision     int64
	CWD          string
	WorktreeRoot string
	// Name is given to a session that is not stored yet; Rename changes it later.
	Name    string
	Prefix  agent.PrefixSnapshot
	History []llm.Message
	Todos   []ui.TodoItem
	Mode    agent.Mode
	Model   string // "name level", as StoredSession has it
	Usage   SessionUsage
}

// SaveResult identifies what Save wrote. When another process advanced the
// session, Save keeps that version and writes this history as a new session:
// ID differs from the input and Notice says so in one line.
type SaveResult struct {
	ID       string
	Revision int64
	Notice   string
}

// ResumeResult carries a loaded session, its effective PrefixSnapshot (reused or
// rebuilt when ToolSpecs changed), and the single-line status notice to display.
type ResumeResult struct {
	Session       StoredSession
	ActivePrefix  agent.PrefixSnapshot
	PrefixRebuilt bool
	Notice        string
}

// SessionStore persists and loads cwd-scoped conversation sessions in state.db.
type SessionStore struct {
	dbProv DBProvider
	nowFn  func() time.Time

	// saved remembers, per session this process saved or resumed, the stored
	// revision and a hash of each stored message, so a save rewrites only the
	// rows from the first changed message on: a plain turn appends its new
	// messages, and only a history rewrite (prune, compaction, image aging)
	// replaces older rows.
	mu    sync.Mutex
	saved map[string]savedMessages
}

type savedMessages struct {
	revision int64
	hashes   [][sha256.Size]byte
}

// NewSessionStore constructs a lazy SessionStore over dbProv.
func NewSessionStore(dbProv DBProvider) *SessionStore {
	return &SessionStore{
		dbProv: dbProv,
		nowFn:  time.Now,
		saved:  make(map[string]savedMessages),
	}
}

func (s *SessionStore) remember(id string, revision int64, hashes [][sha256.Size]byte) {
	s.mu.Lock()
	s.saved[id] = savedMessages{revision: revision, hashes: hashes}
	s.mu.Unlock()
}

// unchangedPrefix returns how many leading messages of hashes are already
// stored for id at revision, as far as this process knows; 0 when it does not.
func (s *SessionStore) unchangedPrefix(id string, revision int64, hashes [][sha256.Size]byte) (same int, stored int, known bool) {
	s.mu.Lock()
	prev, ok := s.saved[id]
	s.mu.Unlock()
	if !ok || prev.revision != revision || revision == 0 {
		return 0, 0, false
	}
	for same < len(prev.hashes) && same < len(hashes) && prev.hashes[same] == hashes[same] {
		same++
	}
	return same, len(prev.hashes), true
}

// shortIDLen is the length of the whole millisecond timestamp a UUIDv7 starts
// with; a shorter prefix is the same for all ids of about a minute.
const shortIDLen = len("01a29c98-0b56")

// ShortSessionID returns the prefix of id that is shown for it and that
// /resume accepts.
func ShortSessionID(id string) string {
	trimmed := strings.TrimSpace(id)
	return trimmed[:min(len(trimmed), shortIDLen)]
}

// Save atomically persists a non-empty session's Frozen Prefix Snapshot, usage,
// and message history. Empty histories are ignored so startup and empty exits
// never touch state.db. Concurrent resumes of one session never overwrite each
// other: a stale Revision forks this history into a new session.
func (s *SessionStore) Save(ctx context.Context, in SaveSessionInput) (SaveResult, error) {
	if len(in.History) == 0 {
		return SaveResult{ID: strings.TrimSpace(in.ID), Revision: in.Revision}, nil
	}
	id := strings.TrimSpace(in.ID)
	cwd := cleanCWD(in.CWD)
	if id == "" || cwd == "" {
		return SaveResult{}, errors.New("memory: session id and cwd are required")
	}
	if s == nil || s.dbProv == nil {
		return SaveResult{}, errors.New("memory: session database provider is not configured")
	}

	prefixBytes, err := json.Marshal(in.Prefix)
	if err != nil {
		return SaveResult{}, fmt.Errorf("marshal session prefix: %w", err)
	}
	validatedTodos, err := ui.ValidateTodoItems(in.Todos)
	if err != nil {
		return SaveResult{}, fmt.Errorf("validate session todos: %w", err)
	}
	todosJSON := "[]"
	if len(validatedTodos) > 0 {
		todosBytes, tErr := json.Marshal(validatedTodos)
		if tErr != nil {
			return SaveResult{}, fmt.Errorf("marshal session todos: %w", tErr)
		}
		todosJSON = string(todosBytes)
	}
	encodedMsgs := make([]string, len(in.History))
	hashes := make([][sha256.Size]byte, len(in.History))
	for i, m := range in.History {
		raw, mErr := json.Marshal(m)
		if mErr != nil {
			return SaveResult{}, fmt.Errorf("marshal session message %d: %w", i, mErr)
		}
		encodedMsgs[i] = string(raw)
		hashes[i] = sha256.Sum256(raw)
	}

	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return SaveResult{}, err
	}

	row := sessionRow{
		cwd:      cwd,
		worktree: filepath.Clean(strings.TrimSpace(in.WorktreeRoot)),
		title:    deriveSessionTitle(in.History),
		prefix:   string(prefixBytes),
		todos:    todosJSON,
		in:       in,
		msgs:     encodedMsgs,
		nowText:  FormatStoredTime(s.nowFn()),
	}
	row.keep, row.stored, row.known = s.unchangedPrefix(id, in.Revision, hashes)
	rev, err := saveSessionTx(ctx, db, id, row)
	if !errors.Is(err, errSessionAdvanced) {
		if err == nil {
			s.remember(id, rev, hashes)
		}
		return SaveResult{ID: id, Revision: rev}, err
	}
	forkID := NewUUIDv7()
	row.in.Revision = 0
	row.keep, row.stored, row.known = 0, 0, false
	rev, err = saveSessionTx(ctx, db, forkID, row)
	if err != nil {
		return SaveResult{}, err
	}
	s.remember(forkID, rev, hashes)
	return SaveResult{
		ID:       forkID,
		Revision: rev,
		Notice: "another kode went on with this conversation, too: yours is kept whole as a copy, " + ShortSessionID(forkID) +
			", and /resume " + ShortSessionID(id) + " opens the other one",
	}, nil
}

// Delete removes a stored session and its messages when revision still matches
// (used when /rewind truncates a previously saved session back before turn 1);
// one that another process owns or advanced stays.
func (s *SessionStore) Delete(ctx context.Context, cwd, id string, revision int64) error {
	id = strings.TrimSpace(id)
	cleanedCWD := cleanCWD(cwd)
	if id == "" || cleanedCWD == "" || revision <= 0 || s == nil || s.dbProv == nil {
		return nil
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	// The messages go with their session (ON DELETE CASCADE).
	if _, err := db.ExecContext(ctx,
		`DELETE FROM sessions WHERE id = ? AND cwd = ? AND revision = ?;`, id, cleanedCWD, revision,
	); err != nil {
		return fmt.Errorf("delete session %s: %w", id, err)
	}
	s.forget(id)
	return nil
}

func (s *SessionStore) forget(id string) {
	s.mu.Lock()
	delete(s.saved, id)
	s.mu.Unlock()
}

var errSessionAdvanced = errors.New("session was saved by another process")

type sessionRow struct {
	cwd, worktree, title, prefix, todos, nowText string
	in                                           SaveSessionInput
	msgs                                         []string
	// keep leading messages are already stored unchanged and stored rows
	// exist in all, when known is true (the stored revision is the one this
	// process last wrote or loaded).
	keep, stored int
	known        bool
}

// saveSessionTx writes the session at id if its stored revision still equals
// row.in.Revision (or it does not exist yet) and returns the new revision.
func saveSessionTx(ctx context.Context, db *sql.DB, id string, row sessionRow) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin save session tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var storedCWD string
	var storedRev int64
	err = tx.QueryRowContext(ctx, `SELECT cwd, revision FROM sessions WHERE id = ?;`, id).Scan(&storedCWD, &storedRev)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		storedRev = 0
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (
				id, cwd, worktree_root, name, title, prefix_json, tool_specs_sha256, todos_json, permission_mode, model,
				message_count, input_tokens, cached_tokens, output_tokens, revision, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?);`,
			id, row.cwd, row.worktree, SessionName(row.in.Name), row.title, row.prefix, row.in.Prefix.ToolSpecsSHA256, row.todos, row.in.Mode, row.in.Model,
			len(row.in.History), row.in.Usage.InputTokens, row.in.Usage.CachedInputTokens, row.in.Usage.OutputTokens,
			row.nowText, row.nowText,
		); err != nil {
			return 0, fmt.Errorf("insert sessions %s: %w", id, err)
		}
	case err != nil:
		return 0, fmt.Errorf("load sessions %s: %w", id, err)
	case storedCWD != row.cwd:
		return 0, fmt.Errorf("session %s belongs to a different working directory", id)
	case storedRev != row.in.Revision:
		return 0, errSessionAdvanced
	default:
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET
				title = ?, prefix_json = ?, tool_specs_sha256 = ?, todos_json = ?, permission_mode = ?, model = ?, message_count = ?,
				input_tokens = ?, cached_tokens = ?, output_tokens = ?,
				revision = revision + 1, updated_at = ?
			WHERE id = ?;`,
			row.title, row.prefix, row.in.Prefix.ToolSpecsSHA256, row.todos, row.in.Mode, row.in.Model, len(row.in.History),
			row.in.Usage.InputTokens, row.in.Usage.CachedInputTokens, row.in.Usage.OutputTokens,
			row.nowText, id,
		); err != nil {
			return 0, fmt.Errorf("update sessions %s: %w", id, err)
		}
	}

	// The revision check above proves no other process wrote since row.keep
	// and row.stored were known, so only rows from the first changed message
	// on are replaced. A new session, or one this process never saw, is
	// written in full.
	from := 0
	if row.known && storedRev == row.in.Revision {
		from = row.keep
	}
	if !row.known || row.stored > from {
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_messages WHERE session_id = ? AND seq >= ?;`, id, from); err != nil {
			return 0, fmt.Errorf("replace session_messages %s: %w", id, err)
		}
	}
	for seq := from; seq < len(row.msgs); seq++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_messages (session_id, seq, message_json, created_at) VALUES (?, ?, ?, ?);`,
			id, seq, row.msgs[seq], row.nowText,
		); err != nil {
			return 0, fmt.Errorf("insert session_messages %s[%d]: %w", id, seq, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit save session tx: %w", err)
	}
	return storedRev + 1, nil
}

// ListByCWD returns up to limit saved sessions scoped strictly to cwd, newest updated
// first. It lists as many as it is asked for: each kode -p saves one, and a script with
// them would push what the user wants to go on with out of a shorter list.
func (s *SessionStore) ListByCWD(ctx context.Context, cwd string, limit int) ([]SessionSummary, error) {
	if s == nil || s.dbProv == nil {
		return nil, nil
	}
	cleanedCWD := cleanCWD(cwd)
	if cleanedCWD == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = defaultListSessionsLimit
	}

	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx, `
		SELECT `+summaryColumns+`
		FROM sessions
		WHERE cwd = ?
		ORDER BY updated_at DESC, id DESC
		LIMIT ?;`,
		cleanedCWD, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query sessions for cwd: %w", err)
	}
	return scanSummaries(rows)
}

// ListRecent returns the newest sessions of the project, whatever directory they are of, but for
// those of the directories in besides.
func (s *SessionStore) ListRecent(ctx context.Context, limit int, besides string) ([]SessionSummary, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT `+summaryColumns+` FROM sessions WHERE substr(cwd, 1, length(?1)) <> ?1 ORDER BY updated_at DESC, id DESC LIMIT ?2;`, besides+string(filepath.Separator), limit)
	if err != nil {
		return nil, fmt.Errorf("query recent sessions: %w", err)
	}
	return scanSummaries(rows)
}

func scanSummaries(rows *sql.Rows) (out []SessionSummary, err error) {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		sum, err := scanSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sessions: %w", err)
	}
	return out, nil
}

// summaryColumns are the columns of sessions that scanSummary reads.
const summaryColumns = `id, cwd, name, title, message_count, input_tokens, cached_tokens, output_tokens, created_at, updated_at`

// scanSummary reads summaryColumns, and into extra what was selected after them.
func scanSummary(rows *sql.Rows, extra ...any) (SessionSummary, error) {
	var sum SessionSummary
	var createdRaw, updatedRaw string
	if err := rows.Scan(append([]any{
		&sum.ID,
		&sum.CWD,
		&sum.Name,
		&sum.Title,
		&sum.MessageCount,
		&sum.Usage.InputTokens,
		&sum.Usage.CachedInputTokens,
		&sum.Usage.OutputTokens,
		&createdRaw,
		&updatedRaw,
	}, extra...)...); err != nil {
		return SessionSummary{}, fmt.Errorf("scan sessions row: %w", err)
	}
	sum.Title = cmp.Or(sum.Name, sum.Title)
	sum.CreatedAt = ParseStoredTime(createdRaw)
	sum.UpdatedAt = ParseStoredTime(updatedRaw)
	return sum, nil
}

// Resume loads a cwd-scoped session by selector ("", "latest", 1-based list
// index, exact UUID, unique UUID prefix, or name) and verifies ToolSpecsSHA256.
// When ToolSpecs changed since the snapshot was captured, the prefix is rebuilt
// and a single-line notice reports the rebuild.
func (s *SessionStore) Resume(
	ctx context.Context,
	cwd string,
	selector string,
	currentPrefixOpts agent.PrefixOptions,
) (ResumeResult, error) {
	if s == nil || s.dbProv == nil {
		return ResumeResult{}, ErrSessionNotFound
	}
	cleanedCWD := cleanCWD(cwd)
	if cleanedCWD == "" {
		return ResumeResult{}, ErrSessionNotFound
	}

	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return ResumeResult{}, err
	}

	targetID, err := s.resolveSessionID(ctx, db, cleanedCWD, selector)
	if err != nil {
		return ResumeResult{}, err
	}

	stored, hashes, err := loadStoredSession(ctx, db, cleanedCWD, targetID)
	if err != nil {
		return ResumeResult{}, err
	}
	s.remember(stored.Summary.ID, stored.Revision, hashes)

	currentToolsHash, err := agent.ToolSpecsHash(currentPrefixOpts.Tools)
	if err != nil {
		return ResumeResult{}, err
	}

	short := ShortSessionID(stored.Summary.ID)
	sameTools := stored.Prefix.ToolSpecsSHA256 != "" && stored.Prefix.ToolSpecsSHA256 == currentToolsHash
	if sameTools && slices.Equal(stored.Prefix.AddedDirs, currentPrefixOpts.ReadRules.AddedDirs()) {
		return ResumeResult{
			Session:       stored,
			ActivePrefix:  stored.Prefix,
			PrefixRebuilt: false,
			Notice:        fmt.Sprintf("resumed session %s (%d messages)", short, len(stored.History)),
		}, nil
	}

	if currentPrefixOpts.UserPrompt == (agent.UserPrompt{}) {
		currentPrefixOpts.UserPrompt = stored.Prefix.UserPrompt
	}
	rebuilt, err := agent.CapturePrefixSnapshot(currentPrefixOpts)
	if err != nil {
		return ResumeResult{}, fmt.Errorf("rebuild prefix snapshot on resume: %w", err)
	}
	changed := "tool definitions"
	if sameTools {
		changed = "added directories"
	}
	return ResumeResult{
		Session:       stored,
		ActivePrefix:  rebuilt,
		PrefixRebuilt: true,
		Notice:        fmt.Sprintf("resumed session %s (%d messages; rebuilt system prefix because %s changed)", short, len(stored.History), changed),
	}, nil
}

// Load returns the session with the full id that was saved for cwd, and lets
// this process save it again. Resume is for the user, who may give a part of
// the id and gets a prefix that fits the tools of now.
func (s *SessionStore) Load(ctx context.Context, cwd, id string) (StoredSession, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return StoredSession{}, err
	}
	stored, hashes, err := loadStoredSession(ctx, db, cleanCWD(cwd), id)
	if errors.Is(err, sql.ErrNoRows) {
		return stored, ErrSessionNotFound
	}
	if err == nil {
		s.remember(stored.Summary.ID, stored.Revision, hashes)
	}
	return stored, err
}

// unknownSession says that the session asked for is not there, others may be. elsewhere is the
// folder of the same worktree that has it, if one does. It is an ErrSessionNotFound.
type unknownSession struct{ selector, elsewhere string }

func (u unknownSession) Error() string {
	if u.elsewhere != "" {
		return fmt.Sprintf("%q is a session of %s: open kode there", u.selector, u.elsewhere)
	}
	return fmt.Sprintf("no session of this directory is called %q; /resume lists them", u.selector)
}

func (unknownSession) Is(target error) bool { return target == ErrSessionNotFound }

func (s *SessionStore) resolveSessionID(ctx context.Context, db *sql.DB, cwd, rawSelector string) (string, error) {
	sel := strings.TrimSpace(rawSelector)
	if sel == "" || strings.EqualFold(sel, "latest") {
		list, err := s.ListByCWD(ctx, cwd, 1)
		if err != nil {
			return "", err
		}
		if len(list) == 0 {
			return "", ErrSessionNotFound
		}
		return list[0].ID, nil
	}

	if len(sel) <= 3 {
		if idx, convErr := strconv.Atoi(sel); convErr == nil && idx >= 1 {
			list, err := s.ListByCWD(ctx, cwd, idx)
			if err != nil {
				return "", err
			}
			if idx == len(list) {
				return list[idx-1].ID, nil
			}
		}
	}

	// A name is looked up as SessionName stored it, which cuts a long one. An
	// exact name (rank 1) wins over one that differs only in case (rank 2).
	name := SessionName(sel)
	rows, err := db.QueryContext(ctx, `
		SELECT id, CASE WHEN id = ? THEN 0 WHEN name = ? OR id LIKE ? ESCAPE '\' THEN 1 ELSE 2 END AS rank
		FROM sessions
		WHERE cwd = ? AND (id = ? OR id LIKE ? ESCAPE '\' OR name = ? COLLATE NOCASE)
		ORDER BY rank, updated_at DESC
		LIMIT 2;`,
		sel, name, EscapeLike(sel)+"%", cwd, sel, EscapeLike(sel)+"%", name,
	)
	if err != nil {
		return "", fmt.Errorf("resolve session %q: %w", sel, err)
	}
	defer func() { _ = rows.Close() }()

	var matches []string
	var ranks []int
	for rows.Next() {
		var id string
		var rank int
		if err := rows.Scan(&id, &rank); err != nil {
			return "", err
		}
		matches, ranks = append(matches, id), append(ranks, rank)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(matches) == 0 {
		// SQLite knows only the capitals of ASCII, and no accents.
		alike, err := sessionsNamed(ctx, db, cwd, func(folded string) bool { return folded == ui.FoldName(name) })
		switch {
		case err != nil:
			return "", err
		case len(alike) == 0:
			return "", unknown(ctx, db, cwd, sel, name)
		case len(alike) == 1:
			return alike[0], nil
		}
		return "", fmt.Errorf("%w: %q", ErrAmbiguousSessionPrefix, sel)
	}
	if len(matches) == 1 || ranks[0] < ranks[1] {
		return matches[0], nil
	}
	return "", fmt.Errorf("%w: %q", ErrAmbiguousSessionPrefix, sel)
}

// unknown looks whether another folder of the worktree that cwd is in has the session.
func unknown(ctx context.Context, db *sql.DB, cwd, sel, name string) error {
	var elsewhere string
	err := db.QueryRowContext(ctx, `
		SELECT cwd FROM sessions
		WHERE worktree_root <> '' AND substr(? || '/', 1, length(worktree_root) + 1) = worktree_root || '/'
		  AND (id LIKE ? ESCAPE '\' OR name = ? COLLATE NOCASE)
		ORDER BY updated_at DESC LIMIT 1;`,
		cwd, EscapeLike(sel)+"%", name,
	).Scan(&elsewhere)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return unknownSession{sel, elsewhere}
}

// loadStoredSession also returns the hash of each stored message row.
func loadStoredSession(ctx context.Context, db *sql.DB, cwd, id string) (StoredSession, [][sha256.Size]byte, error) {
	var out StoredSession
	var hashes [][sha256.Size]byte
	var prefixRaw, toolsHash, todosRaw, createdRaw, updatedRaw string
	err := db.QueryRowContext(ctx, `
		SELECT id, cwd, worktree_root, name, title, prefix_json, tool_specs_sha256, todos_json, permission_mode, model, revision,
		       message_count, input_tokens, cached_tokens, output_tokens, created_at, updated_at
		FROM sessions
		WHERE id = ? AND cwd = ?;`,
		id, cwd,
	).Scan(
		&out.Summary.ID,
		&out.Summary.CWD,
		&out.WorktreeRoot,
		&out.Summary.Name,
		&out.Summary.Title,
		&prefixRaw,
		&toolsHash,
		&todosRaw,
		&out.Mode,
		&out.Model,
		&out.Revision,
		&out.Summary.MessageCount,
		&out.Summary.Usage.InputTokens,
		&out.Summary.Usage.CachedInputTokens,
		&out.Summary.Usage.OutputTokens,
		&createdRaw,
		&updatedRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredSession{}, nil, ErrSessionNotFound
	}
	if err != nil {
		return StoredSession{}, nil, fmt.Errorf("load session %s: %w", id, err)
	}
	if err := json.Unmarshal([]byte(prefixRaw), &out.Prefix); err != nil {
		return StoredSession{}, nil, fmt.Errorf("decode session prefix %s: %w", id, err)
	}
	if trimmedTodos := strings.TrimSpace(todosRaw); trimmedTodos != "" && trimmedTodos != "[]" {
		var rawTodos []ui.TodoItem
		if err := json.Unmarshal([]byte(trimmedTodos), &rawTodos); err != nil {
			return StoredSession{}, nil, fmt.Errorf("decode session todos %s: %w", id, err)
		}
		validatedTodos, err := ui.ValidateTodoItems(rawTodos)
		if err != nil {
			return StoredSession{}, nil, fmt.Errorf("invalid session todos %s: %w", id, err)
		}
		out.Todos = validatedTodos
	}
	if out.Prefix.ToolSpecsSHA256 == "" {
		out.Prefix.ToolSpecsSHA256 = toolsHash
	}
	out.Summary.Title = cmp.Or(out.Summary.Name, out.Summary.Title)
	out.Summary.CreatedAt = ParseStoredTime(createdRaw)
	out.Summary.UpdatedAt = ParseStoredTime(updatedRaw)

	rows, err := db.QueryContext(ctx,
		`SELECT message_json FROM session_messages WHERE session_id = ? ORDER BY seq ASC;`,
		id,
	)
	if err != nil {
		return StoredSession{}, nil, fmt.Errorf("load session_messages %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return StoredSession{}, nil, fmt.Errorf("scan session_messages %s: %w", id, err)
		}
		var msg llm.Message
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			return StoredSession{}, nil, fmt.Errorf("decode session_message %s: %w", id, err)
		}
		out.History = append(out.History, msg)
		hashes = append(hashes, sha256.Sum256([]byte(raw)))
	}
	if err := rows.Err(); err != nil {
		return StoredSession{}, nil, fmt.Errorf("iterate session_messages %s: %w", id, err)
	}
	return out, hashes, nil
}

func cleanCWD(cwd string) string {
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

// deriveSessionTitle is the first thing that the user typed, also when it stands in a
// summary now.
func deriveSessionTitle(history []llm.Message) string {
	texts := agent.KeptWords(history)
	for _, m := range history {
		if m.Role == llm.RoleUser && !strings.HasPrefix(m.Content, checkpointHeader) {
			texts = append(texts, m.Content)
		}
	}
	for _, text := range texts {
		if text = strings.TrimSpace(ui.TypedText(strings.TrimSuffix(text, agent.AgedImagesNote))); text != "" {
			return SessionName(text)
		}
	}
	if len(history) > 0 && strings.HasPrefix(history[0].Content, checkpointHeader) {
		return "(compacted session)"
	}
	return "(nothing said yet)"
}

// SessionName is text as the one line, of limited length, that names a session. A letter
// with its marks counts once, however it was typed.
func SessionName(text string) string {
	collapsed := norm.NFC.String(strings.Join(strings.Fields(text), " "))
	whole := 0 // up to where no emoji of several runes is cut
	for g := uniseg.NewGraphemes(collapsed); g.Next(); {
		_, to := g.Positions()
		if utf8.RuneCountInString(collapsed[:to]) > maxSessionTitleRunes {
			return collapsed[:whole] + "..."
		}
		whole = to
	}
	return collapsed
}

// NewSessionName is text as the name the user gives a session, and refuses
// what /resume would read as something else than a name.
func NewSessionName(text string) (string, error) {
	name := SessionName(text)
	if name == "" {
		return "", errors.New("a session name cannot be empty")
	}
	if _, err := strconv.Atoi(name); err == nil || strings.EqualFold(name, "latest") {
		return "", errors.New(`a session name cannot be a number or "latest": /resume reads those as a place in the list`)
	}
	if verb, _, _ := strings.Cut(name, " "); strings.EqualFold(verb, "search") || strings.EqualFold(verb, "delete") {
		return "", errors.New(`a session name cannot begin with "search" or "delete": /resume reads those as commands`)
	}
	return name, nil
}

const checkpointHeader = ui.CheckpointHeader

// CheckpointSummary returns the compaction summary at the head of a compacted
// history (the text inside its <checkpoint> fence), or "" when the history
// does not start with a checkpoint.
func CheckpointSummary(history []llm.Message) string {
	if len(history) == 0 || history[0].Role != llm.RoleUser || !strings.HasPrefix(history[0].Content, checkpointHeader) {
		return ""
	}
	_, body, ok := strings.Cut(history[0].Content, "<checkpoint>\n")
	if !ok {
		return ""
	}
	body, _, _ = strings.Cut(body, "\n</checkpoint>")
	return strings.TrimSpace(body)
}
