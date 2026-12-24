package teamwork

import "github.com/OplaTech-Studio/kode/internal/sqlite"

// migrationSQL must never change once released: its checksum is in state.db.
//
// Rows of evidence and gates are inserted once per round, so nothing can be
// counted twice. Only the row of a command that could not run is taken out again,
// to try it once more. The rows with the empty milestone belong to the final
// audit, and the evidence row with the empty command lists the changed files.
const migrationSQL = `
CREATE TABLE teamwork_runs (
	id           TEXT PRIMARY KEY,
	goal         TEXT NOT NULL,
	state        TEXT NOT NULL,
	reason       TEXT NOT NULL DEFAULT '',
	spec_version INTEGER NOT NULL DEFAULT 0,
	plan_version INTEGER NOT NULL DEFAULT 0,
	base         TEXT NOT NULL DEFAULT '',
	location     TEXT NOT NULL DEFAULT '',
	audit_round  INTEGER NOT NULL DEFAULT 0,
	limits_json  TEXT NOT NULL,
	active_ms    INTEGER NOT NULL DEFAULT 0,
	revision     INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
);

CREATE TABLE teamwork_specs (
	run_id      TEXT NOT NULL REFERENCES teamwork_runs(id),
	version     INTEGER NOT NULL,
	text        TEXT NOT NULL,
	created_at  INTEGER NOT NULL,
	approved_at INTEGER,
	PRIMARY KEY (run_id, version)
);

CREATE TABLE teamwork_milestones (
	run_id       TEXT NOT NULL REFERENCES teamwork_runs(id),
	id           TEXT NOT NULL,
	position     INTEGER NOT NULL,
	spec_version INTEGER NOT NULL,
	state        TEXT NOT NULL,
	round        INTEGER NOT NULL DEFAULT 0,
	base         TEXT NOT NULL DEFAULT '',
	reason       TEXT NOT NULL DEFAULT '',
	plan_json    TEXT NOT NULL,
	handoff_json TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, id)
);

CREATE TABLE teamwork_tasks (
	run_id       TEXT NOT NULL,
	milestone_id TEXT NOT NULL,
	id           TEXT NOT NULL,
	position     INTEGER NOT NULL,
	round        INTEGER NOT NULL,
	state        TEXT NOT NULL,
	reason       TEXT NOT NULL DEFAULT '',
	body_json    TEXT NOT NULL,
	PRIMARY KEY (run_id, milestone_id, id),
	FOREIGN KEY (run_id, milestone_id) REFERENCES teamwork_milestones(run_id, id)
);

CREATE TABLE teamwork_evidence (
	run_id       TEXT NOT NULL REFERENCES teamwork_runs(id),
	milestone_id TEXT NOT NULL,
	round        INTEGER NOT NULL,
	command      TEXT NOT NULL,
	exit_code    INTEGER NOT NULL,
	output       TEXT NOT NULL,
	accepted     TEXT NOT NULL DEFAULT '',
	at           INTEGER NOT NULL,
	PRIMARY KEY (run_id, milestone_id, round, command)
);

CREATE TABLE teamwork_gates (
	run_id       TEXT NOT NULL REFERENCES teamwork_runs(id),
	milestone_id TEXT NOT NULL,
	round        INTEGER NOT NULL,
	gate         TEXT NOT NULL,
	passed       INTEGER NOT NULL,
	answer_json  TEXT NOT NULL,
	accepted     TEXT NOT NULL DEFAULT '',
	at           INTEGER NOT NULL,
	PRIMARY KEY (run_id, milestone_id, round, gate)
);

CREATE TABLE teamwork_agents (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id        TEXT NOT NULL REFERENCES teamwork_runs(id),
	name          TEXT NOT NULL,
	role          TEXT NOT NULL,
	prompts       INTEGER NOT NULL DEFAULT 0,
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	cached_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cost_usd      REAL NOT NULL DEFAULT 0,
	outcome       TEXT NOT NULL DEFAULT '',
	started_at    INTEGER NOT NULL,
	ended_at      INTEGER
);
CREATE INDEX idx_teamwork_agents_run ON teamwork_agents(run_id, id);

CREATE TABLE teamwork_events (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id       TEXT NOT NULL REFERENCES teamwork_runs(id),
	at           INTEGER NOT NULL,
	kind         TEXT NOT NULL,
	milestone_id TEXT NOT NULL DEFAULT '',
	agent        TEXT NOT NULL DEFAULT '',
	detail       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_teamwork_events_run ON teamwork_events(run_id, id);

CREATE TRIGGER trg_teamwork_events_no_update BEFORE UPDATE ON teamwork_events BEGIN
	SELECT RAISE(ABORT, 'teamwork_events is append-only');
END;
CREATE TRIGGER trg_teamwork_events_no_delete BEFORE DELETE ON teamwork_events BEGIN
	SELECT RAISE(ABORT, 'teamwork_events is append-only');
END;
`

// Migrations are the tables of this package in state.db.
func Migrations() []sqlite.Migration {
	return []sqlite.Migration{{Version: 13, Name: "teamwork_runs_evidence_and_gates", SQL: migrationSQL}}
}
