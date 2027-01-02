package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/fleet"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

const (
	webRows      = 120 // sessions in the list of the page
	webOfProject = 30  // saved conversations of one project
	webEvery     = 600 * time.Millisecond

	openInTerminal = "It is open in a terminal on the computer. Type /remote-control there, and it can be answered here too."
	asksInTerminal = "It asks this in a terminal on the computer. Answer it there. After /remote-control its questions come here too."
)

// webSessions is what kode web shows and does: the background sessions of the registry, and the
// conversations that every project has saved. The page has no way of its own into a session.
type webSessions struct {
	*supervisor
	clean *eventScrubber
	log   func(string)
	// answerTime is how long the page waits to hear that an answer counts.
	answerTime time.Duration
	// within is the session whose process serves the page, "" for kode web. It cannot start itself anew.
	within    string
	countCopy func(ctx context.Context, row fleet.Session) (files int, gitDir string, err error)

	mu       sync.Mutex
	projects map[string]savedTalks // by the path of their database
	copies   map[string]copyCount  // by session id
}

// copyCount caches how many changed files wait in a session's copy at stamp.
type copyCount struct {
	stamp  string
	gitDir string
	files  int
}

// savedTalks are the conversations in the database of a project, as it was at stamp.
type savedTalks struct {
	stamp string
	talks []memory.SessionSummary
}

func newWebSessions(home string, log func(string)) (*webSessions, error) {
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(home, "config.yaml")), config.WithDotEnvPath(filepath.Join(home, ".env")))
	if err != nil {
		return nil, err
	}
	w := &webSessions{supervisor: newSupervisor(home), clean: newEventScrubber(cfg), log: log, answerTime: 20 * time.Second, projects: map[string]savedTalks{}, copies: map[string]copyCount{}}
	w.countCopy = w.countCopyFiles
	return w, nil
}

// savedMark comes before the id of a conversation that no background session has.
const savedMark = "saved-"

// List implements web.Sessions.
func (w *webSessions) List(ctx context.Context) ([]web.Row, error) {
	out := []web.Row{}
	listed := map[string]bool{}
	seenCopies := map[string]bool{}
	if !w.store.Empty() {
		rows, err := w.store.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			listed[row.SessionID] = true
			if row.Worktree != "" {
				seenCopies[row.ID] = true
			}
			if openElsewhere(row) {
				if marks, err := filepath.Glob(filepath.Join(w.home, "projects", "*", "open", row.SessionID)); err == nil && len(marks) == 1 {
					row, _ = atTerminal(row, marks[0])
				}
			}
			one := w.row(row)
			// Also where no turn runs: the session may be at something else, and the page keeps on
			// showing only what it is told waits.
			if one.Waiting, err = w.store.Pending(ctx, row.ID); err != nil {
				return nil, err
			}
			one.CopyFiles = w.copyFiles(ctx, row)
			out = append(out, one)
		}
	}
	w.pruneCopies(seenCopies)
	for db, saved := range w.saved(ctx) {
		for _, sum := range saved {
			if listed[sum.ID] {
				continue
			}
			title := oneLine(w.clean.Clean(sum.Title))
			row, open := atTerminal(fleet.Session{ID: savedMark + sum.ID, Name: title, Origin: sum.CWD, State: fleet.Completed, Updated: sum.UpdatedAt}, filepath.Join(filepath.Dir(db), "open", sum.ID))
			one := w.row(row)
			if one.Name = nameFromPrompt(title); open {
				onlyInTerminal(&one)
			}
			out = append(out, one)
		}
	}
	slices.SortStableFunc(out, func(a, b web.Row) int { return cmp.Compare(b.When, a.When) })
	return out[:min(len(out), webRows)], nil
}

// atTerminal is inTerminal, and has row say that a goal goes on there.
func atTerminal(row fleet.Session, mark string) (fleet.Session, bool) {
	row, open := inTerminal(row, mark)
	if row.State != fleet.NeedsInput && open {
		if goal := goalElsewhere(mark); goal != nil {
			row.State, row.Summary = fleet.Working, "goal, "+goal.Turn+": "+goal.Goal
		}
	}
	return row, open
}

func folderName(dir string) string { return filepath.Base(cmp.Or(dir, "/")) }

// copyFiles returns how many changed files wait in row's copy, caching across list polls and
// keeping the last count while a turn writes in the worktree.
func (w *webSessions) copyFiles(ctx context.Context, row fleet.Session) int {
	if row.Worktree == "" {
		return 0
	}
	w.mu.Lock()
	known, ok := w.copies[row.ID]
	w.mu.Unlock()
	stamp, exists := copyStamp(row, known.gitDir)
	if !exists {
		if ok {
			w.mu.Lock()
			delete(w.copies, row.ID)
			w.mu.Unlock()
		}
		return 0
	}
	if ok && known.stamp == stamp {
		return known.files
	}
	release, err := config.TryReadDir(row.Worktree)
	if err != nil {
		return known.files
	}
	defer release()
	count := w.countCopy
	if count == nil {
		count = w.countCopyFiles
	}
	files, gitDir, err := count(ctx, row)
	if err != nil {
		return known.files
	}
	if fresh, ok := copyStamp(row, gitDir); ok {
		stamp = fresh
	}
	w.mu.Lock()
	if w.copies == nil {
		w.copies = map[string]copyCount{}
	}
	w.copies[row.ID] = copyCount{stamp: stamp, gitDir: gitDir, files: files}
	w.mu.Unlock()
	return files
}

func (w *webSessions) countCopyFiles(ctx context.Context, row fleet.Session) (int, string, error) {
	a, err := newApp(cliOptions{HomeDir: w.home, CWD: row.Origin, PermissionMode: string(agent.ModeDefault)})
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = a.Close() }()
	if err := w.trust(ctx, a); err != nil {
		return 0, "", nil // untrusted folder: run no git there
	}
	wt, err := a.openTaskWorktree(ctx, row.Worktree)
	if err != nil {
		return 0, "", err
	}
	wt.branch = "worktree-" + sessionWorktreeName(row.ID)
	files, err := a.copyWaitingFiles(ctx, wt)
	return files, wt.gitDir, err
}

func copyStamp(row fleet.Session, gitDir string) (string, bool) {
	info, err := os.Stat(row.Worktree)
	if err != nil {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d %s %d ", row.Updated.UnixNano(), row.Branch, info.ModTime().UnixNano())
	paths := []string{filepath.Join(filepath.Dir(filepath.Dir(row.Worktree)), "applied", filepath.Base(row.Worktree)+".patch")}
	if gitDir != "" {
		paths = append(paths, filepath.Join(gitDir, "HEAD"), filepath.Join(gitDir, "index"))
	}
	for _, path := range paths {
		if st, err := os.Stat(path); err == nil {
			fmt.Fprintf(&b, "%d %d ", st.ModTime().UnixNano(), st.Size())
		} else {
			b.WriteString("- ")
		}
	}
	return b.String(), true
}

func (w *webSessions) pruneCopies(keep map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id := range w.copies {
		if !keep[id] {
			delete(w.copies, id)
		}
	}
}

func (w *webSessions) row(row fleet.Session) web.Row {
	title := cmp.Or(row.Name, oneLine(row.Prompt), row.ID)
	if strings.HasPrefix(oneLine(row.Prompt), title) { // the name is its beginning, and there is room for more
		title = oneLine(row.Prompt)
	}
	name, own := ui.NameApart(row.Name)
	out := web.Row{ID: row.ID, Name: cmp.Or(firstWords(strings.Fields(name), lockScreenRunes-utf8.RuneCountInString(own))+own, row.ID), Title: title, Place: folderName(row.Origin), Now: row.Summary, Next: nextTry(row.Summary, time.Now()), When: row.Updated.UnixMilli(), Mode: row.Mode, Model: row.Model}
	if row.Branch != "" && !strings.HasPrefix(row.Branch, "worktree-") { // that is kode's own name for it
		out.Place += " · " + row.Branch
	}
	switch row.State {
	case fleet.NeedsInput:
		out.State, out.Now, out.Asked = web.RowAsks, wants(row), row.Since.String()+row.Summary
		out.AsksID = row.AsksFor
		if out.AsksID == "" && row.Question != nil {
			out.AsksID = row.Question.ID
		}
	case fleet.Working, fleet.Queued:
		out.State = web.RowWorks
	case fleet.Failed:
		out.State = web.RowWrong
	case fleet.Stopped:
		out.State = web.RowWrong
		if row.Summary == "stopped by you" {
			out.State, out.Now = web.RowDone, "Stopped by you"
		}
	default:
		out.State = web.RowDone
	}
	out.Wants = inGeneral(row, out.State)
	if row.Alive {
		out.Team = teamOf(w.store.Dir(row.ID))
		out.ByTeam = out.Team != nil && row.State == fleet.NeedsInput && (row.Waiting == fleet.WaitBlocked || row.Waiting == fleet.WaitLimit && (out.Team.Blocked > 0 || out.Team.Notice != "") && !strings.HasPrefix(row.Summary, limitWords))
	}
	if openElsewhere(row) {
		onlyInTerminal(&out)
	}
	return out
}

// onlyInTerminal marks the row of a session that the page can only read. Whether it works there
// is not known, so nobody is told that it is done.
func onlyInTerminal(row *web.Row) {
	row.AsksID = ""
	if row.State == web.RowAsks {
		row.Only, row.Wants = asksInTerminal, row.Wants+" Answer it on the computer."
		return
	}
	row.Only, row.Wants = openInTerminal, ""
}

// inGeneral says what a session wants or has done without a word of what it is about: a
// notification lies on a locked phone.
func inGeneral(row fleet.Session, state string) string {
	what, permission := strings.CutPrefix(row.Summary, asksForPermission)
	switch {
	case state == web.RowDone && row.State == fleet.Idle: // as when its goal was stopped
		return "It has stopped."
	case state == web.RowDone:
		return "It is done."
	case state == web.RowWrong:
		return "It stopped before it was done."
	case row.Waiting == fleet.WaitLimit && strings.HasPrefix(row.Summary, limitWords):
		return "It has reached a limit."
	case row.Waiting == fleet.WaitBlocked:
		return "A part of its work waits for you."
	case row.Waiting == fleet.WaitLimit: // a goal given up, a team with a problem left
		return "It cannot go on without you."
	case !permission:
		return "It has a question."
	case strings.HasPrefix(what, "Bash("):
		return "It wants to run a command."
	case strings.HasPrefix(what, "Edit file"), strings.HasPrefix(what, "Create file"), strings.HasPrefix(what, "Write file"):
		return "It wants to change a file."
	case strings.HasPrefix(what, "Review the plan"):
		return "It has a plan for you to read."
	}
	return "It asks for your permission."
}

// wants is what a session that waits for the user wants, in a line.
func wants(row fleet.Session) string {
	what, ok := strings.CutPrefix(row.Summary, asksForPermission)
	if !ok {
		return row.Summary
	}
	if command, ok := strings.CutPrefix(what, "Bash("); ok {
		return "Run " + strings.TrimSuffix(command, ")") + "?"
	}
	return asOrder.Replace(what) + "?"
}

// asOrder and asDeed make a sentence of the title of a dialog.
var (
	asOrder = strings.NewReplacer("Edit file · ", "Edit ", "Edit files · ", "Edit ", "Create file · ", "Create ", "Write file · ", "Overwrite ", "Delete file · ", "Delete ", "Move file · ", "Move ")
	asDeed  = strings.NewReplacer("Edit file · ", "the edit of ", "Edit files · ", "the edit of ", "Create file · ", "the new file ", "Write file · ", "the new text of ", "Delete file · ", "deleting ", "Move file · ", "moving ",
		"Review the plan", "the plan")
)

// answeredWith says in the conversation what the user has answered on the page to what title
// names and q has asked. A no stands there as the step that was refused.
func answeredWith(title string, q ui.PageQuestion, a ui.OutsideAnswer) string {
	if len(a.Answers) > 0 {
		said := make([]string, 0, len(a.Answers))
		for _, one := range a.Answers {
			said = append(said, one.Text())
		}
		return "You answered: " + strings.Join(said, "; ")
	}
	if a.Option == ui.NoAnswers {
		return "You gave no answer"
	}
	what := asDeed.Replace(title)
	if command, ok := strings.CutPrefix(title, "Bash("); ok {
		what = strings.TrimSuffix(command, ")")
	}
	for _, o := range q.Options { // one yes may allow more than another, or less
		if o.Number == a.Option {
			what += yesAlso(o.Label)
		}
	}
	return "You said yes to " + what
}

// yesAlso is what a yes with this label says beyond "yes, this once".
func yesAlso(label string) string {
	label = strings.TrimPrefix(strings.ReplaceAll(label, "`", ""), "Yes")
	label = strings.TrimPrefix(label, ", ")
	label = strings.TrimPrefix(strings.TrimPrefix(label, "and "), "but ")
	switch {
	case label == "", label == "allow once", label == "this file once":
		return ""
	case strings.HasPrefix(label, "allow all edits"), strings.HasPrefix(label, "allow reading "), strings.HasPrefix(label, "don't ask again "):
		return ", and to the next ones" // the button has said which
	}
	return ": " + label
}

// saved returns the newest conversations of every project, by the path of its database. One
// that has not changed since the last time is not read again.
func (w *webSessions) saved(ctx context.Context) map[string][]memory.SessionSummary {
	paths, err := filepath.Glob(filepath.Join(w.home, "projects", "*", "state.db"))
	if err != nil {
		return nil
	}
	out := map[string][]memory.SessionSummary{}
	for _, path := range paths {
		stamp := ""
		for _, file := range []string{path, path + "-wal"} {
			if info, err := os.Stat(file); err == nil {
				stamp += fmt.Sprintf("%d %d ", info.ModTime().UnixNano(), info.Size())
			}
		}
		w.mu.Lock()
		known := w.projects[path]
		w.mu.Unlock()
		if known.stamp != stamp {
			err := w.withTalks(path, func(s *memory.SessionStore) (err error) {
				known.talks, err = s.ListRecent(ctx, webOfProject, filepath.Join(filepath.Dir(path), teamsDir)) // members of a team are no sessions
				return err
			})
			if err != nil {
				continue // made by another version, say; its sessions show where that one runs
			}
			known.stamp = stamp
			w.mu.Lock()
			w.projects[path] = known
			w.mu.Unlock()
		}
		out[path] = known.talks
	}
	return out
}

// withTalks opens the conversations of a project for do.
func (w *webSessions) withTalks(path string, do func(*memory.SessionStore) error) error {
	db := sqlite.NewLazy(path, allStateMigrations())
	return errors.Join(do(memory.NewSessionStore(db)), db.Close())
}

// findSaved returns the saved conversation id and the database that has it.
func (w *webSessions) findSaved(ctx context.Context, id string) (sum memory.SessionSummary, db string, err error) {
	id = strings.TrimPrefix(id, savedMark)
	for db, saved := range w.saved(ctx) {
		for _, sum := range saved {
			if sum.ID == id {
				return sum, db, nil
			}
		}
	}
	return sum, "", fleet.ErrNotFound
}

// Folders implements web.Sessions: where a session or a conversation was. The page asks whether
// the user trusts one that they have not been asked about.
func (w *webSessions) Folders(ctx context.Context) ([]web.Folder, error) {
	var dirs []string
	add := func(dir string) {
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	if !w.store.Empty() {
		rows, err := w.store.List(ctx)
		if err != nil {
			return nil, err
		}
		slices.SortStableFunc(rows, func(a, b fleet.Session) int { return b.Updated.Compare(a.Updated) })
		for _, row := range rows {
			add(row.Origin)
		}
	}
	var saved []memory.SessionSummary
	for _, some := range w.saved(ctx) {
		saved = append(saved, some...)
	}
	slices.SortStableFunc(saved, func(a, b memory.SessionSummary) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	for _, sum := range saved {
		add(sum.CWD)
	}
	cfg, err := config.Load(config.WithGlobalConfigPath(filepath.Join(w.home, "config.yaml")), config.WithDotEnvPath(filepath.Join(w.home, ".env")))
	if err != nil {
		return nil, err
	}
	out := []web.Folder{}
	for _, dir := range dirs {
		ws, err := config.ResolveWorkspace(dir, w.home)
		if err != nil {
			continue // it is gone
		}
		if own, err := filepath.Match(filepath.Join(w.home, "projects", "*", "worktrees", "*"), ws.WorktreeRoot); own || err != nil {
			continue // the copy in which one session works
		}
		copied := (&app{Workspace: ws}).checkGitRepository() == nil && !cfg.Agents.WorksInPlace(ws.WorktreeRoot, ws.UserHomeDir)
		out = append(out, web.Folder{Path: dir, Name: folderName(dir), Copy: copied})
	}
	return out, nil
}

// Follow implements web.Sessions: a session that runs tells what happens, and of any other the
// saved conversation is read whenever it is another one.
func (w *webSessions) Follow(ctx context.Context, id string, feed *fleet.Feed) {
	if id != w.within {
		if err := w.renew(ctx, id); err != nil && !errors.Is(err, fleet.ErrNotFound) {
			w.log("start " + id + " in this version of kode: " + err.Error())
		}
	}
	if row, err := w.store.Find(ctx, id); err == nil && row.CutOff { // as when it is opened in a terminal
		w.startsAgain(ctx, row)
	}
	seen, known, other := "", map[string]string{}, unwatchedSession{}
	for ctx.Err() == nil {
		gone, retry := w.watchSession(ctx, id, feed, &other)
		if gone {
			return
		}
		if retry {
			seen = ""
			continue
		}
		if now, err := w.showSaved(ctx, id, feed, seen, known, other.err); err == nil {
			seen = now
		} else if ctx.Err() == nil && seen != err.Error() {
			seen = err.Error()
			w.log("read the conversation " + id + ": " + seen)
		}
		select {
		case <-ctx.Done():
		case <-time.After(webEvery):
		}
	}
}

type unwatchedSession struct {
	pid   int
	birth string
	err   error
}

func (w *webSessions) watchSession(ctx context.Context, id string, feed *fleet.Feed, other *unwatchedSession) (gone, retry bool) {
	if strings.HasPrefix(id, savedMark) {
		return false, false
	}
	row, err := w.store.Find(ctx, id)
	if errors.Is(err, fleet.ErrNotFound) {
		feed.SetStatus(sessionStatus{State: "gone", Summary: "This session is not there any more."})
		return true, false
	}
	if err != nil || !row.Alive {
		*other = unwatchedSession{}
		return false, false
	}
	if other.err != nil && row.PID == other.pid && row.Birth == other.birth {
		return false, false
	}
	*other = unwatchedSession{}
	err = fleet.Watch(ctx, row, feed, func() { /* the feed says what it has */ })
	if errors.Is(err, fleet.ErrLost) {
		return false, true
	}
	if isOtherVersion(err) {
		*other = unwatchedSession{pid: row.PID, birth: row.Birth, err: err}
		feed.SetAsks(struct{}{})
	}
	return false, false
}

func isOtherVersion(err error) bool {
	_, other := errors.AsType[*fleet.OtherVersionError](err)
	return other || errors.Is(err, fleet.ErrUnknownAsk)
}

const (
	goOnEvery = 30 * time.Second
	// goOnFor is for how long nobody has to open a session whose process has ended for it to go on:
	// over a weekend on which the computer was off, and not from long ago, when it is forgotten.
	goOnFor = 72 * time.Hour
)

// startTry is when a session was started again last, and how often in a row.
type startTry struct {
	at time.Time
	n  int
}

// keepGoing has sessions go on whose process was killed, or ended with the computer. No other
// program is there all the time to do that. It returns with ctx.
func (w *webSessions) keepGoing(ctx context.Context) {
	tick := time.NewTicker(goOnEvery)
	defer tick.Stop()
	for tries := map[string]startTry{}; ; {
		w.startCutOff(ctx, time.Now().Round(0), tries) // the computer may sleep between two
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// startCutOff starts a process for each session that had something to go on with, never for one
// that the user has stopped. Where that process ends again and again, each next one comes later.
func (w *webSessions) startCutOff(ctx context.Context, now time.Time, tries map[string]startTry) {
	if w.store.Empty() {
		return
	}
	rows, err := w.store.List(ctx)
	if err != nil {
		return // the page says so, too
	}
	for _, row := range rows {
		t := tries[row.ID]
		if now.Sub(t.at) > 2*longestWake {
			t = startTry{}
		}
		if ctx.Err() != nil || !row.CutOff || now.Sub(row.Updated) > goOnFor || t.n > 0 && now.Sub(t.at) < slower(t.n-1) {
			continue
		}
		tries[row.ID] = startTry{at: now, n: t.n + 1}
		w.startsAgain(ctx, row)
	}
}

func (w *webSessions) startsAgain(ctx context.Context, row fleet.Session) {
	if _, err := w.run(ctx, row.ID); err != nil {
		w.log(fmt.Sprintf("start %s: %v", row.Name, err))
		return
	}
	w.log(row.Name + " goes on; its process had ended")
}

// showSaved brings feed up to the saved conversation, unless that is what it was as seen says.
func (w *webSessions) showSaved(ctx context.Context, id string, feed *fleet.Feed, seen string, known map[string]string, otherErr error) (now string, err error) {
	var db, cwd, transcript string
	status := sessionStatus{State: fleet.Completed}
	if strings.HasPrefix(id, savedMark) {
		sum, at, err := w.findSaved(ctx, id)
		if err != nil {
			return "", err
		}
		db, cwd, transcript = at, sum.CWD, sum.ID
	} else {
		row, err := w.store.Find(ctx, id)
		if err != nil {
			return "", err
		}
		cwd, transcript = cmp.Or(row.CWD, row.Origin), row.SessionID
		ws, err := config.ResolveWorkspace(cwd, w.home)
		if err != nil {
			return "", err
		}
		db = ws.StateDBPath
		board, line := boardOf(w.store.Dir(id))
		if board != nil {
			feed.SetBoard(board)
		}
		status = sessionStatus{State: row.State, Waiting: row.Waiting, Summary: row.Summary, Mode: row.Mode, InTurn: row.InTurn, Team: line}
		if otherErr != nil && row.Alive && row.State == fleet.NeedsInput && row.Waiting != fleet.WaitLimit {
			status.Only = olderAsks(row, otherErr)
		}
	}
	if goal := goalElsewhere(filepath.Join(filepath.Dir(db), "open", transcript)); goal != nil {
		status.State, status.Goal = fleet.Working, goal
	}
	feed.SetStatus(status)
	err = w.withTalks(db, func(s *memory.SessionStore) error {
		revision, err := s.Revision(ctx, transcript)
		if errors.Is(err, memory.ErrSessionNotFound) {
			return nil // nothing is saved yet
		}
		if now = fmt.Sprint(transcript, revision); err != nil || now == seen {
			return err
		}
		history, err := s.History(ctx, cwd, transcript)
		if err == nil {
			feed.Sync(withNotes(entriesOf(history, w.clean, plainToolLabel, nil, known), keptNotes(w.store.Dir(id))))
		}
		return err
	})
	return now, err
}

// olderAsks says what a session of another version waits for, and what to do.
func olderAsks(row fleet.Session, err error) string {
	ask := olderQuestionText(row)
	why := "This session runs in an older kode, so it cannot be answered here. Answer it in a terminal on the computer (kode attach " + row.ID + "), or run kode respawn " + row.ID + "."
	if other, ok := errors.AsType[*fleet.OtherVersionError](err); ok && other.Newer {
		why = sentenceOf(other)
	}
	if ask == "" {
		return why
	}
	return "It asks: " + endSentence(ask) + " " + why
}

func olderQuestionText(row fleet.Session) string {
	if row.Question != nil && len(row.Question.Parts) > 0 {
		var parts []string
		for _, p := range row.Question.Parts {
			if text := oneLine(p.Text); text != "" {
				parts = append(parts, text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, " · ")
		}
	}
	return oneLine(wants(row))
}

func endSentence(text string) string {
	if text == "" || strings.ContainsAny(text[len(text)-1:], ".!?") {
		return text
	}
	return text + "."
}

// plainToolLabel names a tool call by what it is about. Every screen of the page uses it,
// whether the session runs or not, so that a step keeps its words.
func plainToolLabel(name, args string) string {
	var in map[string]any
	_ = json.Unmarshal([]byte(args), &in)     // one that was cut off has no words
	if to, _ := in["to"].(string); to != "" { // what an agent writes to another
		said, _ := in["message"].(string)
		return name + ": " + oneLineMax(to+": "+said, 400) // its own words, which nobody finds elsewhere
	}
	path, _ := in["path"].(string)
	if counts := editCounts(name, []byte(args)); counts != "" && path != "" {
		return name + ": " + oneLine(path) + counts
	}
	for _, key := range []string{"path", "command", "pattern", "query", "url", "description", "name", "text", "id"} {
		if text, ok := in[key].(string); ok && strings.TrimSpace(text) != "" {
			return name + ": " + oneLine(text)
		}
	}
	return name
}

// editCounts says how many lines an edit adds and removes, "" for any other call.
func editCounts(tool string, args []byte) string {
	type edit struct {
		Old string `json:"old_text"`
		New string `json:"new_text"`
	}
	var in struct {
		edit
		Edits   []edit
		Content string
	}
	if tool != "edit_file" && tool != "write_file" || json.Unmarshal(args, &in) != nil {
		return ""
	}
	if tool == "write_file" { // what was there before is not known here
		_, added, _ := ui.DiffText("", in.Content)
		return fmt.Sprintf("  +%d", added)
	}
	added, deleted := 0, 0
	for _, e := range append(in.Edits, in.edit) {
		_, more, fewer := ui.DiffText(e.Old, e.New)
		added, deleted = added+more, deleted+fewer
	}
	return fmt.Sprintf("  +%d -%d", added, deleted)
}

// Send implements web.Sessions. A conversation that no session has gets one, whose id is
// returned.
func (w *webSessions) Send(ctx context.Context, id string, m web.Message) (string, error) {
	row, err := w.session(ctx, id, m.Agreed)
	if err != nil {
		return "", err
	}
	if openElsewhere(row) {
		return "", web.RefusedError{Why: openInTerminal}
	}
	model := wantedModel(m.Text)
	if err := refuseTerminalCommand(m.Text, "in a terminal"); err != nil && model == "" {
		return "", err
	}
	if err := w.setMode(ctx, &row, m.Mode); err != nil {
		return "", err
	}
	if err := w.setModel(ctx, &row, cmp.Or(model, m.Model)); err != nil {
		return "", err
	}
	if model != "" {
		return row.ID, nil // that was all of it
	}
	images, err := webImages(m.Images)
	if err != nil {
		return "", err
	}
	if err := w.store.Send(ctx, row.ID, fleet.Message{Text: m.Text, Images: images}); err != nil {
		return "", err
	}
	// It is kept from here on, and arrives once.
	if _, err := w.run(ctx, row.ID); err != nil {
		w.log(fmt.Sprintf("start %s: %v", row.Name, err))
	}
	return row.ID, nil
}

const (
	// recapColumns is so wide that /recap cuts nothing off: on the page its rows wrap.
	recapColumns = 1000
	// recapPlace stands there above where the changes are.
	recapPlace = "where its changes are"
)

// ranAs is what stands before a command in a row of /recap.
var ranAs = regexp.MustCompile(`(?m)^( +(?:\d+\. )?)bash: `)

// recapOnPage is the page of /recap without what it says for a terminal alone.
func (b *bgSession) recapOnPage(text string) string {
	text = ranAs.ReplaceAllString(text, "$1")
	rows := strings.Split(strings.NewReplacer(" · /swarm board", "", " · /teamwork board", "").Replace(text), "\n")
	if i := slices.Index(rows, recapPlace); i >= 0 && i+1 < len(rows) {
		if where := b.placeOnPage(b.ctx); where != "" {
			rows[i+1] = "  " + where
		}
	}
	return strings.Join(rows, "\n")
}

// pageColumns is how wide the page of a command is for another screen.
const pageColumns = 72

// commandSaid shows what a command has answered on the page, too.
func (b *bgSession) commandSaid(line string, res slash.Result) {
	name, _, ok := slash.ParseSlash(line)
	if closed, _ := slash.OnlyAtTerminal(line); b == nil || !ok || closed != "" {
		return
	}
	// The message that a skill or a goal sends to the model reads as the command, which would
	// stand there twice.
	if word, _, _ := strings.Cut(ui.TypedText(res.AgentPrompt), " "); word == "/"+name {
		b.talk.under(res.Output)
		return
	}
	if name == "recap" && res.Lay != nil {
		res.Output = b.recapOnPage(res.Lay(recapColumns))
	}
	b.talk.shows(ui.ClipOneLine(line, 200), res.Output, res.Markdown)
}

// wantedModel is the name in "/model <name>", "" for any other text.
func wantedModel(text string) string {
	if name, args, _ := slash.ParseSlash(text); name == "model" {
		return args
	}
	return ""
}

// Offers implements web.Sessions: the models and the commands of the session, from the lists that
// its terminal shows. Without an ID they are for one that begins in folder.
func (w *webSessions) Offers(ctx context.Context, id, folder string) (web.Offers, error) {
	dir, err := folder, error(nil)
	if id == "" {
		err = w.beginsIn(ctx, folder)
	} else {
		dir, _, err = w.placeOf(ctx, id)
	}
	if err != nil {
		return web.Offers{}, err
	}
	a, err := newApp(cliOptions{HomeDir: w.home, CWD: dir, PermissionMode: string(agent.ModeDefault)})
	if err != nil {
		return web.Offers{}, err
	}
	defer func() { _ = a.Close() }()
	if w.trust(ctx, a) == nil { // the skills of a folder are for who trusts it
		if err := a.attachTools(ctx, nil, nil); err != nil {
			return web.Offers{}, err
		}
	}
	router := slash.NewRouter(slash.Options{Models: a.LLMRouter, Config: a.Config, Skills: a.Skills})
	var out web.Offers
	for _, m := range router.ModelItems() {
		out.Models = append(out.Models, web.Offer{Name: ui.SingleLineTermSafe(m.Name), Does: m.Note})
	}
	commands := router.Commands()
	place := func(c slash.CommandSpec) int { // the skills, which the user has for a reason, then those of kode
		if slash.IsBuiltin(c.Name) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(commands, func(a, b slash.CommandSpec) int { return place(a) - place(b) })
	for _, c := range commands {
		if closed, _ := slash.OnlyAtTerminal("/" + c.Name); closed == "" || c.Name == "model" && id != "" {
			out.Commands = append(out.Commands, web.Offer{Name: ui.SingleLineTermSafe(c.Name), Takes: ui.SingleLineTermSafe(textutil.TruncateUTF8(c.ArgHint, 80)), Does: ui.SingleLineTermSafe(textutil.TruncateUTF8(c.Description, 300))})
		}
	}
	return out, nil
}

// SetModel implements web.Sessions.
func (w *webSessions) SetModel(ctx context.Context, id, name string) error {
	return w.change(ctx, id, name, w.setModel)
}

// change does what the user has chosen on the page with a session that the page can change.
func (w *webSessions) change(ctx context.Context, id, to string, do func(context.Context, *fleet.Session, string) error) error {
	row, err := w.store.Find(ctx, id)
	if err != nil {
		return err
	}
	if openElsewhere(row) {
		return web.RefusedError{Why: openInTerminal}
	}
	return do(ctx, &row, to)
}

// setModel gives a session the model that the user has chosen on the page, "" for the one it has.
// It is for this session alone, as from the terminal, and holds when it starts again.
func (w *webSessions) setModel(ctx context.Context, row *fleet.Session, name string) error {
	if name == "" || name == row.Model {
		return nil
	}
	a, err := newApp(cliOptions{HomeDir: w.home, CWD: cmp.Or(row.CWD, row.Origin), ModelOverride: row.Model, PermissionMode: string(agent.ModeDefault)})
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	m, err := slash.NewRouter(slash.Options{Models: a.LLMRouter, Config: a.Config}).UseModel(name)
	if err != nil {
		return web.RefusedError{Why: sentenceOf(err)}
	}
	if row.Alive {
		err := fleet.AskToSetModel(ctx, *row, name)
		if refused, ok := errors.AsType[*fleet.RefusedError](err); ok {
			return web.RefusedError{Why: sentenceOf(refused)}
		}
		if err := sessionAskError(row.ID, err); err != nil {
			return err
		}
	}
	row.Provider, row.Model, row.Effort = m.Provider, m.Model, m.ReasoningEffort
	return w.store.SetSettings(ctx, row.ID, row.Provider, row.Model, row.Effort, row.Mode)
}

// olderSession says why the page cannot ask a session in an older kode to do something, and what to do.
func olderSession(id string) error {
	return web.RefusedError{Why: "This session runs in an older kode. Let it finish, or run kode respawn " + id + " on the computer."}
}

// sessionAskError turns a refusal due to another version of kode into words for the page, and
// ignores a process that has already ended.
func sessionAskError(id string, err error) error {
	switch {
	case err == nil, errors.Is(err, fleet.ErrNotRunning):
		return nil
	case errors.Is(err, fleet.ErrUnknownAsk):
		return olderSession(id)
	}
	if other, ok := errors.AsType[*fleet.OtherVersionError](err); ok {
		return web.RefusedError{Why: sentenceOf(other)}
	}
	return err
}

func sentenceOf(err error) string {
	text := ui.SingleLineTermSafe(err.Error())
	return strings.ToUpper(text[:min(1, len(text))]) + text[min(1, len(text)):] + "."
}

// refuseTerminalCommand refuses a command whose answer or menu shows only in a terminal: nobody
// would see it, and the session would wait. where says where it works, such as "in a terminal".
func refuseTerminalCommand(text, where string) error {
	if name, others := slash.OnlyAtTerminal(text); name != "" {
		return web.RefusedError{Why: "/" + name + " works only " + where + ". Here you can use /" + strings.Join(others, ", /") + ", and the skills in the menu behind the slash."}
	}
	return nil
}

// Answer implements web.Sessions. It returns once the session has taken the answer. One that it
// does not take is taken back: what the page calls not taken must never count later.
func (w *webSessions) Answer(ctx context.Context, id, question string, a ui.OutsideAnswer) error {
	row, err := w.store.Find(ctx, id)
	if err != nil {
		return err
	}
	if !row.Alive || question == "" { // without a question it would be a message
		return fleet.ErrAnswered
	}
	// The session looks at this too, as kode web may be killed before it takes the answer back.
	a.Until = time.Now().Add(w.answerTime).UnixMilli()
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	m := fleet.Message{Text: string(raw), QuestionID: question}
	err = w.store.Send(ctx, row.ID, m)
	if errors.Is(err, fleet.ErrAnswerWaits) {
		return web.RefusedError{Why: "Another answer is on its way to the session. Look again in a moment."}
	}
	if err != nil {
		return err
	}
	arrived, late := w.awaitArrival(ctx, row.ID, question, w.answerTime)
	if arrived || errors.Is(late, fleet.ErrAnswered) {
		return late
	}
	ctx = context.WithoutCancel(ctx)
	if now, err := w.store.Find(ctx, row.ID); err == nil && !now.Alive && len(a.Answers) > 0 {
		return nil // words wait for the next process of the session, as a message does
	}
	back, err := w.store.TakeBack(ctx, row.ID, m)
	switch {
	case err != nil:
		return errors.Join(late, err)
	case !back: // the session was faster
		arrived, err := w.store.AnswerArrived(ctx, row.ID, question)
		if err == nil && !arrived { // that is the answer of somebody else
			err = fleet.ErrAnswered
		}
		return err
	case late != nil:
		return late
	}
	return web.RefusedError{Why: "The session did not take the answer, so it does not count. It may be busy: answer again in a moment."}
}

// Question implements web.Sessions: the question that a session currently asks, or
// fleet.ErrAnswered when it asks none that can be answered from the page.
func (w *webSessions) Question(ctx context.Context, id string) (ui.PageQuestion, error) {
	if strings.HasPrefix(id, savedMark) {
		if _, _, err := w.findSaved(ctx, id); err != nil {
			return ui.PageQuestion{}, err
		}
		return ui.PageQuestion{}, fleet.ErrAnswered
	}
	row, err := w.store.Find(ctx, id)
	if err != nil {
		return ui.PageQuestion{}, err
	}
	if !row.Alive || openElsewhere(row) || row.State != fleet.NeedsInput || row.AsksFor == "" {
		return ui.PageQuestion{}, fleet.ErrAnswered
	}
	raw, err := fleet.AskQuestion(ctx, row)
	switch {
	case errors.Is(err, fleet.ErrNotRunning):
		return ui.PageQuestion{}, fleet.ErrAnswered
	case errors.Is(err, fleet.ErrUnknownAsk):
		return ui.PageQuestion{}, web.RefusedError{Why: "This session runs in an older kode, which cannot show its question here. Open the session instead."}
	case err != nil:
		return ui.PageQuestion{}, err
	}
	var q ui.PageQuestion
	if err := json.Unmarshal(raw, &q); err != nil {
		return ui.PageQuestion{}, err
	}
	if q.ID == "" || q.Digest == "" {
		return ui.PageQuestion{}, fleet.ErrAnswered
	}
	return q, nil
}

// Recap implements web.Sessions: the morning-after summary from the same diary story as /recap.
func (w *webSessions) Recap(ctx context.Context, id string, all bool) (web.Recap, error) {
	var dir, origin, wtDir, transcript string
	saved := strings.HasPrefix(id, savedMark)
	if saved {
		sum, _, err := w.findSaved(ctx, id)
		if err != nil {
			return web.Recap{}, err
		}
		dir, origin, transcript = sum.CWD, sum.CWD, sum.ID
	} else {
		row, err := w.store.Find(ctx, id)
		if err != nil {
			return web.Recap{}, err
		}
		dir, origin, wtDir, transcript = cmp.Or(row.CWD, row.Origin), cmp.Or(row.Origin, row.CWD), row.Worktree, row.SessionID
	}
	a, err := newApp(cliOptions{HomeDir: w.home, CWD: dir, PermissionMode: string(agent.ModeDefault)})
	if err != nil {
		return web.Recap{}, err
	}
	defer func() { _ = a.Close() }()
	if err := w.trust(ctx, a); err != nil {
		if errors.Is(err, notTrustedError{}) {
			err = web.RefusedError{Why: "kode does not know yet whether you trust this folder. It asks once you send a message."}
		}
		return web.Recap{}, err
	}
	if err := a.attachTools(ctx, nil, nil); err != nil {
		return web.Recap{}, err
	}
	a.sessionID = func() string { return transcript }
	a.diary = a.newDiary(a.sessionID)
	var wt taskWorktree
	if wtDir != "" {
		if opened, err := a.openTaskWorktree(ctx, wtDir); err == nil {
			opened.branch = "worktree-" + sessionWorktreeName(id)
			wt = opened
		}
	}
	s := a.storyFor(ctx, wt, origin, all, time.Now())
	copyState := a.recapCopy(ctx, wt)
	out := s.forPage(folderName(origin), copyState, all)
	if !saved {
		if team := teamOf(w.store.Dir(id)); team != nil && team.Blocked > 0 && !slices.ContainsFunc(out.Waits, func(w web.RecapWait) bool { return w.Action == "team" }) {
			who := fmt.Sprintf("the team has %d blocked %s", team.Blocked, textutil.Plural(team.Blocked, "task", "tasks"))
			if team.Blocked == 1 && team.StuckBy != "" {
				who = team.StuckBy + " is stuck on a task"
			}
			out.Waits = append(out.Waits, web.RecapWait{Text: ui.SingleLineTermSafe(who), Action: "team"})
			out.Empty = false
		}
	}
	return out, nil
}

// Changes implements web.Sessions: what git says of the folder of the session, and without that
// what kode has done to files.
func (w *webSessions) Changes(ctx context.Context, id string) (web.Changes, error) {
	dir, transcript, err := w.placeOf(ctx, id)
	if err != nil {
		return web.Changes{}, err
	}
	a, err := newApp(cliOptions{HomeDir: w.home, CWD: dir, PermissionMode: string(agent.ModeDefault)})
	if err != nil {
		return web.Changes{}, err
	}
	defer func() { _ = a.Close() }()
	if err := w.trust(ctx, a); err != nil {
		if errors.Is(err, notTrustedError{}) {
			err = web.RefusedError{Why: "kode does not know yet whether you trust this folder. It asks once you send a message."}
		}
		return web.Changes{}, err
	}
	all := ""
	if !inOwnWorktree(a.Workspace) { // where others work, too
		all = " · all that is not committed in this folder, also what came from elsewhere"
	}
	changes, err := a.uncommittedChanges(ctx)
	if err != nil || len(changes.files) == 0 { // no repository, or all of it is in a commit
		if err := a.attachTools(ctx, nil, nil); err != nil {
			return web.Changes{}, err
		}
		if changes, err = a.sessionChanges(transcript); err != nil {
			return web.Changes{}, err
		}
		all = ""
	}
	if len(changes.files) == 0 {
		return web.Changes{Summary: "Nothing has changed.", Files: []ui.PageBlock{}}, nil
	}
	return web.Changes{Summary: changes.summary() + all, Files: changes.blocks()}, nil
}

// placeOf is where a session works, and the id of its conversation.
func (w *webSessions) placeOf(ctx context.Context, id string) (dir, transcript string, err error) {
	if strings.HasPrefix(id, savedMark) {
		sum, _, err := w.findSaved(ctx, id)
		return sum.CWD, sum.ID, err
	}
	row, err := w.store.Find(ctx, id)
	return cmp.Or(row.CWD, row.Origin), row.SessionID, err
}

// asking is the supervisor for one message. What a terminal would ask about it, such as whether
// the user trusts the folder, it asks on the page: agreed is the title of what the user has
// said yes to there.
func (w *webSessions) asking(agreed string) *supervisor {
	s := *w.supervisor
	s.confirm = func(_ context.Context, title, question string, notes ...string) (bool, error) {
		if agreed == title {
			return true, nil
		}
		return false, web.ConfirmError{Title: title, Asks: question, Notes: notes}
	}
	return &s
}

// session returns the background session id, and makes one for a saved conversation.
func (w *webSessions) session(ctx context.Context, id, agreed string) (fleet.Session, error) {
	if !strings.HasPrefix(id, savedMark) {
		return w.store.Find(ctx, id)
	}
	sum, db, err := w.findSaved(ctx, id)
	if err != nil {
		return fleet.Session{}, err
	}
	if row, there, err := w.store.OfTranscript(ctx, sum.ID); err != nil || there {
		return row, err
	}
	if config.IsLocked(filepath.Join(filepath.Dir(db), "open", sum.ID)) {
		return fleet.Session{}, web.RefusedError{Why: openInTerminal}
	}
	opts := cliOptions{HomeDir: w.home, CWD: sum.CWD, PermissionMode: string(agent.ModeDefault)}
	a, err := newApp(opts)
	if err != nil {
		return fleet.Session{}, err
	}
	defer func() { _ = a.Close() }()
	s := w.asking(agreed)
	if err := s.trust(ctx, a); err != nil {
		return fleet.Session{}, err
	}
	v := &fleetView{supervisor: s, app: a, opts: opts}
	if _, err := v.bring(ctx, sum); err != nil {
		return fleet.Session{}, err
	}
	row, _, err := w.store.OfTranscript(ctx, sum.ID)
	return row, err
}

// webModes are those that the page can choose. Bypass is not one of them.
var webModes = []agent.Mode{agent.ModeDefault, agent.ModeAcceptEdits, agent.ModePlan, agent.ModeAuto}

// SetMode implements web.Sessions.
func (w *webSessions) SetMode(ctx context.Context, id, mode string) error {
	return w.change(ctx, id, mode, w.setMode)
}

// setMode gives a session the mode that the user has chosen on the page, "" for the one it has.
func (w *webSessions) setMode(ctx context.Context, row *fleet.Session, mode string) error {
	if mode == "" || mode == row.Mode {
		return nil
	}
	if !slices.Contains(webModes, agent.Mode(mode)) {
		return web.RefusedError{Why: "This mode cannot be chosen here."}
	}
	var launch launchSettings
	if err := json.Unmarshal(row.Launch, &launch); err != nil {
		return err
	}
	launch.Mode = agent.Mode(mode) // the user themselves says so, as with shift+tab
	raw, err := json.Marshal(launch)
	if err != nil {
		return err
	}
	if row.Alive {
		if err := sessionAskError(row.ID, fleet.AskToSetMode(ctx, *row, mode)); err != nil {
			return err
		}
	}
	if err := errors.Join(w.store.SetLaunch(ctx, row.ID, raw, row.Unwatched || agent.Mode(mode).GoesAlone()),
		w.store.SetSettings(ctx, row.ID, row.Provider, row.Model, row.Effort, mode)); err != nil {
		return err
	}
	row.Mode = mode
	return nil
}

// webImages makes pictures of what the page has sent, as those that are pasted are.
func webImages(raw [][]byte) ([]llm.Image, error) {
	var out []llm.Image
	for _, data := range raw {
		kind := llm.ImageMediaType(data)
		if kind == "" {
			return nil, web.RefusedError{Why: "kode reads PNG, JPEG, GIF and WebP pictures, and this is none (" + http.DetectContentType(data) + ")."}
		}
		out = append(out, llm.Image{MediaType: kind, Data: data})
	}
	return out, nil
}

// Stop implements web.Sessions. A process that only starts can be asked once it is up.
func (w *webSessions) Stop(ctx context.Context, id string) error {
	row, err := w.store.Find(ctx, id)
	if err == nil {
		row, err = w.settled(ctx, row)
	}
	if err != nil {
		return err
	}
	return sessionAskError(row.ID, fleet.AskToInterrupt(ctx, row))
}

// beginsIn reports why no session of the page may begin in folder.
func (w *webSessions) beginsIn(ctx context.Context, folder string) error {
	folders, err := w.Folders(ctx)
	if err == nil && !slices.ContainsFunc(folders, func(f web.Folder) bool { return f.Path == folder }) {
		err = web.RefusedError{Why: "A session begins in a folder where kode was before."}
	}
	return err
}

// Start implements web.Sessions.
func (w *webSessions) Start(ctx context.Context, folder string, m web.Message) (string, error) {
	if err := w.beginsIn(ctx, folder); err != nil {
		return "", err
	}
	if err := refuseTerminalCommand(m.Text, "in a terminal"); err != nil {
		return "", err
	}
	mode := cmp.Or(m.Mode, string(agent.ModeDefault))
	if !slices.Contains(webModes, agent.Mode(mode)) {
		return "", web.RefusedError{Why: "This mode cannot be chosen here."}
	}
	images, err := webImages(m.Images)
	if err != nil {
		return "", err
	}
	opts := cliOptions{CWD: folder, PermissionMode: mode}
	limits, err := w.startLimits(opts)
	if err != nil {
		return "", err
	}
	row, err := w.asking(m.Agreed).start(ctx, dispatch{opts: opts, limits: limits, prompt: m.Text, images: images})
	if _, asks := errors.AsType[web.ConfirmError](err); err != nil && !asks && ctx.Err() == nil {
		// Most of these the user can mend, such as a repository without a commit.
		err = web.RefusedError{Why: w.clean.Clean(ui.SingleLineTermSafe(err.Error()))}
	}
	return row.ID, err
}

// Rename implements web.Sessions.
func (w *webSessions) Rename(ctx context.Context, id, name string) error {
	name, err := memory.NewSessionName(name)
	if err != nil {
		return web.RefusedError{Why: err.Error()}
	}
	if !strings.HasPrefix(id, savedMark) {
		return w.store.Rename(ctx, id, name)
	}
	sum, db, err := w.findSaved(ctx, id)
	if err != nil {
		return err
	}
	return w.withTalks(db, func(s *memory.SessionStore) error { return s.Rename(ctx, sum.CWD, sum.ID, name) })
}

// End implements web.Sessions.
func (w *webSessions) End(ctx context.Context, id string) error {
	row, err := w.store.Find(ctx, id)
	if err != nil {
		return err
	}
	if row.PID == os.Getpid() { // it serves this very page, and answers before it ends
		time.AfterFunc(goodbye, func() {
			defer crash.Recover()
			if _, err := w.stop(context.WithoutCancel(ctx), row); err != nil {
				w.log("end the session: " + err.Error())
			}
		})
		return nil
	}
	_, err = w.stop(ctx, row)
	return err
}

// goodbye is how long a session that the page ends, and that serves the page, goes on for the answer.
const goodbye = 300 * time.Millisecond
