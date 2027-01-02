package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

func sessionWorktreeName(sessionID string) string { return "session-" + sessionID }

// sessionWorktree returns the worktree of a background session, which it makes
// from the current commit when there is none. Its name comes from the session, so
// that every process of the session finds the same place, and it is next to the
// other worktrees of kode, never inside a checkout.
func (a *app) sessionWorktree(ctx context.Context, sessionID string) (taskWorktree, error) {
	name := sessionWorktreeName(sessionID)
	base, err := a.worktreesDir()
	if err != nil {
		return taskWorktree{}, err
	}
	dir := filepath.Join(base, name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		wt, err := a.addWorktree(ctx, name, "HEAD")
		return wt, err
	}
	if a.halfMade(ctx, dir) { // the session has not begun in it
		a.bestEffortRemoveWorktree(ctx, dir, "worktree-"+name)
		return a.addWorktree(ctx, name, "HEAD")
	}
	wt, err := a.openTaskWorktree(ctx, dir)
	wt.branch = "worktree-" + name
	return wt, err
}

// placeLock is what a session has of its worktree. As long as its process lives nobody else works
// there or removes it. While something of the session is at work nobody reads there either, as they
// would find files half done; while it only waits, /worktrees can apply what it has changed.
type placeLock struct {
	mu     sync.Mutex
	dir    *config.DirLock // nil for a session that works in place
	rests  bool            // the session waits for a line
	shared bool
}

// readersPatience bounds how long the work of a session waits for somebody who reads in its
// worktree, which takes a moment unless their process hangs.
const readersPatience = 30 * time.Second

func (p *placeLock) take(dir string) (err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dir, err = config.LockDir(dir)
	return err
}

func (p *placeLock) free() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dir != nil {
		p.dir.Unlock()
		p.dir = nil
	}
}

// waits reports whether the session waits for a line.
func (p *placeLock) waits() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rests
}

// atRest is called before the session waits for a line, and once it has one, before anything is
// done about it.
func (b *bgSession) atRest(ctx context.Context, rests bool) {
	if b == nil {
		return
	}
	b.place.mu.Lock()
	b.place.rests = rests
	b.place.mu.Unlock()
	b.sharePlace(ctx)
	b.mu.Lock()
	// The goal looks at a turn when that has been published, and a command may have dropped it.
	stale := rests && !b.now.InTurn && b.ended.State != "" && b.now.State != b.ended.State
	b.mu.Unlock()
	if stale {
		b.teamsChanged("")
	}
}

// sharePlace lets others read in the worktree while nothing of the session is at work, and has it
// for the session alone otherwise. It is called once a second as well, as agents and commands
// beside the conversation end by themselves.
func (b *bgSession) sharePlace(ctx context.Context) {
	p := &b.place
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dir == nil {
		return
	}
	rests := p.rests
	if rests {
		tasks, commands := b.repl.app.atWork()
		rests = len(tasks)+len(commands) == 0
	}
	var err error
	switch {
	case rests == p.shared:
		return
	case rests:
		err = p.dir.LetRead()
	default:
		ctx, cancel := context.WithTimeout(ctx, readersPatience)
		defer cancel()
		err = p.dir.Retake(ctx)
	}
	if err != nil && ctx.Err() == nil {
		b.log("share the worktree", err)
	}
	p.shared = rests
}

// belowRoot is where in the worktree the user is, "" for its root.
func belowRoot(ws config.WorkspacePaths) string {
	rel, err := filepath.Rel(ws.WorktreeRoot, ws.CWD)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

// cwdFor is the directory in wt that stands for the one the user is in.
func (wt taskWorktree) cwdFor(ws config.WorkspacePaths) string {
	dir := filepath.Join(wt.dir, belowRoot(ws))
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return wt.dir // it holds nothing that is committed
	}
	return dir
}

// changesIn returns the branch that wt is on, and counts the files with changes
// that are not committed there and the commits that only it has.
func (a *app) changesIn(ctx context.Context, wt taskWorktree) (branch string, open, commits int, err error) {
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	if branch, err = a.runGitIn(ctx, wt, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return "", 0, 0, err
	}
	if open, _, err = a.openFilesIn(ctx, wt); err != nil {
		return "", 0, 0, err
	}
	commits, err = a.commitsOnlyIn(ctx, wt)
	return branch, open, commits, err
}

// holdTranscript keeps a background session from being resumed while its own
// process may write the transcript, and keeps such a process from starting while
// this one does. Every other transcript is free.
func (a *app) holdTranscript(ctx context.Context, transcriptID string) error {
	store := a.fleet
	if store == nil || store.Empty() {
		return nil
	}
	row, ok, err := store.OfTranscript(ctx, transcriptID)
	switch {
	case err != nil:
		return err
	case !ok, row.ID == a.ownFleetID():
		a.releaseTranscript() // of the one that was open before
		return nil
	case a.heldTranscript != nil && a.heldID == row.ID:
		return nil
	}
	if row.Starting(time.Now()) {
		return errHeld{row}
	}
	release, err := store.Hold(ctx, row.ID)
	if errors.Is(err, config.ErrLocked) {
		return errHeld{row}
	}
	if err != nil {
		return err
	}
	// A message that a dead process took and did not save waits for the next one.
	// Once this kode saves, nothing would tell it from one that arrived.
	saved, err := a.Sessions.Revision(ctx, transcriptID)
	if err == nil {
		err = store.Recover(ctx, row.ID, saved)
	}
	if err != nil {
		release() // the one that is open stays this kode's
		return err
	}
	a.releaseTranscript()
	a.heldTranscript, a.heldID = release, row.ID
	a.tellWhatItHad(row)
	a.forgetKept(keptTeams, transcriptID) // what its team does from now on the user says here
	if row.CutOff {                       // the user is here, and says what goes on: no later process has to guess it
		return store.Publish(ctx, row.ID, fleet.Report{State: fleet.Stopped, Summary: "its process ended, and it was opened in a terminal since; a message goes on from there", Usage: row.Usage})
	}
	return nil
}

// tellWhatItHad says with what the session of row went on in the background, whose process has ended, where
// that is not what it has here.
func (a *app) tellWhatItHad(row fleet.Session) {
	model, mode := a.LLMRouter.ModelsSnapshot().Main.Model, modeName(string(a.Authorizer.Mode()))
	had, has, change := row.Model, model, "/model changes"
	switch sameModel, sameMode := row.Model == "" || row.Model == model, row.Mode == "" || modeName(row.Mode) == mode; {
	case sameModel && sameMode:
		return
	case sameModel:
		had, has, change = modeName(row.Mode)+" mode", mode+" mode", "shift+tab changes"
	case !sameMode:
		had, has, change = had+" in "+modeName(row.Mode)+" mode", has+" in "+mode+" mode", "/model and shift+tab change"
	}
	a.notice(fmt.Sprintf("in the background this session had %s; here it goes on with %s · %s that", termSafe(had), termSafe(has), change))
}

// mentionSessions tells who starts kode in a folder that sessions go on there in the background. It
// must not hold up the prompt.
func (a *app) mentionSessions(ctx context.Context) {
	if a.background != nil || a.fleet.Empty() {
		return
	}
	go func() {
		defer crash.Recover()
		if text := a.goOnHere(ctx); text != "" {
			a.notice(text)
		}
	}()
}

// goOnHere says which sessions of this folder are in the background, "" for none.
func (a *app) goOnHere(ctx context.Context) string {
	rows, err := a.fleet.List(ctx)
	if err != nil {
		return "" // kode agents says what is wrong
	}
	return inBackground(slices.DeleteFunc(rows, func(row fleet.Session) bool {
		return row.Origin != a.Workspace.CWD || processState(row) != "alive" || openElsewhere(row)
	}))
}

// inBackground says what the sessions of a folder are at, "" without one.
func inBackground(rows []fleet.Session) string {
	switch len(rows) {
	case 0:
		return ""
	case 1:
		return "background session " + rows[0].Name + " " + standsAs(rows[0].State) + " · kode attach " + rows[0].ID + " opens it"
	}
	states := make([]fleet.State, len(rows))
	for i, row := range rows {
		states[i] = row.State
	}
	return fmt.Sprintf("%d background sessions here: %s · kode agents lists them", len(rows), countStates(states, ", "))
}

// openMark is the file that an interactive kode locks while it has a transcript
// open.
func (a *app) openMark(transcriptID string) string {
	return filepath.Join(a.Workspace.ProjectStateDir, "open", transcriptID)
}

// markOpen has the list of sessions see that this kode has the transcript open,
// "" for none, and reports whether another one has it open. Whatever goes wrong with
// the mark is no reason not to work.
func (a *app) markOpen(transcriptID string) (elsewhere bool) {
	if a.marked == transcriptID {
		return false
	}
	if a.unmark != nil {
		a.unmark()
	}
	a.marked, a.unmark = transcriptID, nil
	if transcriptID == "" {
		return false
	}
	unmark, err := config.TryLockFile(a.openMark(transcriptID))
	if err != nil {
		return errors.Is(err, config.ErrLocked)
	}
	says := saysFile(a.openMark(transcriptID))
	_ = os.Remove(says) // of one that was killed while it asked
	a.unmark = func() {
		_ = os.Remove(says)
		unmark()
	}
	return false
}

// saysFile is the file next to an openMark that is there while the agent works or waits for the user. It is
// one of its own, as the mark has a lock on it and cannot be replaced: who read it while it was
// written over found nothing, or half of a question.
func saysFile(mark string) string { return mark + ".asks" }

// waitsHere notes next to the mark what the agent waits for, so that kode web shows that this
// terminal needs its user. It takes no answer from there.
func (a *app) waitsHere(w ui.Wait) (answers <-chan ui.OutsideAnswer, done func()) {
	clean := a.scrubber()
	says := openSays{Waits: string(fleet.WaitPermission), Summary: asksForPermission + oneLine(clean.Clean(w.Title))}
	if w.Ask != nil {
		says = openSays{Waits: string(fleet.WaitQuestion), Summary: oneLine(clean.Clean(w.Ask.Questions[0].Question))}
	}
	says.Since = time.Now()
	a.sayOpen(says)
	return nil, a.worksHere
}

// worksHere notes whether a turn runs in this terminal, once one begins, ends or has its answer.
func (a *app) worksHere() { a.sayOpen(openSays{Works: a.turnsRunning.Load() > 0}) }

// openSays is what the agent of an open conversation waits for, or that it works, the zero value for
// neither.
type openSays struct {
	Works   bool      `json:"works,omitempty"`
	Waits   string    `json:"waits,omitempty"`
	Summary string    `json:"summary,omitempty"`
	Since   time.Time `json:"since,omitzero"`
}

func (a *app) sayOpen(says openSays) {
	if a.unmark == nil { // another one has the mark, or there is none
		return
	}
	path := saysFile(a.openMark(a.marked))
	if says == (openSays{}) {
		_ = os.Remove(path)
		return
	}
	raw, err := json.Marshal(says)
	if err == nil {
		err = config.AtomicWriteFile(path, raw, 0o600)
	}
	if err != nil {
		a.Logger.Warn("note what the agent waits for", zap.Error(err))
	}
}

// inTerminal reports whether a conversation is open in a terminal, by its openMark, and has row
// say that it works there, or what it waits for.
func inTerminal(row fleet.Session, mark string) (fleet.Session, bool) {
	if !config.IsLocked(mark) {
		return row, false
	}
	raw, err := config.ReadRegularFileMax(saysFile(mark), maxOpenSays)
	var says openSays
	if err != nil || json.Unmarshal(raw, &says) != nil {
		return row, true
	}
	switch {
	case says.Waits != "":
		row.State, row.Waiting, row.Summary, row.Since = fleet.NeedsInput, says.Waits, says.Summary, says.Since
	case says.Works:
		row.State = fleet.Working
	}
	return row, true
}

const maxOpenSays = 16 << 10

// releaseTranscript gives back what holdTranscript took.
func (a *app) releaseTranscript() {
	if a.heldTranscript != nil {
		a.heldTranscript()
		a.heldTranscript, a.heldID = nil, ""
	}
}

func (a *app) ownFleetID() string {
	if a.background == nil {
		return ""
	}
	return a.background.id
}

// errHeld is why a session cannot be resumed here.
type errHeld struct{ row fleet.Session }

func (e errHeld) Error() string {
	if openElsewhere(e.row) {
		return "this session is open in another terminal"
	}
	return "this session runs in the background; kode attach " + e.row.ID + " opens it"
}
