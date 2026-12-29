package memory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// FactOrigin distinguishes facts created locally by kode from read-only facts
// mirrored from kode server's Graphiti knowledge graph.
type FactOrigin string

const (
	OriginLocal  FactOrigin = "local"
	OriginServer FactOrigin = "server"
)

const (
	// OutboxOpAddEpisode queues an episode for idempotent ingestion via POST /memory/add.
	OutboxOpAddEpisode = "add_episode"
	// OutboxOpInvalidateEdge queues POST /edges/{uuid}/invalidate for a server fact.
	OutboxOpInvalidateEdge = "invalidate_edge"
)

var (
	// ErrFactNotFound is returned when Invalidate or SupersedesID names an unknown fact ID.
	ErrFactNotFound = errors.New("memory fact not found")
	// ErrReadOnlyFact is returned when local code attempts to edit or invalidate a server-owned fact.
	ErrReadOnlyFact = errors.New("server-extracted memory fact is read-only locally")
	// ErrFactInactive is returned when SupersedesID names a fact that is already
	// superseded or invalidated; the error text names what replaced it.
	ErrFactInactive = errors.New("memory fact is no longer active")
)

// FactInput specifies a structured temporal relation to record in local SQLite.
type FactInput struct {
	Subject      string
	Relation     string
	Object       string
	Detail       string
	SupersedesID string
}

// FactRecord represents one temporal relation stored in the local memory graph.
type FactRecord struct {
	ID            string
	Subject       string
	Relation      string
	Object        string
	Detail        string
	Origin        FactOrigin
	ValidFrom     time.Time
	InvalidatedAt *time.Time
}

// EpisodeInput holds a raw episode note recorded for a session.
type EpisodeInput struct {
	SessionID string
	Content   string
}

// Engine is kode's local-first Temporal Memory contract.
type Engine interface {
	Search(ctx context.Context, query string, limit int) ([]FactRecord, error)
	UpsertFact(ctx context.Context, in FactInput) (FactRecord, error)
	// Invalidate retires a fact. A local fact changes at once; a server fact is
	// only queued for the server (serverQueued) and its local mirror changes
	// when the feed returns it.
	Invalidate(ctx context.Context, factID string, reason string) (serverQueued bool, err error)
	RecordEpisode(ctx context.Context, in EpisodeInput) error
}

// OutboxEntry is one pending FIFO operation in mem_sync_outbox, bound to the
// remote_repo_key it was queued for.
type OutboxEntry struct {
	Seq           int64
	JobID         string
	Op            string
	RemoteRepoKey string
	Message       string
	SessionID     string
	EdgeUUID      string
	Reason        string
	CreatedAt     time.Time
}

// ServerFact describes one hydrated RELATES_TO edge from kode server
// (/facts/snapshot or /facts/feed), or a local fact on its way there.
type ServerFact struct {
	UUID      string
	Source    string
	Relation  string
	Target    string
	Fact      string
	ValidAt   time.Time
	InvalidAt *time.Time
}

// FeedChange represents one ordered change event from GET /projects/{id}/facts/feed.
type FeedChange struct {
	Seq  int64
	Op   string // "upsert", "delete", or "reset"
	UUID string
	Fact *ServerFact
}

// SyncCursor tracks snapshot bootstrap and incremental feed position for a remote_repo_key.
type SyncCursor struct {
	RemoteRepoKey  string
	ProjectID      string
	ServerURL      string
	Instance       string // of the server's database, "" when it does not say
	SnapshotDone   bool
	SnapshotCursor string
	AfterSeq       int64
}

// GraphStats summarizes local temporal memory state for /doctor and the
// /memory menu. "Active" means invalidated_at IS NULL.
type GraphStats struct {
	ActiveFacts int
	// ServerFacts and LocalFacts split ActiveFacts by origin.
	ServerFacts int
	LocalFacts  int
	// TotalFacts counts every stored fact; InvalidatedFacts = Total - Active.
	TotalFacts       int
	InvalidatedFacts int
	// Entities counts the entities that appear in at least one stored fact.
	Entities      int
	OutboxPending int
	DeadLetter    int
	// LocalOnly counts the active facts of this machine that the server has not
	// confirmed: it takes no facts as they are, or they are on their way.
	LocalOnly int
	// OutboxTaken counts what the server took and has not worked through yet,
	// OutboxFailed what it failed at last time, and OutboxError says why.
	OutboxTaken  int
	OutboxFailed int
	OutboxError  string
	// LastPull is when a pull last changed the server mirror (zero if never).
	LastPull time.Time
}

// FactsSummary renders the fact counts for /doctor, e.g. "1 active fact (0 server)".
func (st GraphStats) FactsSummary() string {
	return fmt.Sprintf("%s (%d server)", plural(st.ActiveFacts, "active fact"), st.ServerFacts)
}

// OutboxSummary renders the outbox counts for /doctor.
func (st GraphStats) OutboxSummary() string {
	out := fmt.Sprintf("%d waiting to be sent", st.OutboxPending)
	if st.DeadLetter > 0 {
		out += fmt.Sprintf(", %d that the server does not take", st.DeadLetter)
	}
	if failed := st.ServerFailure(); failed != "" {
		out += ", " + failed
	}
	return out
}

// ServerFailure is "4 facts failed at the server: <reason>", or "".
func (st GraphStats) ServerFailure() string {
	if st.OutboxFailed == 0 {
		return ""
	}
	return plural(st.OutboxFailed, "fact") + " failed at the server: " + st.OutboxError
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// MirrorStore is the persistence contract used by remotesync to push outbox items
// and apply snapshot/feed facts into the local SQLite mirror.
type MirrorStore interface {
	// PendingOutbox returns pending rows queued for remoteRepoKey in FIFO order.
	// Rows that cannot be decoded are moved to dead-letter, never returned.
	PendingOutbox(ctx context.Context, remoteRepoKey string, limit int) ([]OutboxEntry, error)
	AckOutbox(ctx context.Context, seq int64) error
	// MarkOutboxTaken, TakenOutbox and FailedOutbox follow a row from when the
	// server took it until the server has worked through it.
	MarkOutboxTaken(ctx context.Context, seq int64) error
	TakenOutbox(ctx context.Context, remoteRepoKey string, limit int) ([]OutboxEntry, error)
	FailedOutbox(ctx context.Context, item OutboxEntry, reason string, resend bool) error
	DeadLetterOutbox(ctx context.Context, seq int64, reason string) error
	// UnsentFacts returns local facts of remoteRepoKey that the server does not have
	// as they are now, without credentials. FactsSent notes that it took them, and
	// DropFactEpisodes forgets the sentences that were queued for the same facts.
	UnsentFacts(ctx context.Context, remoteRepoKey string, limit int) ([]ServerFact, error)
	FactsSent(ctx context.Context, facts []ServerFact) error
	// FactsRefused notes that it will never take them, and OnlyHere reports whether
	// there is a current fact that it may not know.
	FactsRefused(ctx context.Context, facts []ServerFact) error
	OnlyHere(ctx context.Context, remoteRepoKey string) (bool, error)
	// FactsLeave notes that facts are on their way, or that they did not arrive.
	FactsLeave(ctx context.Context, facts []ServerFact, arrived bool) error
	DropFactEpisodes(ctx context.Context, remoteRepoKey string) error
	// ClaimUnkeyedOutbox binds pending rows and local facts that have no key to
	// remoteRepoKey.
	ClaimUnkeyedOutbox(ctx context.Context, remoteRepoKey string) error
	// CountOutboxForOtherKeys counts what waits for a key other than remoteRepoKey:
	// pending rows and unsent facts.
	CountOutboxForOtherKeys(ctx context.Context, remoteRepoKey string) (int, error)
	// DropOutboxForOtherKeys forgets what waits for a key other than remoteRepoKey.
	// The facts stay on this machine.
	DropOutboxForOtherKeys(ctx context.Context, remoteRepoKey string) error
	// FactsByID returns those of the facts with ids that are known here, also when
	// they have ended.
	FactsByID(ctx context.Context, ids []string) (map[string]FactRecord, error)
	LoadCursor(ctx context.Context, remoteRepoKey string) (SyncCursor, bool, error)
	ApplySnapshotPage(ctx context.Context, cursor SyncCursor, facts []ServerFact) error
	ApplyFeedBatch(ctx context.Context, cursor SyncCursor, changes []FeedChange) error
	PurgeServerFacts(ctx context.Context) error
	// AdoptServerFacts takes the facts of oldKey along to newKey.
	AdoptServerFacts(ctx context.Context, oldKey, newKey string) error
	Stats(ctx context.Context) (GraphStats, error)
}

// DBProvider abstracts lazy *sql.DB acquisition (implemented by *sqlite.LazyDB).
type DBProvider interface {
	DB(ctx context.Context) (*sql.DB, error)
}

const migrationV3MemorySQL = `
CREATE TABLE sessions (
	id                TEXT PRIMARY KEY,
	cwd               TEXT NOT NULL,
	worktree_root     TEXT NOT NULL,
	title             TEXT NOT NULL DEFAULT '',
	prefix_json       TEXT NOT NULL,
	tool_specs_sha256 TEXT NOT NULL,
	system_sha256     TEXT NOT NULL,
	message_count     INTEGER NOT NULL DEFAULT 0,
	input_tokens      INTEGER NOT NULL DEFAULT 0,
	cached_tokens     INTEGER NOT NULL DEFAULT 0,
	output_tokens     INTEGER NOT NULL DEFAULT 0,
	created_at        TEXT NOT NULL,
	updated_at        TEXT NOT NULL
);
CREATE INDEX idx_sessions_cwd_updated
	ON sessions(cwd, updated_at DESC);

CREATE TABLE session_messages (
	session_id   TEXT NOT NULL,
	seq          INTEGER NOT NULL,
	message_json TEXT NOT NULL,
	created_at   TEXT NOT NULL,
	PRIMARY KEY (session_id, seq),
	FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE TABLE mem_entities (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT NOT NULL COLLATE NOCASE UNIQUE,
	summary    TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE mem_relations (
	rowid_pk            INTEGER PRIMARY KEY AUTOINCREMENT,
	id                  TEXT NOT NULL UNIQUE,
	subject_id          INTEGER NOT NULL REFERENCES mem_entities(id),
	subject             TEXT NOT NULL,
	relation            TEXT NOT NULL,
	object_id           INTEGER NOT NULL REFERENCES mem_entities(id),
	object              TEXT NOT NULL,
	detail              TEXT NOT NULL DEFAULT '',
	origin              TEXT NOT NULL DEFAULT 'local',
	valid_from          TEXT NOT NULL,
	invalidated_at      TEXT,
	invalidation_reason TEXT NOT NULL DEFAULT '',
	created_at          TEXT NOT NULL
);
CREATE INDEX idx_mem_relations_subject_active
	ON mem_relations(subject_id) WHERE invalidated_at IS NULL;
CREATE INDEX idx_mem_relations_object_active
	ON mem_relations(object_id) WHERE invalidated_at IS NULL;
CREATE INDEX idx_mem_relations_origin
	ON mem_relations(origin);

CREATE VIRTUAL TABLE mem_relations_fts USING fts5(
	subject,
	relation,
	object,
	detail,
	tokenize = 'unicode61 tokenchars ''_.-'''
);

CREATE TRIGGER trg_mem_relations_ai AFTER INSERT ON mem_relations BEGIN
	INSERT INTO mem_relations_fts(rowid, subject, relation, object, detail)
	VALUES (new.rowid_pk, new.subject, new.relation, new.object, new.detail);
END;

CREATE TRIGGER trg_mem_relations_ad AFTER DELETE ON mem_relations BEGIN
	DELETE FROM mem_relations_fts WHERE rowid = old.rowid_pk;
END;

CREATE TRIGGER trg_mem_relations_au AFTER UPDATE OF subject, relation, object, detail ON mem_relations BEGIN
	DELETE FROM mem_relations_fts WHERE rowid = old.rowid_pk;
	INSERT INTO mem_relations_fts(rowid, subject, relation, object, detail)
	VALUES (new.rowid_pk, new.subject, new.relation, new.object, new.detail);
END;

CREATE TABLE mem_episodes (
	id         TEXT PRIMARY KEY,
	session_id TEXT NOT NULL DEFAULT '',
	content    TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE TABLE mem_sync_outbox (
	seq          INTEGER PRIMARY KEY AUTOINCREMENT,
	job_id       TEXT NOT NULL UNIQUE,
	op           TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	created_at   TEXT NOT NULL
);

CREATE TABLE mem_sync_cursor (
	remote_repo_key TEXT PRIMARY KEY,
	project_id      TEXT NOT NULL,
	snapshot_done   INTEGER NOT NULL DEFAULT 0,
	snapshot_cursor TEXT NOT NULL DEFAULT '',
	after_seq       INTEGER NOT NULL DEFAULT 0,
	updated_at      TEXT NOT NULL
);
`

// migrationV4MemorySQL must never change once released (its checksum is stored
// in state.db). It:
//   - rebuilds mem_relations_fts with the default unicode61 tokenizer, which
//     splits on '_', '.' and '-', so "logger" finds "uses_logger";
//   - binds each outbox row to the remote_repo_key it was queued for and adds a
//     dead-letter state with the last error. Rows queued before this version
//     keep an empty key; remotesync binds them on the first trust check to the
//     key remote.yaml already trusted (or the key being confirmed), so a later
//     key change still asks before anything is sent elsewhere;
//   - records the server URL with the feed cursor. Cursors from before this
//     version have an empty URL, so the first sync re-reads the snapshot once;
//   - adds sessions.revision for concurrent-resume detection (existing rows
//     start at 0, new rows at 1) and drops the never-read system_sha256 column
//     (the hash stays inside prefix_json).
const migrationV4MemorySQL = `
DROP TRIGGER trg_mem_relations_ai;
DROP TRIGGER trg_mem_relations_ad;
DROP TRIGGER trg_mem_relations_au;
DROP TABLE mem_relations_fts;

CREATE VIRTUAL TABLE mem_relations_fts USING fts5(
	subject,
	relation,
	object,
	detail,
	tokenize = 'unicode61'
);

INSERT INTO mem_relations_fts(rowid, subject, relation, object, detail)
	SELECT rowid_pk, subject, relation, object, detail FROM mem_relations;

CREATE TRIGGER trg_mem_relations_ai AFTER INSERT ON mem_relations BEGIN
	INSERT INTO mem_relations_fts(rowid, subject, relation, object, detail)
	VALUES (new.rowid_pk, new.subject, new.relation, new.object, new.detail);
END;

CREATE TRIGGER trg_mem_relations_ad AFTER DELETE ON mem_relations BEGIN
	DELETE FROM mem_relations_fts WHERE rowid = old.rowid_pk;
END;

CREATE TRIGGER trg_mem_relations_au AFTER UPDATE OF subject, relation, object, detail ON mem_relations BEGIN
	DELETE FROM mem_relations_fts WHERE rowid = old.rowid_pk;
	INSERT INTO mem_relations_fts(rowid, subject, relation, object, detail)
	VALUES (new.rowid_pk, new.subject, new.relation, new.object, new.detail);
END;

ALTER TABLE mem_sync_outbox ADD COLUMN remote_repo_key TEXT NOT NULL DEFAULT '';
ALTER TABLE mem_sync_outbox ADD COLUMN state TEXT NOT NULL DEFAULT 'pending';
ALTER TABLE mem_sync_outbox ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_mem_sync_outbox_pending
	ON mem_sync_outbox(remote_repo_key, seq) WHERE state = 'pending';

ALTER TABLE mem_sync_cursor ADD COLUMN server_url TEXT NOT NULL DEFAULT '';

ALTER TABLE sessions ADD COLUMN revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions DROP COLUMN system_sha256;
`

// migrationV7SessionTodosSQL adds todos_json to sessions so /resume restores
// the main agent's checklist.
const migrationV7SessionTodosSQL = `
ALTER TABLE sessions ADD COLUMN todos_json TEXT NOT NULL DEFAULT '[]';
`

// migrationV11SessionPermissionModeSQL keeps the permission mode a session was
// in, for kode --resume; it is empty for one saved before.
const migrationV11SessionPermissionModeSQL = `
ALTER TABLE sessions ADD COLUMN permission_mode TEXT NOT NULL DEFAULT '';
`

// migrationV15SessionModelSQL keeps the model a session used, as /model takes it
// ("name level"), for kode --resume; it is empty for one saved before.
const migrationV15SessionModelSQL = `
ALTER TABLE sessions ADD COLUMN model TEXT NOT NULL DEFAULT '';
`

// migrationV9MemoryDiacriticsSQL rebuilds mem_relations_fts so that a search
// without accents finds accented words: the default removes only one mark from
// a letter, and a Vietnamese one often carries two. The triggers stay.
const migrationV9MemoryDiacriticsSQL = `
DROP TABLE mem_relations_fts;

CREATE VIRTUAL TABLE mem_relations_fts USING fts5(
	subject,
	relation,
	object,
	detail,
	tokenize = 'unicode61 remove_diacritics 2'
);

INSERT INTO mem_relations_fts(rowid, subject, relation, object, detail)
	SELECT rowid_pk, subject, relation, object, detail FROM mem_relations;
`

// migrationV10SessionNamesAndSearchSQL lets the user name a session and search
// what was said in it. The messages get a key of their own, since the row ids
// the search table refers to may change without one (VACUUM). The search
// table keeps no second copy of the text, and leaves out what tools returned.
// The tokenizer takes marks off letters, but the Vietnamese đ is one letter.
const migrationV10SessionNamesAndSearchSQL = `
ALTER TABLE sessions ADD COLUMN name TEXT NOT NULL DEFAULT '';

CREATE TABLE session_messages_keyed (
	id           INTEGER PRIMARY KEY,
	session_id   TEXT NOT NULL,
	seq          INTEGER NOT NULL,
	message_json TEXT NOT NULL,
	created_at   TEXT NOT NULL,
	UNIQUE (session_id, seq),
	FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);
INSERT INTO session_messages_keyed (session_id, seq, message_json, created_at)
	SELECT session_id, seq, message_json, created_at FROM session_messages
	WHERE session_id IN (SELECT id FROM sessions) ORDER BY session_id, seq;
DROP TABLE session_messages;
ALTER TABLE session_messages_keyed RENAME TO session_messages;

CREATE VIRTUAL TABLE session_messages_fts USING fts5(
	content,
	content = '',
	contentless_delete = 1,
	tokenize = 'unicode61 remove_diacritics 2'
);
INSERT INTO session_messages_fts(rowid, content)
	SELECT id, replace(replace(json_extract(message_json, '$.content'), 'đ', 'd'), 'Đ', 'D') FROM session_messages
	WHERE CASE WHEN json_valid(message_json) THEN json_extract(message_json, '$.role') IN ('user', 'assistant') END;

CREATE TRIGGER trg_session_messages_ai AFTER INSERT ON session_messages
WHEN json_extract(new.message_json, '$.role') IN ('user', 'assistant') BEGIN
	INSERT INTO session_messages_fts(rowid, content)
	VALUES (new.id, replace(replace(json_extract(new.message_json, '$.content'), 'đ', 'd'), 'Đ', 'D'));
END;

CREATE TRIGGER trg_session_messages_ad AFTER DELETE ON session_messages BEGIN
	DELETE FROM session_messages_fts WHERE rowid = old.id;
END;
`

// migrationV16MemoryFactsSentSQL records for each local fact whether the server
// has it: 0 for never, 1 for as it is, 2 for before it changed. All facts from
// before start at 0 and are sent once. A cursor belongs to one database of the
// server from now on.
const migrationV16MemoryFactsSentSQL = `
ALTER TABLE mem_relations ADD COLUMN sync_state INTEGER NOT NULL DEFAULT 0;
ALTER TABLE mem_sync_cursor ADD COLUMN instance TEXT NOT NULL DEFAULT '';
`

// migrationV17MemoryFactsProjectSQL binds each local fact to the project of the
// server it goes to, as outbox rows are: a directory can come to hold another
// repository. ” is a fact from before, or from when no key was known.
const migrationV17MemoryFactsProjectSQL = `
ALTER TABLE mem_relations ADD COLUMN remote_repo_key TEXT NOT NULL DEFAULT '';
`

// migrationV18SharedWorkSQL keeps what the machines of a user share beside facts:
// which own items the server has, as they were in stamp, and what the others have
// there. taken is the version of a session that this machine has gone on with.
const migrationV18SharedWorkSQL = `
CREATE TABLE shared_work (
	kind       TEXT NOT NULL,
	id         TEXT NOT NULL,
	mine       INTEGER NOT NULL,
	stamp      TEXT NOT NULL DEFAULT '',
	title      TEXT NOT NULL DEFAULT '',
	meta_json  TEXT NOT NULL DEFAULT '{}',
	content    TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL DEFAULT '',
	taken      TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (kind, id)
);
CREATE TABLE shared_work_seen (
	source TEXT NOT NULL,
	seq    INTEGER NOT NULL
);
`

// Migrations returns the immutable SQLite schema migrations owned by package memory
// (starting at Version 3 after codeindex's Versions 1 and 2).
func Migrations() []sqlite.Migration {
	return []sqlite.Migration{
		{
			Version: 3,
			Name:    "memory_sessions_temporal_graph_sync",
			SQL:     migrationV3MemorySQL,
		},
		{
			Version: 4,
			Name:    "memory_fts_tokenizer_outbox_binding_session_revision",
			SQL:     migrationV4MemorySQL,
		},
		{
			Version: 7,
			Name:    "memory_session_todos",
			SQL:     migrationV7SessionTodosSQL,
		},
		{
			Version: 9,
			Name:    "memory_fts_all_diacritics",
			SQL:     migrationV9MemoryDiacriticsSQL,
		},
		{
			Version: 10,
			Name:    "memory_session_names_and_search",
			SQL:     migrationV10SessionNamesAndSearchSQL,
		},
		{
			Version: 11,
			Name:    "memory_session_permission_mode",
			SQL:     migrationV11SessionPermissionModeSQL,
		},
		{
			Version: 15,
			Name:    "memory_session_model",
			SQL:     migrationV15SessionModelSQL,
		},
		{
			Version: 16,
			Name:    "memory_facts_sent",
			SQL:     migrationV16MemoryFactsSentSQL,
		},
		{
			Version: 17,
			Name:    "memory_facts_project",
			SQL:     migrationV17MemoryFactsProjectSQL,
		},
		{
			Version: 18,
			Name:    "memory_shared_work",
			SQL:     migrationV18SharedWorkSQL,
		},
	}
}

// FormatStoredTime writes t with all nine fraction digits, so that SQL sorts
// the text in time order; RFC3339Nano drops zeros, and "05Z" sorts after "05.5Z".
func FormatStoredTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
}

// ParseStoredTime parses an RFC 3339 timestamp written by this package,
// returning the zero time for anything else.
func ParseStoredTime(raw string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

// EscapeLike escapes s for a SQL LIKE pattern used with ESCAPE '\'.
func EscapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

var (
	uuidMu      sync.Mutex
	uuidLastMS  uint64
	uuidCounter uint16
)

// DerivedUUID is an RFC 9562 Version 8 UUID that follows from what: the same one
// on every machine.
func DerivedUUID(what string) string {
	sum := sha256.Sum256([]byte(what))
	sum[6], sum[8] = sum[6]&0x0f|0x80, sum[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// NewUUIDv7 generates an RFC 9562 Version 7 UUID ordered monotonically even across
// calls within the same millisecond.
func NewUUIDv7() string {
	var raw [16]byte
	_, _ = rand.Read(raw[8:])

	nowMS := uint64(max(0, time.Now().UnixMilli()))

	uuidMu.Lock()
	switch {
	case nowMS > uuidLastMS:
		uuidLastMS = nowMS
		uuidCounter = 0
	default:
		uuidCounter++
		if uuidCounter > 0x0fff {
			uuidLastMS++
			uuidCounter = 0
		}
	}
	ms := uuidLastMS
	seq := uuidCounter
	uuidMu.Unlock()

	raw[0] = byte(ms >> 40)
	raw[1] = byte(ms >> 32)
	raw[2] = byte(ms >> 24)
	raw[3] = byte(ms >> 16)
	raw[4] = byte(ms >> 8)
	raw[5] = byte(ms)

	binary.BigEndian.PutUint16(raw[6:8], 0x7000|(seq&0x0fff))
	raw[8] = (raw[8] & 0x3f) | 0x80

	var dst [36]byte
	hex.Encode(dst[0:8], raw[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], raw[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], raw[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], raw[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], raw[10:16])
	return string(dst[:])
}
