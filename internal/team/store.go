package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// DBProvider opens state.db on first use.
type DBProvider interface {
	DB(ctx context.Context) (*sql.DB, error)
}

// Store is the truth about every run. Each change of it is one transaction
// together with its line in the log, so any number of agents may use it at once
// and a crash leaves no half-done change.
type Store struct {
	db    DBProvider
	now   func() time.Time
	scrub func(string) string
}

// NewStore keeps runs in db. scrub takes secrets out of what agents write.
func NewStore(db DBProvider, now func() time.Time, scrub func(string) string) *Store {
	return &Store{db: db, now: now, scrub: scrub}
}

// ErrNotFound is returned for a run, member or task that is not there.
var ErrNotFound = errors.New("not found")

// change is one transaction on a run.
type change struct {
	*sql.Tx
	ctx   context.Context
	runID string
	at    int64
	scrub func(string) string
}

func (s *Store) change(ctx context.Context, runID string, do func(c *change) error) error {
	db, err := s.db.DB(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := do(&change{Tx: tx, ctx: ctx, runID: runID, at: s.now().UnixMilli(), scrub: s.scrub}); err != nil {
		return err
	}
	return tx.Commit()
}

// exec runs stmt and reports whether it changed a row.
func (c *change) exec(stmt string, args ...any) (bool, error) {
	res, err := c.ExecContext(c.ctx, stmt, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (c *change) log(kind, agent string, task int, detail string) error {
	_, err := c.exec(`INSERT INTO team_events (run_id, at, kind, agent, task_id, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		c.runID, c.at, kind, agent, task, c.scrub(detail))
	return err
}

func toJSON(v any) string {
	raw, _ := json.Marshal(v) // plain structs and strings always encode
	return string(raw)
}

// scrubbed encodes texts without the secrets in them. Each is scrubbed before
// it is encoded: in the JSON, a secret can take the quote behind it along.
func (c *change) scrubbed(texts []string) string {
	clean := make([]string, len(texts))
	for i, text := range texts {
		clean[i] = c.scrub(text)
	}
	return toJSON(clean)
}

// CreateRun starts a run. A session has one active run at most.
func (s *Store) CreateRun(ctx context.Context, run Run) error {
	return s.change(ctx, run.ID, func(c *change) error {
		var active int
		if err := c.QueryRowContext(ctx, `SELECT count(*) FROM team_runs WHERE session_id = ? AND state = ?`, run.SessionID, RunActive).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return errors.New("this session has a team already")
		}
		if _, err := c.exec(`INSERT INTO team_runs (id, kind, session_id, goal, state, limits_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			run.ID, run.Kind, run.SessionID, c.scrub(run.Goal), RunActive, toJSON(run.Limits), c.at, c.at); err != nil {
			return err
		}
		if _, err := c.exec(`INSERT INTO team_members (run_id, name, spec_json, state, created_at, updated_at) VALUES (?, ?, '{}', ?, ?, ?)`,
			run.ID, Lead, MemberWorking, c.at, c.at); err != nil {
			return err
		}
		return c.log("run_created", Lead, 0, run.Goal)
	})
}

// LatestRun returns the newest run of a session, or ErrNotFound.
func (s *Store) LatestRun(ctx context.Context, sessionID string) (Run, error) {
	db, err := s.db.DB(ctx)
	if err != nil {
		return Run{}, err
	}
	var run Run
	var limits string
	err = db.QueryRowContext(ctx, `SELECT id, kind, session_id, goal, state, limits_json FROM team_runs
		WHERE session_id = ? ORDER BY created_at DESC, id DESC LIMIT 1`, sessionID).
		Scan(&run.ID, &run.Kind, &run.SessionID, &run.Goal, &run.State, &limits)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	if err != nil {
		return Run{}, err
	}
	return run, json.Unmarshal([]byte(limits), &run.Limits)
}

// EndRun closes the run, once, and says why.
func (s *Store) EndRun(ctx context.Context, runID string, state RunState, why string) error {
	return s.change(ctx, runID, func(c *change) error {
		ended, err := c.exec(`UPDATE team_runs SET state = ?, updated_at = ? WHERE id = ? AND state = ?`, state, c.at, runID, RunActive)
		if err != nil || !ended {
			return err
		}
		return c.log("run_"+string(state), Lead, 0, why)
	})
}

// PutMember adds a member, or starts one that has ended with something else.
func (s *Store) PutMember(ctx context.Context, runID, name string, spec MemberSpec) error {
	return s.change(ctx, runID, func(c *change) error {
		if _, err := c.exec(`INSERT INTO team_members (run_id, name, spec_json, state, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (run_id, name) DO UPDATE SET spec_json = excluded.spec_json, state = excluded.state, detail = '', updated_at = excluded.updated_at`,
			runID, name, toJSON(spec), MemberStarting, c.at, c.at); err != nil {
			return err
		}
		return c.log("member_started", name, 0, "")
	})
}

// SetOwns records what else a member may change, which is in spec.
func (s *Store) SetOwns(ctx context.Context, runID, name string, spec MemberSpec) error {
	return s.change(ctx, runID, func(c *change) error {
		if _, err := c.exec(`UPDATE team_members SET spec_json = ?, updated_at = ? WHERE run_id = ? AND name = ?`, toJSON(spec), c.at, c.runID, name); err != nil {
			return err
		}
		return c.log("member_owns", name, 0, strings.Join(spec.Owns, ", "))
	})
}

// SetMember records what the member is doing.
func (s *Store) SetMember(ctx context.Context, runID, name string, state MemberState, detail string) error {
	return s.change(ctx, runID, func(c *change) error { return c.setMember(name, state, detail) })
}

func (c *change) setMember(name string, state MemberState, detail string) error {
	changed, err := c.exec(`UPDATE team_members SET state = ?, detail = ?, updated_at = ?
		WHERE run_id = ? AND name = ? AND (state <> ? OR detail <> ?)`,
		state, c.scrub(detail), c.at, c.runID, name, state, c.scrub(detail))
	if err != nil || !changed {
		return err
	}
	return c.log("member_"+string(state), name, 0, detail)
}

// EndMember records that the member has ended, and why, and puts its open tasks
// back on the board. No task can be given to it from then on.
func (s *Store) EndMember(ctx context.Context, runID, name string, state MemberState, why string) error {
	return s.change(ctx, runID, func(c *change) error {
		if err := c.setMember(name, state, why); err != nil {
			return err
		}
		return c.release(name, why)
	})
}

// AddUsage counts what a request of the member used.
func (s *Store) AddUsage(ctx context.Context, runID, name string, u Usage) error {
	return s.change(ctx, runID, func(c *change) error {
		_, err := c.exec(`UPDATE team_members SET input_tokens = input_tokens + ?, cached_tokens = cached_tokens + ?,
			output_tokens = output_tokens + ?, cost_usd = cost_usd + ? WHERE run_id = ? AND name = ?`,
			u.InputTokens, u.CachedTokens, u.OutputTokens, u.CostUSD, runID, name)
		return err
	})
}

// AddTime counts time in which a kode process drove the run.
func (s *Store) AddTime(ctx context.Context, runID string, d time.Duration) error {
	return s.change(ctx, runID, func(c *change) error {
		_, err := c.exec(`UPDATE team_runs SET worked_ms = worked_ms + ? WHERE id = ?`, d.Milliseconds(), runID)
		return err
	})
}

// Worked is the time that AddTime counted.
func (s *Store) Worked(ctx context.Context, runID string) (time.Duration, error) {
	db, err := s.db.DB(ctx)
	if err != nil {
		return 0, err
	}
	var ms int64
	err = db.QueryRowContext(ctx, `SELECT worked_ms FROM team_runs WHERE id = ?`, runID).Scan(&ms)
	return time.Duration(ms) * time.Millisecond, err
}

// Members lists the members in the order they joined, the lead left out.
func (s *Store) Members(ctx context.Context, runID string) ([]Member, error) {
	return query(ctx, s, func(rows *sql.Rows) (m Member, err error) {
		var spec string
		var updated int64
		if err = rows.Scan(&m.Name, &spec, &m.State, &m.Detail, &m.Usage.InputTokens, &m.Usage.CachedTokens, &m.Usage.OutputTokens, &m.Usage.CostUSD, &updated); err != nil {
			return m, err
		}
		m.UpdatedAt = time.UnixMilli(updated)
		return m, json.Unmarshal([]byte(spec), &m.Spec)
	}, `SELECT name, spec_json, state, detail, input_tokens, cached_tokens, output_tokens, cost_usd, updated_at
		FROM team_members WHERE run_id = ? AND name <> ? ORDER BY created_at, rowid`, runID, Lead)
}

// Events returns the latest lines of the log, the newest last.
func (s *Store) Events(ctx context.Context, runID string, limit int) ([]Event, error) {
	return query(ctx, s, func(rows *sql.Rows) (e Event, err error) {
		var at int64
		err = rows.Scan(&e.ID, &at, &e.Kind, &e.Agent, &e.Task, &e.Detail)
		e.At = time.UnixMilli(at)
		return e, err
	}, `SELECT id, at, kind, agent, task_id, detail FROM
		(SELECT * FROM team_events WHERE run_id = ? ORDER BY id DESC LIMIT ?) ORDER BY id`, runID, limit)
}

// Used is what the lead and all members used together.
func (s *Store) Used(ctx context.Context, runID string) (u Usage, err error) {
	db, err := s.db.DB(ctx)
	if err != nil {
		return u, err
	}
	err = db.QueryRowContext(ctx, `SELECT coalesce(sum(input_tokens), 0), coalesce(sum(cached_tokens), 0), coalesce(sum(output_tokens), 0),
		coalesce(sum(cost_usd), 0) FROM team_members WHERE run_id = ?`, runID).Scan(&u.InputTokens, &u.CachedTokens, &u.OutputTokens, &u.CostUSD)
	return u, err
}

// Reached says which limit of the run is used up, and which one nearly. The limit
// on messages does not count: Send refuses more.
func (s *Store) Reached(ctx context.Context, run Run) (over, near string, err error) {
	used, err := s.Used(ctx, run.ID)
	if err != nil {
		return "", "", err
	}
	worked, err := s.Worked(ctx, run.ID)
	if err != nil {
		return "", "", err
	}
	minutes := int(worked.Minutes())
	return run.Limits.reached(used, minutes, 1), run.Limits.reached(used, minutes, nearLimit), nil
}

// SetLimits changes the limits of the run.
func (s *Store) SetLimits(ctx context.Context, runID string, l Limits) error {
	return s.change(ctx, runID, func(c *change) error {
		if _, err := c.exec(`UPDATE team_runs SET limits_json = ?, updated_at = ? WHERE id = ?`, toJSON(l), c.at, runID); err != nil {
			return err
		}
		return c.log("limits_changed", User, 0, l.Ends())
	})
}

// LogPause records that the run reached a limit.
func (s *Store) LogPause(ctx context.Context, runID, why string) error {
	return s.change(ctx, runID, func(c *change) error { return c.log("run_paused", Lead, 0, why) })
}

func query[T any](ctx context.Context, s *Store, scan func(rows *sql.Rows) (T, error), stmt string, args ...any) ([]T, error) {
	db, err := s.db.DB(ctx)
	if err != nil {
		return nil, err
	}
	return collect(ctx, db, scan, stmt, args...)
}

type queryer interface {
	QueryContext(ctx context.Context, stmt string, args ...any) (*sql.Rows, error)
}

func collect[T any](ctx context.Context, q queryer, scan func(rows *sql.Rows) (T, error), stmt string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
