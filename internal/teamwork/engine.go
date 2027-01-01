package teamwork

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// Errors a caller can tell apart.
var (
	ErrRunning     = errors.New("another kode works on") // followed by the id of the run
	ErrNotApproved = errors.New("the specification is not approved: nothing runs before the user has approved it")
	ErrEnded       = errors.New("the teamwork run has ended")
)

// session is one holder of a run's lock.
type session struct {
	opts Options
	id   string
	db   *sql.DB
	// life is the context of the caller. It outlives a pause or a limit, which
	// only stop the agents, so that what they did can still be written down.
	life context.Context

	// Set only while the run is driven. stop ends the agents and says why.
	stop context.CancelCauseFunc
	crew Crew
	work Workspace

	mu       sync.Mutex
	revision int64
	limits   Limits
	// mark is up to when the working time is counted in active; it is zero
	// while the run is not driven, when no time is counted.
	mark    time.Time
	active  time.Duration
	calls   int             // agents that were asked something and have not answered
	waiting int             // those of them that wait for another try
	still   time.Time       // since when that is all of them, zero while it is not
	spent   map[int64]Usage // by agent
	prompts int

	submitting sync.Mutex

	written map[string]string // the documents, as this session wrote them
}

// lockRun takes the lock of a run, which the kernel gives back when the
// process dies, so no run is ever held by a dead one.
func lockRun(dir string) (release func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("lock teamwork run: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock teamwork run: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w %s", ErrRunning, filepath.Base(dir))
		}
		return nil, fmt.Errorf("lock teamwork run: %w", err)
	}
	return func() { config.Unlock(f) }, nil
}

func (e *Engine) dir(id string) string { return filepath.Join(e.opts.Dir, id) }

// open takes the lock of a run and reads it.
func (e *Engine) open(ctx context.Context, id string) (*session, *state, func(), error) {
	db, err := e.opts.DB(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	// Only a run that exists gets a directory.
	if _, err := loadState(ctx, db, id); err != nil {
		return nil, nil, nil, err
	}
	release, err := lockRun(e.dir(id))
	if err != nil {
		return nil, nil, nil, err
	}
	st, err := loadState(ctx, db, id)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	return &session{opts: e.opts, id: id, db: db, life: ctx, revision: st.Revision, limits: st.Limits}, st, release, nil
}

// edit changes a run that is not being driven.
func (e *Engine) edit(ctx context.Context, id string, change func(*session, *state) error) error {
	e.mu.Lock()
	working := e.active[id] != nil
	e.mu.Unlock()
	if working {
		return fmt.Errorf("%s is at work: /teamwork pause first", id)
	}
	s, st, release, err := e.open(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	if st.State.ended() {
		return fmt.Errorf("%w: it is %s", ErrEnded, st.State)
	}
	if err := change(s, st); err != nil {
		return err
	}
	if st, err = loadState(ctx, s.db, id); err != nil {
		return err
	}
	return writeDocuments(e.dir(id), st, map[string]string{})
}

// Vet parses a specification and takes credentials out of it. One inside a
// command cannot be taken out without changing what is verified.
func (e *Engine) Vet(text string) (Spec, error) {
	spec, err := ParseSpec(text)
	if err != nil {
		return Spec{}, err
	}
	for _, r := range spec.Requirements {
		if e.opts.Scrub(r.Command) != r.Command {
			return Spec{}, Problems{fmt.Sprintf("the command of requirement %s holds what looks like a password, key or token: read it from the environment instead", r.ID)}
		}
		if said := r.Text + "\n" + r.Check; e.opts.Scrub(said) != said {
			return Spec{}, Problems{fmt.Sprintf("the text of requirement %s holds what looks like a password, key or token: leave it out and say where it is kept, or say it in other words", r.ID)}
		}
	}
	clean, err := ParseSpec(e.opts.Scrub(text))
	if err != nil || !slices.Equal(clean.Requirements, spec.Requirements) {
		return Spec{}, Problems{"the frontmatter holds what looks like a password, key or token: leave it out and say where it is kept"}
	}
	return clean, nil
}

// Create stores a specification as version 1 of a new run and returns the id of
// the run. Nothing runs until that version is approved. The error is Problems
// when the specification is at fault.
func (e *Engine) Create(ctx context.Context, text string) (string, error) {
	spec, err := e.Vet(text)
	if err != nil {
		return "", err
	}
	db, err := e.opts.DB(ctx)
	if err != nil {
		return "", err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("create teamwork run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	id := "tw-" + strings.ToLower(rand.Text()[:10])
	t := &txn{tx: tx, ctx: ctx, run: id, at: e.opts.Clock.Now().UnixMilli(), scrub: e.opts.Scrub}
	err = errors.Join(
		t.exec("INSERT INTO teamwork_runs (id, goal, state, limits_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?);",
			id, spec.Goal, string(RunDraft), t.json(spec.limits()), t.at, t.at),
		t.exec("INSERT INTO teamwork_specs (run_id, version, text, created_at) VALUES (?, 1, ?, ?);", id, spec.Text, t.at),
		t.exec("INSERT INTO teamwork_events (run_id, at, kind, detail) VALUES (?, ?, 'run_created', ?);", id, t.at, spec.Goal))
	if err = errors.Join(err, t.unfit); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return "", fmt.Errorf("create teamwork run: %w", err)
	}
	return id, nil
}

// Propose stores a changed specification as the next version of a run that is
// not being driven. The run keeps working from the approved version until this
// one is approved too.
func (e *Engine) Propose(ctx context.Context, id, text string) (version int, err error) {
	spec, err := e.Vet(text)
	if err != nil {
		return 0, err
	}
	err = e.edit(ctx, id, func(s *session, st *state) error {
		version = st.proposed + 1
		return s.change(func(t *txn) error {
			return t.exec("INSERT INTO teamwork_specs (run_id, version, text, created_at) VALUES (?, ?, ?, ?);", id, version, spec.Text, t.at)
		}, event{Kind: "spec_proposed", Agent: "user", Detail: fmt.Sprintf("version %d", version)})
	})
	return version, err
}

// Approve records that the user approved a version of the specification, which
// must be the newest. Milestones that have passed stay; the rest is planned
// again from the new version, and its budget is the new limit of the run.
func (e *Engine) Approve(ctx context.Context, id string, version int) error {
	return e.approve(ctx, id, version, "user", "")
}

// ApproveUnanswered is Approve in the name of kode, when nobody answered in a mode
// that does not wait for it.
func (e *Engine) ApproveUnanswered(ctx context.Context, id string, version int) error {
	return e.approve(ctx, id, version, "", ", as nobody answered")
}

func (e *Engine) approve(ctx context.Context, id string, version int, who, why string) error {
	return e.edit(ctx, id, func(s *session, st *state) error {
		if version != st.proposed || version == st.SpecVersion {
			return fmt.Errorf("version %d cannot be approved: version %d is the newest and version %d is approved", version, st.proposed, st.SpecVersion)
		}
		var text string
		if err := s.db.QueryRowContext(ctx, "SELECT text FROM teamwork_specs WHERE run_id = ? AND version = ?;", id, version).Scan(&text); err != nil {
			return fmt.Errorf("read specification: %w", err)
		}
		spec, err := ParseSpec(text)
		if err != nil {
			return err
		}
		return s.change(func(t *txn) error {
			next, reason := RunReady, ""
			if st.State != RunDraft && st.State != RunReady {
				next, reason = RunPaused, fmt.Sprintf("version %d of the specification is approved; resume to go on with it", version)
			}
			return errors.Join(
				t.exec("UPDATE teamwork_specs SET approved_at = ? WHERE run_id = ? AND version = ?;", t.at, id, version),
				// The files will change, so evidence that a final audit has begun
				// to gather is worth nothing for the next one.
				t.exec("UPDATE teamwork_runs SET spec_version = ?, limits_json = ?, goal = ?, audit_round = audit_round + (plan_version > 0) WHERE id = ?;", version, t.json(spec.limits()), spec.Goal, id),
				st.cancelRest(t, fmt.Sprintf("replaced by the plan for version %d of the specification", version)),
				t.setRun(next, reason))
		}, event{Kind: "spec_approved", Agent: who, Detail: fmt.Sprintf("version %d", version) + why},
			event{Kind: eventDecision, Agent: who, Detail: fmt.Sprintf("approved version %d of the specification", version) + why})
	})
}

// cancelRest cancels everything that has not passed.
func (st *state) cancelRest(t *txn, reason string) error {
	var errs []error
	for _, m := range st.milestones {
		if m.State == MilestonePassed || m.State == MilestoneCancelled {
			continue
		}
		for _, k := range st.tasksOf(m, -1) {
			if k.State != TaskDone {
				k.State, k.Reason = TaskCancelled, reason
				errs = append(errs, t.saveTask(k))
			}
		}
		m.State, m.Reason = MilestoneCancelled, reason
		errs = append(errs, t.saveMilestone(m))
	}
	return errors.Join(errs...)
}

// Raise gives a run higher limits, one at work too. A zero field keeps the
// present limit.
func (e *Engine) Raise(ctx context.Context, id string, to Limits) error {
	if s := e.session(id); s != nil {
		return s.raise(to)
	}
	return e.edit(ctx, id, func(s *session, _ *state) error { return s.raise(to) })
}

func (s *session) raise(to Limits) error {
	s.mu.Lock()
	next, now := s.limits, s.limits
	s.mu.Unlock()
	next.USD, next.Tokens = max(to.USD, now.USD), max(to.Tokens, now.Tokens)
	next.Minutes, next.Messages = max(to.Minutes, now.Minutes), max(to.Messages, now.Messages)
	next.RepairRounds = max(to.RepairRounds, now.RepairRounds)
	if next == now {
		return fmt.Errorf("no limit is higher than now (%s)", now)
	}
	if problems := next.problems(""); len(problems) > 0 {
		return problems
	}
	err := s.change(func(t *txn) error {
		return t.exec("UPDATE teamwork_runs SET limits_json = ? WHERE id = ?;", t.json(next), s.id)
	}, event{Kind: "limits_raised", Agent: "user", Detail: next.String()},
		event{Kind: eventDecision, Agent: "user", Detail: fmt.Sprintf("raised the limits from %s to %s", now, next)})
	if err == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.limits = next
	}
	return err
}

func (l Limits) String() string {
	return fmt.Sprintf("%.2f USD, %d tokens, %d minutes, %d messages, %d repair rounds", l.USD, l.Tokens, l.Minutes, l.Messages, l.RepairRounds)
}

// Accept lets a blocked run go on with the faults that block it. They stay in
// the report as accepted, with the reason. A review that has not taken place
// yet still does.
func (e *Engine) Accept(ctx context.Context, id, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("accepting a risk needs a reason")
	}
	return e.edit(ctx, id, func(s *session, st *state) error {
		milestoneID, round := "", st.AuditRound
		m, working := st.current()
		if working {
			milestoneID, round = m.ID, m.Round
		}
		if !slices.Contains(st.choices(), ChoiceAccept) {
			return errors.New("no fault is waiting to be accepted")
		}
		faults := st.faults(milestoneID, round)
		texts := make([]string, 0, len(faults))
		for _, f := range faults {
			texts = append(texts, f.String())
		}
		return s.change(func(t *txn) error {
			// Only what the user was shown is accepted: commands that could not
			// run, else those that failed, else what reviews found. Of the
			// evidence of a final audit only the verdict counts.
			unrun := len(st.unrun(m)) > 0
			if working && (unrun || len(st.failedEvidence(m)) > 0) {
				return t.exec("UPDATE teamwork_evidence SET accepted = ? WHERE run_id = ? AND milestone_id = ? AND round = ? AND exit_code <> 0 AND (exit_code = ?) = ?;",
					t.scrub(reason), id, milestoneID, round, notRun, unrun)
			}
			return t.exec("UPDATE teamwork_gates SET accepted = ? WHERE run_id = ? AND milestone_id = ? AND round <= ? AND passed = 0 AND accepted = '';",
				t.scrub(reason), id, milestoneID, round)
		}, event{Kind: "risk_accepted", Milestone: milestoneID, Agent: "user", Detail: reason},
			event{Kind: eventDecision, Milestone: milestoneID, Agent: "user",
				Detail: fmt.Sprintf("accepted the risk of: %s. Reason: %s", strings.Join(texts, "; "), reason)})
	})
}

// Pause stops the agents of a run; Run goes on with it. What they had not
// submitted is done again then.
func (e *Engine) Pause(ctx context.Context, id string) error {
	if e.interrupt(id, &stopError{state: RunPaused, reason: "paused by the user"}) {
		return nil
	}
	return e.edit(ctx, id, func(s *session, st *state) error {
		if st.State != RunRunning {
			return fmt.Errorf("the teamwork run is not running: it is %s", st.State)
		}
		// The process that drove it is gone.
		return s.end(st, &stopError{state: RunPaused, reason: "paused by the user"})
	})
}

// Cancel ends a run for good and writes its report. The files stay as they are.
func (e *Engine) Cancel(ctx context.Context, id, reason string) error {
	stop := &stopError{state: RunCancelled, reason: "cancelled by the user"}
	if reason = strings.TrimSpace(reason); reason != "" {
		stop.reason += ": " + reason
	}
	if e.interrupt(id, stop) {
		return nil
	}
	return e.edit(ctx, id, func(s *session, st *state) error { return s.end(st, stop) })
}

// interrupt stops a run this engine is driving; its Run then ends as stop says.
func (e *Engine) interrupt(id string, stop *stopError) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	cancel, ok := e.active[id]
	if ok {
		cancel(stop)
	}
	return ok
}

// stopError ends the driving of a run in an orderly way.
type stopError struct {
	state  RunState
	reason string
	// milestone, if set, gets the state as.
	milestone string
	as        MilestoneState
}

func (e *stopError) Error() string { return e.reason }

// end records how the driving of a run ended.
func (s *session) end(st *state, stop *stopError) error {
	line := fmt.Sprintf("Teamwork is %s: %s.", stop.state, strings.TrimSuffix(stop.reason, "."))
	return s.change(func(t *txn) error {
		errs := []error{t.loseAgents()}
		for _, k := range st.tasks {
			if k.State == TaskRunning {
				k.State = TaskPending
				errs = append(errs, t.saveTask(k))
			}
		}
		if m := st.milestone(stop.milestone); m.ID != "" {
			m.State, m.Reason = stop.as, stop.reason
			errs = append(errs, t.saveMilestone(m))
		}
		if stop.state == RunCancelled {
			errs = append(errs, st.cancelRest(t, stop.reason))
		}
		return errors.Join(append(errs, t.setRun(stop.state, stop.reason))...)
	}, event{Kind: "run_" + string(stop.state), Milestone: stop.milestone, Detail: stop.reason, line: line})
}
