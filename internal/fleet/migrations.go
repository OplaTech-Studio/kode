package fleet

import "github.com/OplaTech-Studio/kode/internal/sqlite"

// Migrations are those of fleet.db, which has versions of its own.
func Migrations() []sqlite.Migration {
	return []sqlite.Migration{{
		Version: 1,
		Name:    "background sessions",
		SQL: `
CREATE TABLE sessions (
	id          TEXT PRIMARY KEY,
	session_id  TEXT NOT NULL,
	name        TEXT NOT NULL,
	prompt      TEXT NOT NULL,
	origin      TEXT NOT NULL,
	cwd         TEXT NOT NULL,
	worktree    TEXT NOT NULL,
	branch      TEXT NOT NULL,
	state       TEXT NOT NULL,
	waiting     TEXT NOT NULL DEFAULT '',
	in_turn     INTEGER NOT NULL DEFAULT 0,
	summary     TEXT NOT NULL,
	result      TEXT NOT NULL DEFAULT '',
	question    TEXT NOT NULL DEFAULT '',
	question_id TEXT NOT NULL DEFAULT '',
	since       INTEGER NOT NULL,
	model       TEXT NOT NULL,
	provider    TEXT NOT NULL,
	effort      TEXT NOT NULL,
	mode        TEXT NOT NULL,
	unwatched   INTEGER NOT NULL,
	usage       TEXT NOT NULL,
	limits      TEXT NOT NULL,
	launch      TEXT NOT NULL,
	pinned      INTEGER NOT NULL DEFAULT 0,
	position    INTEGER NOT NULL,
	created     INTEGER NOT NULL,
	updated     INTEGER NOT NULL,
	pid         INTEGER NOT NULL DEFAULT 0,
	birth       TEXT NOT NULL DEFAULT '',
	started     INTEGER NOT NULL DEFAULT 0,
	attached_by TEXT NOT NULL DEFAULT '',
	socket      TEXT NOT NULL DEFAULT '',
	key         TEXT NOT NULL DEFAULT '',
	slot        INTEGER NOT NULL DEFAULT 0,
	queued_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX sessions_transcript ON sessions (session_id);
CREATE TABLE inbox (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	session     TEXT NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
	resume      INTEGER NOT NULL,
	text        TEXT NOT NULL,
	images      TEXT NOT NULL,
	question_id TEXT NOT NULL,
	sent        INTEGER NOT NULL,
	taken       INTEGER NOT NULL DEFAULT 0,
	taken_rev   INTEGER NOT NULL DEFAULT 0,
	done        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX inbox_waiting ON inbox (session, done, taken);
CREATE TABLE events (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	session TEXT NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
	at      INTEGER NOT NULL,
	kind    TEXT NOT NULL,
	detail  TEXT NOT NULL
);
CREATE INDEX events_session ON events (session, id);`,
	}}
}
