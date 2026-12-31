package team

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// NewTask is a task to put on the board.
type NewTask struct {
	Title, Description string
	Owner              string // "" lets anybody claim it
	DependsOn          []int
	Accept             []string
}

// CreateTask puts a task on the board. It is ready at once unless it depends on
// tasks that are not completed. A task can only depend on one that is there
// already, so no two can wait for each other.
func (s *Store) CreateTask(ctx context.Context, runID, by string, in NewTask) (id int, err error) {
	if strings.TrimSpace(in.Title) == "" {
		return 0, errors.New("a task needs a title")
	}
	err = s.change(ctx, runID, func(c *change) error {
		if err := c.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) + 1 FROM team_tasks WHERE run_id = ?`, runID).Scan(&id); err != nil {
			return err
		}
		if in.Owner != "" {
			if err := c.checkOwner(in.Owner); err != nil {
				return err
			}
		}
		if _, err := c.exec(`INSERT INTO team_tasks (run_id, id, title, description, state, owner, accept_json, created_by, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, id, c.scrub(in.Title), c.scrub(in.Description), TaskPending, in.Owner, c.scrubbed(given(in.Accept)), by, c.at, c.at); err != nil {
			return err
		}
		for _, dep := range in.DependsOn {
			if dep == id {
				return fmt.Errorf("task %d cannot depend on itself", id)
			}
			if _, err := c.task(dep); err != nil {
				return fmt.Errorf("it depends on task %d: %w", dep, err)
			}
			if _, err := c.exec(`INSERT OR IGNORE INTO team_task_deps (run_id, task_id, depends_on) VALUES (?, ?, ?)`, runID, id, dep); err != nil {
				return err
			}
		}
		if err := c.log("task_created", by, id, in.Title); err != nil {
			return err
		}
		return c.openReady()
	})
	return id, err
}

// openReady lets go of the pending tasks that wait for nothing any more. One
// that has an owner is its owner's at once.
func (c *change) openReady() error {
	_, err := c.exec(`UPDATE team_tasks SET state = CASE owner WHEN '' THEN ?1 ELSE ?2 END, updated_at = ?3
		WHERE run_id = ?4 AND state = ?5 AND NOT EXISTS (
			SELECT 1 FROM team_task_deps d JOIN team_tasks t ON t.run_id = d.run_id AND t.id = d.depends_on
			WHERE d.run_id = team_tasks.run_id AND d.task_id = team_tasks.id AND t.state <> ?6)`,
		TaskReady, TaskClaimed, c.at, c.runID, TaskPending, TaskCompleted)
	return err
}

// member returns what the member, or the lead, is doing.
func (c *change) member(name string) (state MemberState, err error) {
	err = c.QueryRowContext(c.ctx, `SELECT state FROM team_members WHERE run_id = ? AND name = ?`, c.runID, name).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("no member %q in the team: %w", name, ErrNotFound)
	}
	return state, err
}

// checkOwner says why name cannot be given a task. Nobody would take it up from
// a member that has ended.
func (c *change) checkOwner(name string) error {
	state, err := c.member(name)
	if err == nil && state.Ended() {
		return fmt.Errorf("%s has ended; send it a message, which starts it again, or give the task to another member", name)
	}
	return err
}

const taskColumns = `id, title, description, state, owner, accept_json, evidence_json, note, created_by, updated_at,
	(SELECT coalesce(json_group_array(depends_on), '[]') FROM team_task_deps d WHERE d.run_id = team_tasks.run_id AND d.task_id = team_tasks.id)`

func scanTask(row interface{ Scan(dest ...any) error }) (t Task, err error) {
	var accept, evidence, deps string
	var updated int64
	if err = row.Scan(&t.ID, &t.Title, &t.Description, &t.State, &t.Owner, &accept, &evidence, &t.Note, &t.CreatedBy, &updated, &deps); err != nil {
		return t, err
	}
	t.UpdatedAt = time.UnixMilli(updated)
	return t, errors.Join(json.Unmarshal([]byte(accept), &t.Accept), json.Unmarshal([]byte(evidence), &t.Evidence), json.Unmarshal([]byte(deps), &t.DependsOn))
}

func (c *change) task(id int) (Task, error) {
	t, err := scanTask(c.QueryRowContext(c.ctx, `SELECT `+taskColumns+` FROM team_tasks WHERE run_id = ? AND id = ?`, c.runID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, fmt.Errorf("no task %d: %w", id, ErrNotFound)
	}
	return t, err
}

// Tasks lists the board in the order it was written.
func (s *Store) Tasks(ctx context.Context, runID string) ([]Task, error) {
	return query(ctx, s, func(rows *sql.Rows) (Task, error) { return scanTask(rows) },
		`SELECT `+taskColumns+` FROM team_tasks WHERE run_id = ? ORDER BY id`, runID)
}

// Claim gives a ready task to the member that asks first; the others get an
// error that says whose it is.
func (s *Store) Claim(ctx context.Context, runID string, id int, by string) error {
	return s.change(ctx, runID, func(c *change) error { return c.claim(id, by) })
}

func (c *change) claim(id int, by string) error {
	won, err := c.exec(`UPDATE team_tasks SET state = ?, owner = ?, updated_at = ? WHERE run_id = ? AND id = ? AND state = ? AND owner IN ('', ?)`,
		TaskClaimed, by, c.at, c.runID, id, TaskReady, by)
	if err != nil {
		return err
	}
	if won {
		return c.log("task_claimed", by, id, "")
	}
	t, err := c.task(id)
	if err != nil {
		return err
	}
	switch {
	case t.State == TaskPending:
		return fmt.Errorf("task %d waits for %s", id, waitsFor(t))
	case t.Owner == by:
		return fmt.Errorf("task %d is yours already and is %s", id, t.State)
	}
	return fmt.Errorf("task %d is %s and belongs to %s; claim another one", id, t.State, orNobody(t.Owner))
}

func waitsFor(t Task) string {
	return strings.Trim(strings.ReplaceAll(fmt.Sprint(t.DependsOn), " ", ", "), "[]")
}

func orNobody(owner string) string {
	if owner == "" {
		return "nobody"
	}
	return owner
}

// NextTask returns the task the member should do now: one that is its own, or
// else the oldest that is ready, which is claimed for it. ok is false when there
// is none.
func (s *Store) NextTask(ctx context.Context, runID, by string) (t Task, ok bool, err error) {
	err = s.change(ctx, runID, func(c *change) error {
		t, err = scanTask(c.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM team_tasks
			WHERE run_id = ?1 AND (owner = ?2 AND state IN (?3, ?4) OR owner = '' AND state = ?5)
			ORDER BY owner = '', id LIMIT 1`, runID, by, TaskClaimed, TaskInProgress, TaskReady))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ok = true
		if t.State != TaskReady {
			return nil
		}
		t.State, t.Owner = TaskClaimed, by
		return c.claim(t.ID, by)
	})
	return t, ok, err
}

// given is list without what is blank in it: models fill in what they mean to leave out.
func given(list []string) []string {
	return slices.DeleteFunc(slices.Clone(list), func(s string) bool { return strings.TrimSpace(s) == "" })
}

// TaskChange is what to change of a task; what is empty stays.
type TaskChange struct {
	State TaskState
	Note  string
	// Owner hands the task to another member; Free takes it from its owner. Both open it
	// again, unless State says what it is.
	Owner string
	Free  bool
}

// UpdateTask changes a task. A member may only report on its own; the lead may
// change any. Completing one is CompleteTask's, which asks for evidence.
func (s *Store) UpdateTask(ctx context.Context, runID string, id int, by string, in TaskChange) error {
	return s.change(ctx, runID, func(c *change) error {
		t, err := c.task(id)
		if err != nil {
			return err
		}
		if err := mayUpdate(t, by, in); err != nil {
			return err
		}
		state, owner := t.State, t.Owner
		switch {
		case in.Owner != "" && in.Owner != t.Owner:
			if err := c.checkOwner(in.Owner); err != nil {
				return err
			}
			owner, state = in.Owner, TaskPending
		case in.Free && in.State == "":
			owner, state = "", TaskPending
		}
		state = cmp.Or(in.State, state) // a task that was cancelled does not go to anybody else
		note := t.Note
		if in.Note != "" {
			note = c.scrub(in.Note)
		} else if state == TaskInProgress && t.State != TaskInProgress {
			note = "" // why it lay is over once somebody works on it
		}
		if _, err := c.exec(`UPDATE team_tasks SET state = ?, owner = ?, note = ?, updated_at = ? WHERE run_id = ? AND id = ?`,
			state, owner, note, c.at, runID, id); err != nil {
			return err
		}
		if err := c.log("task_"+string(state), by, id, in.Note); err != nil {
			return err
		}
		return c.openReady()
	})
}

func mayUpdate(t Task, by string, in TaskChange) error {
	switch {
	case t.State == TaskCompleted:
		return fmt.Errorf("task %d is completed", t.ID)
	case in.State == TaskCompleted:
		return errors.New("a task is completed with task_complete, which takes the evidence")
	case in.State == TaskPending || in.State == TaskReady || in.State == TaskClaimed:
		return fmt.Errorf("the board says when a task is %s; hand it to a member or free it", in.State)
	case by == Lead:
		return nil
	case t.Owner != by:
		return fmt.Errorf("task %d belongs to %s; only its owner or the lead may change it", t.ID, orNobody(t.Owner))
	case in.Owner != "" || in.Free || in.State == TaskCancelled:
		return errors.New("only the lead hands out and cancels tasks")
	case t.State == TaskPending:
		return fmt.Errorf("task %d waits for %s", t.ID, waitsFor(t))
	case t.State.Over():
		return fmt.Errorf("task %d is %s; only the lead opens it again", t.ID, t.State)
	}
	return nil
}

// mayComplete says why by cannot complete t.
func mayComplete(t Task, by string) error {
	switch {
	case t.Owner != by && by != Lead:
		return fmt.Errorf("task %d belongs to %s; only its owner or the lead may complete it", t.ID, orNobody(t.Owner))
	case t.State == TaskPending:
		return fmt.Errorf("task %d still waits for %s", t.ID, waitsFor(t))
	case t.State.Over():
		return fmt.Errorf("task %d is %s already", t.ID, t.State)
	}
	return nil
}

// CompleteTask marks a task done and opens the ones that waited for it.
// evidence is what shows that it is done; without any, why says why not.
func (s *Store) CompleteTask(ctx context.Context, runID string, id int, by string, evidence []string, why string) error {
	evidence = given(evidence)
	if len(evidence) == 0 && strings.TrimSpace(why) == "" {
		return errors.New("say what shows that it is done (files, commands with their exit codes, findings with their places), or why there is nothing to show")
	}
	return s.change(ctx, runID, func(c *change) error {
		t, err := c.task(id)
		if err != nil {
			return err
		}
		if err := mayComplete(t, by); err != nil {
			return err
		}
		if _, err := c.exec(`UPDATE team_tasks SET state = ?, evidence_json = ?, note = ?, updated_at = ? WHERE run_id = ? AND id = ?`,
			TaskCompleted, c.scrubbed(evidence), c.scrub(why), c.at, runID, id); err != nil {
			return err
		}
		if err := c.log("task_completed", by, id, strings.Join(evidence, "; ")+why); err != nil {
			return err
		}
		return c.openReady()
	})
}

// release puts the open tasks of a member back on the board, because it does not
// go on with them.
func (c *change) release(member, why string) error {
	released, err := c.exec(`UPDATE team_tasks SET state = ?, owner = '', note = ?, updated_at = ?
		WHERE run_id = ? AND owner = ? AND state IN (?, ?, ?, ?)`,
		TaskPending, c.scrub(why), c.at, c.runID, member, TaskPending, TaskClaimed, TaskInProgress, TaskBlocked)
	if err != nil || !released {
		return err
	}
	if err := c.log("tasks_released", member, 0, why); err != nil {
		return err
	}
	return c.openReady()
}
