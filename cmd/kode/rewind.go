package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type turnStateSnapshot struct {
	reads map[string][32]byte
	todos []ui.TodoItem
}

type historyTurn struct {
	historyIdx int
	prompt     string
	typed      string // the message as the user typed it, line breaks kept; commands of bash mode before it left out
	images     []llm.Image
	// begun means that a checkpoint before it holds its first steps, so the
	// conversation cannot go back to where it started.
	begun bool
}

type rewindTurnEntry struct {
	turn            int
	prompt          string
	typed           string
	images          []llm.Image
	changedFiles    int
	hasConversation bool
	historyKeep     int
}

func (e rewindTurnEntry) summary() ui.RewindTurnSummary {
	return ui.RewindTurnSummary{
		Turn:         e.turn,
		Prompt:       e.prompt,
		ChangedFiles: e.changedFiles,
	}
}

type rewindUI struct {
	app      *app
	prompter *ui.Prompter
	session  *agent.Session
	active   *activeSession
	// onConversationRewound runs once the conversation was cut back to
	// before a turn, with that turn's prompt and pictures: the REPL puts it back in the
	// input box and, in fullscreen, prints the shortened conversation again.
	onConversationRewound func(prompt string, images []llm.Image)
}

// noTurnsToRewind is what /rewind says at the start of a session.
const noTurnsToRewind = "no turns to rewind in this session"

func (u *rewindUI) command(ctx context.Context, rawArgs string) (string, error) {
	turns := u.turns()
	if len(turns) == 0 {
		return noTurnsToRewind, nil
	}
	arg := strings.TrimSpace(rawArgs)
	if u.prompter == nil || !u.prompter.CanAnswer() {
		if arg != "" {
			return "", errors.New("/rewind requires an interactive terminal")
		}
		return formatPlainRewindTurns(turns), nil
	}

	chosenTurn, ok, err := u.chooseRewindTurn(ctx, turns, arg)
	if err != nil || !ok {
		return leaveRewind(err)
	}

	idx := slices.IndexFunc(turns, func(t rewindTurnEntry) bool { return t.turn == chosenTurn })
	if idx < 0 {
		return "", fmt.Errorf("turn %d not found in this session", chosenTurn)
	}
	selected := turns[idx]

	turnsRemoved := turnsCutWith(turns, selected)
	sessID := u.active.currentID()
	plan, err := u.rewindPlan(sessID, selected)
	if err != nil {
		return "", err
	}

	mode, err := u.prompter.PickRewindMode(ctx, selected.summary(), turnsRemoved, len(plan.Files))
	if err != nil || mode == ui.RewindCancel {
		return leaveRewind(err)
	}
	mode, blocked := adjustRewindMode(selected, mode, plan)
	if blocked != "" {
		return blocked, nil
	}

	confirmed, err := u.prompter.ConfirmRewind(ctx, ui.RewindConfirmPrompt{
		Turn:         selected.turn,
		Prompt:       selected.prompt,
		Mode:         mode,
		TurnsRemoved: turnsRemoved,
		Files:        rewindFileSummaries(plan.Files),
	})
	if err != nil || !confirmed {
		return leaveRewind(err)
	}

	return u.applyRewind(ctx, selected, mode, plan)
}

func (u *rewindUI) chooseRewindTurn(ctx context.Context, turns []rewindTurnEntry, arg string) (int, bool, error) {
	if arg != "" {
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 {
			return 0, false, fmt.Errorf("invalid turn %q (usage: /rewind [turn])", ui.TermSafe(arg))
		}
		return n, true, nil
	}
	summaries := make([]ui.RewindTurnSummary, len(turns))
	for i, t := range turns {
		summaries[i] = t.summary()
	}
	return u.prompter.PickRewindTurn(ctx, summaries)
}

func (u *rewindUI) rewindPlan(sessID string, selected rewindTurnEntry) (tools.RestorePlan, error) {
	if u.app == nil || u.app.Tools == nil {
		return tools.RestorePlan{}, nil
	}
	return u.app.Tools.PlanRestore(sessID, selected.turn)
}

func adjustRewindMode(selected rewindTurnEntry, mode ui.RewindMode, plan tools.RestorePlan) (ui.RewindMode, string) {
	if !selected.hasConversation {
		if mode == ui.RewindConversationOnly {
			return mode, fmt.Sprintf("turn %d was already compacted; only its file checkpoint remains", selected.turn)
		}
		mode = ui.RewindCodeOnly // the conversation stays, and so do the checkpoints of its turns
	}
	if mode == ui.RewindCodeOnly {
		if len(plan.Files) == 0 {
			return mode, fmt.Sprintf("no file changes captured from turn %d onward (changes made by bash or ! are not captured)", selected.turn)
		}
		if plan.RestorableCount() == 0 {
			return mode, formatUnrestorableReport(selected.turn, plan.Files)
		}
	}
	return mode, ""
}

func rewindFileSummaries(files []tools.RestoreFilePlan) []ui.RewindFileSummary {
	summaries := make([]ui.RewindFileSummary, len(files))
	for i, f := range files {
		summaries[i] = ui.RewindFileSummary{
			Path:       f.RelPath,
			Action:     string(f.Action),
			Added:      f.Added,
			Removed:    f.Removed,
			ModeChange: f.ModeChange,
			Restorable: f.Restorable,
			Reason:     f.Reason,
			Keeps:      f.Keeps,
		}
	}
	return summaries
}

func (u *rewindUI) applyRewind(
	ctx context.Context,
	selected rewindTurnEntry,
	mode ui.RewindMode,
	plan tools.RestorePlan,
) (string, error) {
	var outcome tools.RestoreOutcome
	includeCode := mode == ui.RewindBoth || mode == ui.RewindCodeOnly
	includeConv := mode == ui.RewindBoth || mode == ui.RewindConversationOnly

	if includeCode && u.app != nil && u.app.Tools != nil {
		var err error
		outcome, err = u.app.Tools.ExecuteRestore(ctx, plan, includeConv)
		u.app.noteBack(plan.SessionID, slices.Concat(outcome.Restored, outcome.Deleted))
		if done := len(outcome.Restored) + len(outcome.Deleted); err != nil && done > 0 {
			return "", fmt.Errorf("stopped before the end: %d %s as before turn %d already (%s), the others are not: %w", done, textutil.Plural(done, "file is", "files are"),
				selected.turn, oneLine(strings.Join(slices.Concat(outcome.Restored, outcome.Deleted), ", ")), err)
		}
		if err != nil {
			return "", err
		}
		if u.app.Files != nil {
			u.app.Files.Invalidate()
		}
	}

	convRewound, left := false, ""
	if includeConv {
		convRewound, left = u.rewindConversation(ctx, selected, !includeCode)
	}

	return formatRewindResult(selected.turn, outcome, convRewound) + left, nil
}

// noteBack tells the diary that files of a session went back, and what of the changes is left.
func (a *app) noteBack(sessionID string, files []string) {
	changed, _ := a.Tools.SessionFiles(sessionID) // without them nothing is left
	for _, path := range files {
		h := happened{Kind: diaryBack, What: path}
		if i := slices.IndexFunc(changed, func(f tools.SessionFile) bool { return f.Path == path }); i >= 0 {
			_, h.Added, h.Removed = ui.DiffText(changed[i].Before, changed[i].After)
		}
		a.diary.note(h)
	}
}

// turnsCutWith counts the turns that leave the conversation when it goes back to
// before selected. With a turn that was compacted there are none: what it said is
// part of a summary, which later turns build on.
func turnsCutWith(turns []rewindTurnEntry, selected rewindTurnEntry) (n int) {
	for _, t := range turns {
		if selected.hasConversation && t.turn >= selected.turn && t.hasConversation {
			n++
		}
	}
	return n
}

// rewindConversation says, when it is done, what it has left for the next message.
func (u *rewindUI) rewindConversation(ctx context.Context, selected rewindTurnEntry, keepFiles bool) (done bool, left string) {
	if u.session == nil || u.active == nil {
		return false, ""
	}
	if keepFiles && u.app != nil {
		u.app.leaveFilesOfTurnsFrom(u.active.currentID(), selected.turn)
	}
	if !selected.hasConversation {
		return false, ""
	}
	left = u.cutConversation(selected)
	if u.app != nil {
		u.app.study().wentBack()
	}
	u.active.rewindToBeforeTurn(selected.turn)
	u.active.saveAfterRewind(ctx, u.app, u.session)
	if u.onConversationRewound != nil {
		u.onConversationRewound(selected.typed, selected.images)
	}
	return true, left
}

// leaveFilesOfTurnsFrom is for turns that leave the conversation while what they changed stays:
// that is then the work of the turn before them.
func (a *app) leaveFilesOfTurnsFrom(sessID string, turn int) {
	if err := a.Checkpoints.JoinTurnsFrom(sessID, turn); err != nil {
		a.warnOnce("/rewind cannot put back what the turns that are gone changed: " + err.Error())
		_ = a.Checkpoints.DiscardTurnsFrom(sessID, turn) // else the next turns would count after them
	}
}

// clearTodos takes the task list away, from the screen too.
func (a *app) clearTodos() {
	if a.Todos != nil {
		a.Todos.Clear()
	}
	if a.activity != nil {
		a.activity.RestoreTodos(nil)
	}
}

// commentsOf are the comments of the user in cut, which is to leave the conversation: those of its
// first message, which the user gets back to send it once more, and those that wait for the next.
func commentsOf(cut []llm.Message) string {
	if len(cut) == 0 {
		return ""
	}
	out := ui.UserComments(cut[0].Content)
	if last := cut[len(cut)-1]; len(cut) > 1 && last.Role == llm.RoleUser {
		out = strings.TrimSpace(out + "\n" + ui.UserComments(last.Content))
	}
	return out
}

// cutConversation takes the history, the todo list and the record of files
// read back to what they were before the selected turn. left says that comments of
// the user wait for the next message now.
func (u *rewindUI) cutConversation(selected rewindTurnEntry) (left string) {
	prevHist := u.session.History()
	keep := min(max(0, selected.historyKeep), len(prevHist))
	u.session.TruncateHistory(keep)
	if block := commentsOf(prevHist[keep:]); block != "" {
		u.session.AddUserContext(block)
		left = "\nyour comments go with your next message"
	}

	snap, hasSnap := u.active.snapshotForTurn(selected.turn)
	if u.app != nil && u.app.Todos != nil {
		var nextTodos []ui.TodoItem
		if hasSnap {
			nextTodos = snap.todos
		} else {
			nextTodos = reconstructTodosAt(prevHist, keep, u.app.Todos.MainItems())
		}
		if len(nextTodos) == 0 {
			u.app.clearTodos()
		} else {
			_ = u.app.Todos.SetMainItems(nextTodos)
			if u.app.activity != nil {
				u.app.activity.RestoreTodos(nextTodos)
			}
		}
	}

	if u.app != nil && u.app.ReadTracker != nil {
		if hasSnap {
			u.app.ReadTracker.Restore(snap.reads)
		} else {
			u.app.ReadTracker.Reset()
		}
	}
	return left
}

func (u *rewindUI) turns() []rewindTurnEntry {
	if u.session == nil || u.active == nil {
		return nil
	}
	hist := u.session.History()
	histTurns := extractHistoryTurns(hist)
	sessID := u.active.currentID()

	var counts map[int]int
	maxFileTurn := 0
	if u.app != nil && u.app.Checkpoints != nil {
		counts = u.app.Checkpoints.TurnCounts(sessID)
		for t := range counts {
			maxFileTurn = max(maxFileTurn, t)
		}
	}

	total := max(len(histTurns), u.active.currentTurnCount(), maxFileTurn)
	if total == 0 {
		return nil
	}

	firstHistTurn := total - len(histTurns) + 1
	var entries []rewindTurnEntry
	for t := 1; t < firstHistTurn; t++ {
		if counts[t] > 0 {
			entries = append(entries, rewindTurnEntry{
				turn:            t,
				prompt:          "(compacted turn)",
				changedFiles:    counts[t],
				hasConversation: false,
			})
		}
	}
	for i, ht := range histTurns {
		turnNum := firstHistTurn + i
		entries = append(entries, rewindTurnEntry{
			turn:            turnNum,
			prompt:          ht.prompt,
			typed:           ht.typed,
			images:          ht.images,
			changedFiles:    counts[turnNum],
			hasConversation: !ht.begun,
			historyKeep:     ht.historyIdx,
		})
	}

	// Newest turn first so the cursor starts on the most recent turn.
	slices.SortFunc(entries, func(a, b rewindTurnEntry) int {
		return cmp.Compare(b.turn, a.turn)
	})
	return entries
}

const sessionCompactionPrefix = ui.CheckpointHeader

func extractHistoryTurns(hist []llm.Message) []historyTurn {
	var out []historyTurn
	for i, m := range hist {
		if !agent.OpensTurn(hist, i) {
			continue
		}
		if i == 0 && strings.HasPrefix(m.Content, sessionCompactionPrefix) {
			continue
		}
		if i+1 >= len(hist) && !cutOff(hist) { // the output of a ! command, which the next prompt takes along
			continue
		}
		_, message := ui.SplitBashContext(ui.StripContextBlocks(m.Content))
		typed := typedTurnPrompt(message)
		prompt := cmp.Or(typed, typedTurnPrompt(m.Content)) // or the commands before it
		if prompt == "" && strings.TrimSpace(m.Content) != "" {
			prompt = "(kode went on by itself)"
		}
		out = append(out, historyTurn{
			historyIdx: i,
			prompt:     strings.Join(strings.Fields(prompt), " "),
			typed:      typed,
			images:     m.Images,
			begun:      len(out) == 0 && strings.Contains(hist[0].Content, agent.RunningTurnNote),
		})
	}
	return out
}

// typedTurnPrompt is a turn's user message as the user typed it: without what
// kode added to it.
func typedTurnPrompt(content string) string {
	return strings.TrimSpace(ui.TypedText(strings.TrimSuffix(content, agent.AgedImagesNote)))
}

// reconstructTodosAt recovers the main agent's todo list as of hist[:keep] when
// rewinding a resumed session that has no in-memory pre-turn snapshot.
func reconstructTodosAt(hist []llm.Message, keep int, current []ui.TodoItem) []ui.TodoItem {
	if keep <= 0 {
		return nil
	}
	if items, found := agent.LastTodos(hist[:keep]); found {
		return items
	}
	// Without one before the cut, the list was made after it, if there is one.
	if _, found := agent.LastTodos(hist[keep:]); found {
		return nil
	}
	return current
}

// leaveRewind tells a rewind that the user cancelled from one that failed.
func leaveRewind(err error) (string, error) {
	if err == nil || errors.Is(err, ui.ErrInputInterrupted) || errors.Is(err, context.Canceled) {
		return "cancelled", nil
	}
	return "", err
}

func formatPlainRewindTurns(turns []rewindTurnEntry) string {
	var b strings.Builder
	b.WriteString("turns in this session (changes made by bash or ! are not captured):")
	for _, t := range turns {
		preview := t.prompt
		if preview == "" {
			preview = "(empty prompt)"
		}
		runes := []rune(ui.TermSafe(preview))
		if len(runes) > 72 {
			preview = string(runes[:71]) + "…"
		} else {
			preview = string(runes)
		}
		fmt.Fprintf(&b, "\n  #%d  (%d %s)  %s", t.turn, t.changedFiles, textutil.Plural(t.changedFiles, "file", "files"), preview)
	}
	return b.String()
}

func formatUnrestorableReport(turn int, files []tools.RestoreFilePlan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "cannot restore files from turn %d onward:", turn)
	for _, f := range files {
		reason := f.Reason
		if reason == "" {
			reason = "modified outside kode's file tools"
		}
		fmt.Fprintf(&b, "\n  [warn] %s: not restorable (%s)", oneLine(f.RelPath), oneLine(reason))
	}
	return b.String()
}

func formatRewindResult(turn int, outcome tools.RestoreOutcome, convRewound bool) string {
	var parts []string
	if n := len(outcome.Restored); n > 0 {
		parts = append(parts, fmt.Sprintf("restored %d %s", n, textutil.Plural(n, "file", "files")))
	}
	if n := len(outcome.Deleted); n > 0 {
		parts = append(parts, fmt.Sprintf("deleted %d %s", n, textutil.Plural(n, "file", "files")))
	}
	if convRewound {
		parts = append(parts, "rewound conversation")
	}
	if n := len(outcome.Skipped); n > 0 {
		parts = append(parts, fmt.Sprintf("skipped %d not restorable", n))
	}
	summary := fmt.Sprintf("✓ rewound to before turn %d", turn)
	if len(parts) > 0 {
		summary += " (" + strings.Join(parts, ", ") + ")"
	}
	var b strings.Builder
	b.WriteString(summary)
	for _, sk := range outcome.Skipped {
		reason := sk.Reason
		if reason == "" {
			reason = "modified outside kode's file tools"
		}
		fmt.Fprintf(&b, "\n  [warn] %s: not restorable (%s)", oneLine(sk.RelPath), oneLine(reason))
	}
	return b.String()
}

func (s *activeSession) currentTurnCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnCount
}

func (s *activeSession) snapshotForTurn(turn int) (turnStateSnapshot, bool) {
	if s == nil {
		return turnStateSnapshot{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turnSnaps == nil {
		return turnStateSnapshot{}, false
	}
	snap, ok := s.turnSnaps[turn]
	return snap, ok
}

func (s *activeSession) rewindToBeforeTurn(turn int) {
	if s == nil || turn < 1 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if turn-1 < s.turnCount {
		s.turnCount = turn - 1
	}
	for t := range s.turnSnaps {
		if t >= turn {
			delete(s.turnSnaps, t)
		}
	}
}

// beginTurn allocates the 1-based turn number, snapshots ReadTracker and Todos,
// and activates file checkpointing on a.Tools until the returned closure runs.
func (s *activeSession) beginTurn(a *app, sess *agent.Session, goesOn bool) func() {
	if s == nil || a == nil || sess == nil {
		return func() { /* there is no turn to end */ }
	}
	preHist := sess.History()
	preHistLen := len(preHist)
	histTurns := len(extractHistoryTurns(preHist))
	// What is said now joins a turn that was cut off; only a message of kode gives way to it.
	goesOn = goesOn || cutOff(preHist) && !ui.SaidByKode(preHist[preHistLen-1].Content)

	var reads map[string][32]byte
	if a.ReadTracker != nil {
		reads = a.ReadTracker.Snapshot()
	}
	var todos []ui.TodoItem
	if a.Todos != nil {
		todos = a.Todos.MainItems()
	}

	s.mu.Lock()
	sessID := s.id
	diskMax := 0
	if a.Checkpoints != nil {
		diskMax = a.Checkpoints.MaxTurn(sessID)
	}
	s.turnCount = max(s.turnCount, histTurns, diskMax)
	nextTurn := s.turnCount + 1
	if goesOn && s.turnCount > 0 {
		nextTurn-- // it is the last one still
	}
	s.turnCount = nextTurn
	if s.turnSnaps == nil {
		s.turnSnaps = make(map[int]turnStateSnapshot)
	}
	if !goesOn { // else it has begun before
		s.turnSnaps[nextTurn] = turnStateSnapshot{reads: reads, todos: todos}
	}
	s.mu.Unlock()

	if a.Tools != nil {
		a.Tools.BeginTurn(sessID, nextTurn)
	}
	return func() {
		if a.Tools != nil {
			a.Tools.EndTurn()
		}
		if !goesOn && len(sess.History()) == preHistLen && (a.Checkpoints == nil || a.Checkpoints.TurnFileCount(sessID, nextTurn) == 0) {
			s.mu.Lock()
			if s.turnCount == nextTurn {
				s.turnCount = nextTurn - 1
			}
			delete(s.turnSnaps, nextTurn)
			s.mu.Unlock()
		}
	}
}

// saveAfterRewind persists the truncated session history (or deletes the stored
// row when rewound all the way before turn 1).
func (s *activeSession) saveAfterRewind(parentCtx context.Context, a *app, sess *agent.Session) {
	if s == nil || a == nil || sess == nil || a.Sessions == nil {
		return
	}
	hist := sess.History()
	if len(hist) > 0 {
		s.saveBestEffort(parentCtx, a, sess)
		return
	}
	s.mu.Lock()
	id, rev := s.id, s.revision
	s.lastCheckpoint = ""
	s.mu.Unlock()
	if rev <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), 5*time.Second)
	defer cancel()
	if err := a.Sessions.Delete(ctx, a.Workspace.CWD, id, rev); err != nil {
		a.warnOnce("session rewind not saved: " + err.Error())
		return
	}
	if err := a.Checkpoints.DeleteSession(id); err != nil {
		a.warnOnce("checkpoints of the deleted session not removed: " + err.Error())
	}
	s.mu.Lock()
	if s.id == id {
		s.revision = 0
	}
	s.mu.Unlock()
}
