// Package team keeps what agents that work together share: the runs, their
// members, the task board, the mailbox and the log of events, in the project's
// state.db. It decides who may do what with a task and whether a message was
// read; what the tasks are is for the models to say.
package team

import "github.com/OplaTech-Studio/kode/internal/sqlite"

// migrationSQL must never change once released: its checksum is in state.db.
const migrationSQL = `
CREATE TABLE team_runs (
	id          TEXT PRIMARY KEY,
	kind        TEXT NOT NULL,
	session_id  TEXT NOT NULL,
	goal        TEXT NOT NULL,
	state       TEXT NOT NULL,
	limits_json TEXT NOT NULL,
	worked_ms   INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL
);
CREATE INDEX idx_team_runs_session ON team_runs(session_id, created_at DESC);

CREATE TABLE team_members (
	run_id        TEXT NOT NULL REFERENCES team_runs(id) ON DELETE CASCADE,
	name          TEXT NOT NULL,
	spec_json     TEXT NOT NULL,
	state         TEXT NOT NULL,
	detail        TEXT NOT NULL DEFAULT '',
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	cached_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd      REAL NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (run_id, name)
);

CREATE TABLE team_tasks (
	run_id        TEXT NOT NULL REFERENCES team_runs(id) ON DELETE CASCADE,
	id            INTEGER NOT NULL,
	title         TEXT NOT NULL,
	description   TEXT NOT NULL DEFAULT '',
	state         TEXT NOT NULL,
	owner         TEXT NOT NULL DEFAULT '',
	accept_json   TEXT NOT NULL DEFAULT '[]',
	evidence_json TEXT NOT NULL DEFAULT '[]',
	note          TEXT NOT NULL DEFAULT '',
	created_by    TEXT NOT NULL,
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (run_id, id)
);

CREATE TABLE team_task_deps (
	run_id     TEXT NOT NULL,
	task_id    INTEGER NOT NULL,
	depends_on INTEGER NOT NULL,
	PRIMARY KEY (run_id, task_id, depends_on),
	FOREIGN KEY (run_id, task_id) REFERENCES team_tasks(run_id, id) ON DELETE CASCADE,
	FOREIGN KEY (run_id, depends_on) REFERENCES team_tasks(run_id, id) ON DELETE CASCADE
);

CREATE TABLE team_messages (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id       TEXT NOT NULL REFERENCES team_runs(id) ON DELETE CASCADE,
	sender       TEXT NOT NULL,
	recipient    TEXT NOT NULL,
	kind         TEXT NOT NULL,
	body         TEXT NOT NULL,
	dedupe_key   TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	delivered_at INTEGER,
	UNIQUE (run_id, dedupe_key)
);
CREATE INDEX idx_team_messages_unread
	ON team_messages(run_id, recipient, id) WHERE delivered_at IS NULL;

CREATE TABLE team_events (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id  TEXT NOT NULL REFERENCES team_runs(id) ON DELETE CASCADE,
	at      INTEGER NOT NULL,
	kind    TEXT NOT NULL,
	agent   TEXT NOT NULL DEFAULT '',
	task_id INTEGER NOT NULL DEFAULT 0,
	detail  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_team_events_run ON team_events(run_id, id);
`

// Migrations are the tables of this package in state.db.
func Migrations() []sqlite.Migration {
	return []sqlite.Migration{{Version: 12, Name: "team_board_and_mailbox", SQL: migrationSQL}}
}
