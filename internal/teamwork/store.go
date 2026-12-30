package teamwork

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrNotFound is returned for a run that does not exist.
var ErrNotFound = errors.New("teamwork run not found")

// errChanged ends a session whose run somebody else has changed.
var errChanged = errors.New("the teamwork run was changed by another process")

// txn writes one change of a run.
type txn struct {
	tx    *sql.Tx
	ctx   context.Context // of the transaction, which ends with the call
	run   string
	at    int64
	scrub func(string) string
	unfit error // a value that json could not write; nothing is committed then
}

func (t *txn) exec(query string, args ...any) error {
	_, err := t.tx.ExecContext(t.ctx, query, args...)
	return err
}

func (t *txn) json(v any) string {
	data, err := json.Marshal(v)
	t.unfit = errors.Join(t.unfit, err)
	return string(data)
}

// setRun changes what the user sees of a run.
func (t *txn) setRun(state RunState, reason string) error {
	return t.exec("UPDATE teamwork_runs SET state = ?, reason = ? WHERE id = ?;", string(state), t.scrub(reason), t.run)
}

// milestoneRecord is what plan_json holds.
type milestoneRecord struct {
	milestonePlan
	Trees []string `json:"trees,omitempty"`
}

func (t *txn) saveMilestone(m milestone) error {
	handoff := ""
	if m.Handoff != nil {
		handoff = t.json(m.Handoff)
	}
	return t.exec(`INSERT INTO teamwork_milestones
		(run_id, id, position, spec_version, state, round, base, reason, plan_json, handoff_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id, id) DO UPDATE SET state = excluded.state, round = excluded.round, base = excluded.base,
			reason = excluded.reason, plan_json = excluded.plan_json, handoff_json = excluded.handoff_json;`,
		t.run, m.ID, m.Position, m.SpecVersion, string(m.State), m.Round, m.Base, t.scrub(m.Reason), t.json(milestoneRecord{m.milestonePlan, m.Trees}), handoff)
}

func (t *txn) saveTask(k task) error {
	return t.exec(`INSERT INTO teamwork_tasks
		(run_id, milestone_id, id, position, round, state, reason, body_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (run_id, milestone_id, id) DO UPDATE SET state = excluded.state, reason = excluded.reason, body_json = excluded.body_json;`,
		t.run, k.Milestone, k.ID, k.Position, k.Round, string(k.State), t.scrub(k.Reason), t.json(k.taskBody))
}

func (t *txn) addEvidence(e evidence) error {
	return t.exec(`INSERT INTO teamwork_evidence (run_id, milestone_id, round, command, exit_code, output, at) VALUES (?, ?, ?, ?, ?, ?, ?);`,
		t.run, e.Milestone, e.Round, e.Command, e.ExitCode, t.scrub(e.Output), t.at)
}

func (t *txn) addGate(g gate) error {
	answer := t.json(g.Answer)
	if g.Name == RoleSuccessAuditor {
		answer = t.json(g.Audit)
	}
	return t.exec(`INSERT INTO teamwork_gates (run_id, milestone_id, round, gate, passed, answer_json, at) VALUES (?, ?, ?, ?, ?, ?, ?);`,
		t.run, g.Milestone, g.Round, string(g.Name), g.Passed, answer, t.at)
}

func (t *txn) endAgent(id int64, outcome string) error {
	return t.exec("UPDATE teamwork_agents SET outcome = ?, ended_at = ? WHERE id = ?;", outcome, t.at, id)
}

// loseAgents ends the agents of a process that died, or of a run that stopped.
func (t *txn) loseAgents() error {
	return t.exec("UPDATE teamwork_agents SET outcome = 'lost', ended_at = ? WHERE run_id = ? AND outcome = '';", t.at, t.run)
}

// change commits one change of the run together with its events, and then tells
// the user about it. Only the holder of the run's lock changes a run; the
// revision catches one that lost it.
func (s *session) change(write func(*txn) error, events ...event) error {
	if err := s.commit(write, events); err != nil {
		return err
	}
	for _, e := range events {
		if e.line != "" {
			s.tell(e.line)
		}
	}
	return nil
}

func (s *session) commit(write func(*txn) error, events []event) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		// Once the caller has stopped, database/sql ends the transaction by itself, and says
		// of the next statement only that there is none.
		if stopped := s.life.Err(); stopped != nil && errors.Is(err, sql.ErrTxDone) {
			err = stopped
		}
	}()
	now := s.opts.Clock.Now()
	worked := s.worked(now) - s.active // since the last change
	tx, err := s.db.BeginTx(s.life, nil)
	if err != nil {
		return fmt.Errorf("change teamwork run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	t := &txn{tx: tx, ctx: s.life, run: s.id, at: now.UnixMilli(), scrub: s.opts.Scrub}
	res, err := tx.ExecContext(s.life, `UPDATE teamwork_runs SET revision = revision + 1, active_ms = active_ms + ?, updated_at = ?
		WHERE id = ? AND revision = ?;`, worked.Milliseconds(), t.at, s.id, s.revision)
	if err != nil {
		return fmt.Errorf("change teamwork run: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(errChanged, err)
	}
	if err := errors.Join(write(t), t.unfit); err != nil {
		return fmt.Errorf("change teamwork run: %w", err)
	}
	for _, e := range events {
		if err := t.exec("INSERT INTO teamwork_events (run_id, at, kind, milestone_id, agent, detail) VALUES (?, ?, ?, ?, ?, ?);",
			s.id, t.at, e.Kind, e.Milestone, e.Agent, t.scrub(e.Detail)); err != nil {
			return fmt.Errorf("log teamwork event: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("change teamwork run: %w", err)
	}
	s.revision++
	if !s.mark.IsZero() {
		s.active += worked
		s.mark = now
	}
	return nil
}

// rowsOf reads every row of a query. The pool has one connection, so rows are
// always read to the end before the next statement.
func rowsOf[T any](ctx context.Context, tx *sql.Tx, scan func(row func(...any) error, v *T) error, query string, args ...any) ([]T, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		var v T
		if err := scan(rows.Scan, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// loadState reads a whole run.
func loadState(ctx context.Context, db *sql.DB, id string) (*state, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read teamwork run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	st, err := loadRun(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	for _, part := range []func(context.Context, *sql.Tx) error{st.loadSpecs, st.loadMilestones, st.loadTasks, st.loadEvidence, st.loadGates, st.loadAgents, st.loadNotes} {
		if err := part(ctx, tx); err != nil {
			return nil, fmt.Errorf("read teamwork run %s: %w", id, err)
		}
	}
	return st, nil
}

func loadRun(ctx context.Context, tx *sql.Tx, id string) (*state, error) {
	var st state
	var runState, limits string
	var activeMS, created, updated int64
	err := tx.QueryRowContext(ctx, `SELECT id, goal, state, reason, spec_version, plan_version, base, location, audit_round, limits_json,
		active_ms, revision, created_at, updated_at FROM teamwork_runs WHERE id = ?;`, id).
		Scan(&st.ID, &st.Goal, &runState, &st.Reason, &st.SpecVersion, &st.PlanVersion, &st.Base, &st.Location, &st.AuditRound, &limits,
			&activeMS, &st.Revision, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err == nil {
		err = json.Unmarshal([]byte(limits), &st.Limits)
	}
	if err != nil {
		return nil, fmt.Errorf("read teamwork run: %w", err)
	}
	st.State, st.Active = RunState(runState), time.Duration(activeMS)*time.Millisecond
	st.Created, st.Updated = time.UnixMilli(created), time.UnixMilli(updated)
	return &st, nil
}

func (st *state) loadSpecs(ctx context.Context, tx *sql.Tx) error {
	type version struct {
		number   int
		text     string
		approved sql.NullInt64
	}
	versions, err := rowsOf(ctx, tx, func(row func(...any) error, v *version) error {
		return row(&v.number, &v.text, &v.approved)
	}, "SELECT version, text, approved_at FROM teamwork_specs WHERE run_id = ? ORDER BY version;", st.ID)
	if err != nil {
		return err
	}
	st.specs = map[int]Spec{}
	for _, v := range versions {
		st.proposed = v.number
		if !v.approved.Valid {
			continue
		}
		spec, err := ParseSpec(v.text)
		if err != nil {
			return fmt.Errorf("specification version %d: %w", v.number, err)
		}
		st.specs[v.number] = spec
	}
	return nil
}

func (st *state) loadMilestones(ctx context.Context, tx *sql.Tx) (err error) {
	st.milestones, err = rowsOf(ctx, tx, func(row func(...any) error, m *milestone) error {
		var plan, handoff string
		if err := row(&m.Position, &m.SpecVersion, &m.State, &m.Round, &m.Base, &m.Reason, &plan, &handoff); err != nil {
			return err
		}
		if handoff != "" {
			if err := json.Unmarshal([]byte(handoff), &m.Handoff); err != nil {
				return err
			}
		}
		var record milestoneRecord
		err := json.Unmarshal([]byte(plan), &record)
		m.milestonePlan, m.Trees = record.milestonePlan, record.Trees
		return err
	}, `SELECT position, spec_version, state, round, base, reason, plan_json, handoff_json
		FROM teamwork_milestones WHERE run_id = ? ORDER BY position;`, st.ID)
	return err
}

func (st *state) loadTasks(ctx context.Context, tx *sql.Tx) (err error) {
	st.tasks, err = rowsOf(ctx, tx, func(row func(...any) error, t *task) error {
		var body string
		if err := row(&t.Milestone, &t.ID, &t.Position, &t.Round, &t.State, &t.Reason, &body); err != nil {
			return err
		}
		return json.Unmarshal([]byte(body), &t.taskBody)
	}, `SELECT milestone_id, id, position, round, state, reason, body_json
		FROM teamwork_tasks WHERE run_id = ? ORDER BY milestone_id, round, position;`, st.ID)
	return err
}

func (st *state) loadEvidence(ctx context.Context, tx *sql.Tx) (err error) {
	st.evidence, err = rowsOf(ctx, tx, func(row func(...any) error, e *evidence) error {
		var at int64
		err := row(&e.Milestone, &e.Round, &e.Command, &e.ExitCode, &e.Output, &e.Accepted, &at)
		e.At = time.UnixMilli(at)
		return err
	}, `SELECT milestone_id, round, command, exit_code, output, accepted, at
		FROM teamwork_evidence WHERE run_id = ? ORDER BY milestone_id, round, rowid;`, st.ID)
	return err
}

func (st *state) loadGates(ctx context.Context, tx *sql.Tx) (err error) {
	st.gates, err = rowsOf(ctx, tx, func(row func(...any) error, g *gate) error {
		var answer string
		var at int64
		if err := row(&g.Milestone, &g.Round, &g.Name, &g.Passed, &answer, &g.Accepted, &at); err != nil {
			return err
		}
		g.At = time.UnixMilli(at)
		if g.Name == RoleSuccessAuditor {
			return json.Unmarshal([]byte(answer), &g.Audit)
		}
		return json.Unmarshal([]byte(answer), &g.Answer)
	}, `SELECT milestone_id, round, gate, passed, answer_json, accepted, at
		FROM teamwork_gates WHERE run_id = ? ORDER BY milestone_id, round, rowid;`, st.ID)
	return err
}

func (st *state) loadAgents(ctx context.Context, tx *sql.Tx) (err error) {
	st.agents, err = rowsOf(ctx, tx, func(row func(...any) error, a *agentRow) error {
		return row(&a.ID, &a.Name, &a.Role, &a.Prompts, &a.Usage.InputTokens, &a.Usage.CachedTokens, &a.Usage.OutputTokens, &a.Usage.CostUSD, &a.Outcome)
	}, `SELECT id, name, role, prompts, input_tokens, cached_tokens, output_tokens, cost_usd, outcome
		FROM teamwork_agents WHERE run_id = ? ORDER BY id;`, st.ID)
	return err
}

func (st *state) loadNotes(ctx context.Context, tx *sql.Tx) (err error) {
	st.notes, err = rowsOf(ctx, tx, func(row func(...any) error, e *event) error {
		return row(&e.Kind, &e.Milestone, &e.Agent, &e.Detail)
	}, "SELECT kind, milestone_id, agent, detail FROM teamwork_events WHERE run_id = ? AND kind IN (?, ?) ORDER BY id;",
		st.ID, eventDecision, eventBlocked)
	return err
}
