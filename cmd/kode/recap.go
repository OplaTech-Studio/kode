package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/slash"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

const recapUsage = "usage: /recap [all] · /recap allow <number>"

// recap is /recap: what happened since the user last wrote, or in the whole session, from what kode
// has written down. No model is asked.
func (r *repl) recap(ctx context.Context, args string) (slash.Result, error) {
	verb, rest, _ := strings.Cut(args, " ")
	switch {
	case verb == "allow":
		return r.recapAllow(ctx, rest)
	case args != "" && args != "all":
		return slash.Result{}, errors.New(recapUsage)
	}
	story := r.app.story(ctx, args == "all", r.now())
	if story.empty() {
		said := "nothing has happened here since you wrote last · /recap all tells the whole session"
		if r.opts.Background == nil && !r.app.fleet.Empty() { // the night may have been in another one
			if others := r.app.goOnHere(ctx); others != "" {
				said += "\n" + others + "\n/resume opens one, and /recap tells of it there"
			}
		}
		return slash.Result{Output: said}, nil
	}
	return slash.Result{Output: story.lay(80), Lay: story.lay}, nil
}

// story is what happened in a part of a session.
type story struct {
	now, since time.Time
	began      string // what the user wrote then, "" for the whole session
	later      int    // how many messages came after that
	before     bool   // something happened before that, too
	waits      []string
	going      string   // the goal that is at work
	dropped    string   // the goal that the user gave up, which waits for nobody
	teams      []string // what the agents beside the conversation have done
	spent      []string // and what they took
	place      []string // where its changes are, when that is not the folder of the user
	taken      []string // or what the user has taken over of them
	others     []string // the changed files that no tool has edited
	todos      []ui.TodoItem
	happened   []happened
	// canRun are the refused commands of the whole session that the user can let run, by their number.
	canRun []refusal
}

// story tells what the diary has of the open session: all of it, or what came since the user last
// wrote and was away.
func (a *app) story(ctx context.Context, all bool, now time.Time) story {
	var wt taskWorktree
	origin := ""
	if a.background != nil {
		wt, origin = a.background.wt, a.background.origin
	}
	return a.storyFor(ctx, wt, origin, all, now)
}

// storyFor is story using wt and origin for copy-worktree inspection, shared by /recap and /api/recap.
func (a *app) storyFor(ctx context.Context, wt taskWorktree, origin string, all bool, now time.Time) story {
	s := story{now: now, since: now, happened: a.diary.read(a.sessionID())}
	whole, edited := s.happened, s.of(diaryFile)
	s.canRun = eachOnce(slices.DeleteFunc(s.of(diaryRefused), func(h happened) bool { return h.Asked == nil }))
	for i := range s.canRun {
		if a.Authorizer == nil {
			break
		}
		if err := a.mayRunNow(s.canRun[i].happened); err != nil {
			s.canRun[i].stale = err.Error()
		}
	}
	if !all {
		from := sinceWhen(s.happened)
		s.before = slices.ContainsFunc(s.happened[:from], func(h happened) bool { return h.Kind != diaryTyped })
		s.happened = s.happened[from:]
	}
	if len(s.happened) > 0 {
		s.since = time.UnixMilli(s.happened[0].At)
		if h := s.happened[0]; h.Kind == diaryTyped && !all {
			s.began = h.What
			s.later = len(s.of(diaryTyped)) - 1
		}
	}
	if a.Todos != nil {
		s.todos = a.Todos.MainItems()
	}
	s.others = a.byCommandsIn(ctx, wt, edited)
	s.waits = a.waitsForUser(ctx, s.happened)
	if at, goal := a.loopStatus.Load(), a.goalState.Load(); at != nil && goal != nil && a.goalAtWork() {
		s.going = *at + ": " + goal.Goal + " · " + goal.Now
	}
	if i := lastIndex(s.happened, diaryGoal); i >= 0 && s.happened[i].Bad && !a.hasGoal(a.sessionID()) {
		s.dropped = "goal " + s.happened[i].Why + ", and dropped: " + s.happened[i].What
	}
	s.teams, s.spent = a.teamsSince(ctx, s.since)
	where, taken := "", false
	if a.background != nil {
		where, taken = a.background.changesAt(ctx)
	} else if wt.dir != "" {
		if rep, err := a.copySummary(ctx, wt, origin); err == nil {
			where, taken = rep.where, rep.taken
		}
	}
	switch {
	case taken:
		s.taken = []string{where}
	case where != "":
		s.place = []string{where}
	}
	if here, _ := a.whereItIsIn(ctx, wt, origin, whole, s.since); here != "" {
		s.place = append(s.place, here)
	}
	return s
}

// sinceWhen is the entry that /recap begins at: the words behind which something happened. Who types
// /recap has just come back, and may have said good morning first. Words in the middle of the work do
// not count either, as what had happened by then is a part of it.
func sinceWhen(all []happened) int {
	from := -1
	for i, h := range all {
		if h.Kind == diaryTyped && slices.ContainsFunc(all[i:], func(h happened) bool { return h.Kind == diaryTurn && h.Took >= longTurn.Milliseconds() }) {
			from = i
		}
	}
	if from < 0 {
		from = lastIndex(all, diaryTyped)
	}
	for from > 0 && amidWork(all, from) {
		earlier := lastIndex(all[:from], diaryTyped)
		if earlier < 0 {
			break
		}
		from = earlier
	}
	return max(0, from)
}

// amidWork reports whether the words at i were written while a turn or a goal from before was under way.
func amidWork(all []happened, i int) bool {
	if slices.ContainsFunc(all[i:], func(h happened) bool { return h.Kind == diaryTurn && h.At-h.Took < all[i].At }) {
		return true
	}
	for _, h := range slices.Backward(all[:i]) {
		switch {
		case h.Kind == diaryGoal:
			return false
		case h.Kind == diaryTyped && strings.HasPrefix(h.What, "/goal ") && !strings.HasPrefix(all[i].What, "/goal "):
			return true
		}
	}
	return false
}

// teamsSince says how far the teams of the session are that have worked since then, and what they have
// taken, this conversation as their lead included.
func (a *app) teamsSince(ctx context.Context, since time.Time) (done, spent []string) {
	for _, kind := range []string{swarmBoardKind, teamworkBoardKind} {
		b, err := a.teamBoard(ctx, kind)
		if err != nil || !slices.ContainsFunc(b.Tasks, func(t ui.BoardTask) bool { return !t.At.Before(since) }) &&
			!slices.ContainsFunc(b.Log, func(l ui.BoardEntry) bool { return !l.At.Before(since) }) {
			continue
		}
		all, names := 0, []string(nil)
		for _, t := range b.Tasks {
			if t.Under {
				continue
			}
			if all++; t.Group == ui.BoardDone {
				names = append(names, t.Title)
			}
		}
		done = append(done, strings.TrimSuffix(fmt.Sprintf("the team did %d of %d tasks: %s", len(names), all, named(names)), ": "))
		if len(b.Brief) > 0 {
			spent = append(spent, "the team, from its start on: "+b.Brief[0])
		}
	}
	return done, spent
}

// whereItIs says where the files are that kode has edited: those in this folder that are in no commit
// yet, with others that have changed there since then, and those in folders that the user has added to
// it. outside says that there are such. A session in a copy of the folder says itself what is in that,
// and changes the others in their place.
func (a *app) whereItIs(ctx context.Context, all []happened, since time.Time) (place string, outside bool) {
	var wt taskWorktree
	origin := ""
	if a.background != nil {
		wt, origin = a.background.wt, a.background.origin
	}
	return a.whereItIsIn(ctx, wt, origin, all, since)
}

func (a *app) whereItIsIn(ctx context.Context, wt taskWorktree, origin string, all []happened, since time.Time) (place string, outside bool) {
	if a.checkGitRepository() != nil {
		return "", false
	}
	inCopy, root := wt.dir != "", a.Workspace.WorktreeRoot
	if inCopy && origin != "" {
		root = origin
	}
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	short := func(path string) string { return ui.ShortenPath(termSafe(path), a.Workspace.UserHomeDir, 0) }
	var files, others, parts []string
	for _, name := range slices.Sorted(maps.Keys(linesOf(all))) {
		_, err := os.Lstat(name)
		switch outside := filepath.IsAbs(name); {
		case !outside && !inCopy:
			files = append(files, name)
		case outside && err == nil:
			others = append(others, short(name))
		}
	}
	if here := a.notCommittedHere(ctx, files, all, since); here != "" {
		parts = append(parts, "in "+short(root)+","+notCommitted+": "+here)
	}
	if len(others) > 0 {
		parts = append(parts, "outside "+short(root)+": "+firstNames(others))
	}
	return strings.Join(parts, " · "), len(others) > 0
}

// notCommittedHere names those of files that are in no commit yet, and which others have changed since
// then: a command may have made them, or the user.
func (a *app) notCommittedHere(ctx context.Context, files []string, all []happened, since time.Time) string {
	if len(files) == 0 {
		return ""
	}
	look := []string{"--literal-pathspecs", "status", gitPorcelain, "--untracked-files=all", ignoreSubmoduleFiles}
	status, err := a.runGit(ctx, look...)
	if err != nil { // there may be too much of it
		if status, err = a.runGit(ctx, append(append(look, "--"), files...)...); err != nil {
			return ""
		}
	}
	var mine, others []string
	names, _ := statusNames(status)
	for _, name := range names {
		if slices.Contains(files, name) {
			if a.changedAgain(name, all) { // its edit may be gone, and what is there that of another session
				name += " (changed again since its edit)"
			}
			mine = append(mine, name)
		} else if info, err := a.WorkspaceRoot.Lstat(filepath.FromSlash(name)); err == nil && !info.ModTime().Before(since) {
			others = append(others, name)
		}
	}
	if len(mine) == 0 {
		return ""
	}
	if len(others) > 0 {
		return firstNames(mine) + " · changed meanwhile, by a command or by you: " + firstNames(others)
	}
	return firstNames(mine)
}

// changedAgain reports whether a file is not as the last edit of kode has left it.
func (a *app) changedAgain(name string, all []happened) bool {
	const most = 10 << 20
	for _, h := range slices.Backward(all) {
		switch {
		case h.What != name || h.Kind != diaryFile && h.Kind != diaryBack:
			continue
		case h.Sum == "": // as after a rewind
			return false
		}
		path := filepath.FromSlash(name)
		if info, err := a.WorkspaceRoot.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > most {
			return false
		}
		data, err := a.WorkspaceRoot.ReadFile(path)
		return err == nil && fileSum(data) != h.Sum
	}
	return false
}

// leftHere says where the files are that kode has edited in a session since then, when that is the
// folder of the user: in any other one the session says so after each turn.
func (a *app) leftHere(session string, since time.Time) string {
	all := slices.DeleteFunc(a.diary.read(session), func(h happened) bool { return h.At < since.UnixMilli() })
	if len(linesOf(all)) == 0 {
		return ""
	}
	switch where, outside := a.whereItIs(context.WithoutCancel(a.remoteCtx), all, since); {
	case where == "":
		return ""
	case outside:
		return "\nits changes are " + where + " · /diff session shows them"
	default:
		return "\nits changes are " + where + " · /diff shows all changes"
	}
}

// byCommandsIn names the files of a worktree that are others by now and that no tool of kode has
// edited.
func (a *app) byCommandsIn(ctx context.Context, wt taskWorktree, edited []happened) []string {
	if wt.dir == "" {
		return nil // what the user has changed there is among them
	}
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	names, _, err := a.openNamesIn(ctx, wt)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(names, func(name string) bool {
		return slices.ContainsFunc(edited, func(h happened) bool {
			return h.What == name || strings.HasSuffix(name, "/") && strings.HasPrefix(h.What, name) // a new folder
		})
	})
}

func lastIndex(all []happened, kind string) int {
	for i, h := range slices.Backward(all) {
		if h.Kind == kind {
			return i
		}
	}
	return -1
}

// waitsForUser is what goes on only once the user has done something.
func (a *app) waitsForUser(ctx context.Context, all []happened) (out []string) {
	if i := lastIndex(all, diaryGoal); i >= 0 && all[i].Bad && a.hasGoal(a.sessionID()) { // else the user has dropped it
		why := strings.TrimLeft(strings.TrimPrefix(all[i].Why, "not reached"), ":, ")
		if why != "" {
			why = ", " + why
		}
		out = append(out, "the goal is not reached"+why+" at "+clockOf(all[i])+": "+all[i].What+" · /goal resume goes on with it")
	}
	for _, kind := range []string{"swarm", "teamwork"} {
		b, err := a.teamBoard(ctx, kind)
		if err != nil || b.Over {
			continue
		}
		for _, t := range b.Tasks {
			if t.Group == ui.BoardBlocked {
				out = append(out, "the team is stuck at "+t.Title+": "+t.Note+" · /"+kind+" board")
			}
		}
	}
	return out
}

func (s story) empty() bool {
	return len(s.waits) == 0 && !slices.ContainsFunc(s.happened, func(h happened) bool { return h.Kind != diaryTyped })
}

func (s story) of(kind string) (out []happened) {
	for _, h := range s.happened {
		if h.Kind == kind {
			out = append(out, h)
		}
	}
	return out
}

// refusal is something that was not allowed, with how often it was tried.
type refusal struct {
	happened
	times int
	stale string // why it may not run as it was any more, "" while it may
}

// eachOnce has each refusal once, the last one of its kind with its reason, in the place of the first.
func eachOnce(all []happened) (out []refusal) {
	for _, h := range all {
		i := slices.IndexFunc(out, func(r refusal) bool { return r.same(h) })
		if i < 0 {
			out = append(out, refusal{happened: h, times: 1})
			continue
		}
		out[i] = refusal{happened: h, times: out[i].times + 1}
	}
	return out
}

func (r refusal) same(h happened) bool {
	return ui.ClipOneLine(r.What, 0) == ui.ClipOneLine(h.What, 0) && r.By == h.By
}

const (
	// recapMost is how many of a kind the page names. The rest is counted.
	recapMost = 6
	recapName = 60
	// noteworthyWait is how long the provider has to have been waited for, all in all: a request that
	// is made again after a moment is no news.
	noteworthyWait = 10 * time.Second
)

func (s story) heading() string {
	head := "the whole session, begun"
	if s.began != "" {
		head = "since you wrote " + strconv.Quote(ui.ClipOneLine(s.began, recapName)) + ","
	}
	ago := "less than a minute"
	if past := s.now.Sub(s.since).Round(time.Minute); past > 0 {
		ago = plainDuration(past)
	}
	out := fmt.Sprintf("%s %s ago", head, ago)
	if s.later > 0 { // or who remembers the last one wonders why this is the first
		out += fmt.Sprintf(", and %d more %s after that", s.later, textutil.Plural(s.later, "message", "messages"))
	}
	return out
}

// lay is the page at a width.
func (s story) lay(width int) string {
	var b strings.Builder
	b.WriteString(s.heading() + "\n")
	if s.before {
		b.WriteString("/recap all tells what was before\n")
	}
	part := func(title string, rows []string) {
		if len(rows) == 0 {
			return
		}
		b.WriteString("\n" + title + "\n")
		for _, row := range rows {
			b.WriteString("  " + ui.ClipOneLine(row, max(20, 3*width-10)) + "\n")
		}
	}
	done, failed := s.ended()
	if len(s.waits) == 0 && s.going == "" && s.began != "" { // what one wants to know first
		s.waits = []string{"no question is open"}
	}
	part("needs you", s.waits)
	if s.going != "" {
		part("at work", []string{s.going})
	}
	part("done", done)
	part("where its changes are", s.place) // before what failed, or they look like those of that
	part("its changes", s.taken)
	part("failed", failed)
	part("refused", s.notAllowed())
	part("used", append(s.used(), s.spent...))
	return strings.TrimRight(b.String(), "\n")
}

// ended is what was brought to an end, and what failed.
func (s story) ended() (out, failed []string) {
	for _, h := range s.of(diaryGoal) {
		if !h.Bad {
			out = append(out, "✓ goal "+h.Why+" at "+clockOf(h)+": "+h.What)
		}
	}
	if s.dropped != "" {
		out = append(out, s.dropped)
	}
	for _, kind := range []struct{ kind, one, many string }{{diaryAgent, "agent", "agents"}, {diaryCommand, "command in the background", "commands in the background"}, {diaryLet, "refused command that you let run", "refused commands that you let run"}} {
		all := s.of(kind.kind)
		ended := 0
		for _, h := range all {
			if ended++; h.Bad {
				ended--
				failed = append(failed, strings.TrimSuffix(kind.one+" "+oneLine(h.What)+": "+h.Why, ": "))
			}
		}
		if ended > 0 {
			out = append(out, fmt.Sprintf("%d %s done", ended, textutil.Plural(ended, kind.one+" is", kind.many+" are")))
		}
	}
	var finished []string
	for _, t := range s.todos {
		if t.Status == ui.TodoCompleted {
			finished = append(finished, t.Content)
		}
	}
	if len(finished) > 0 {
		out = append(out, fmt.Sprintf("%d of %d steps: %s", len(finished), len(s.todos), named(finished)))
	}
	out = append(append(out, s.teams...), s.files()...)
	if commits := s.of(diaryCommit); len(commits) > 0 {
		names := make([]string, len(commits))
		for i, h := range commits {
			names[i] = h.Why + " " + h.What
		}
		out = append(out, fmt.Sprintf("%d %s: %s", len(names), textutil.Plural(len(names), "commit", "commits"), named(names)))
	}
	return out, failed
}

// named lists the first of names and counts the rest.
func named(names []string) string {
	out := strings.Join(names[:min(len(names), recapMost)], " · ")
	if more := len(names) - recapMost; more > 0 {
		out += fmt.Sprintf(" · and %d more", more)
	}
	return out
}

// linesOf is how many lines were added to each edited file and removed from it, without those
// that a rewind has put back.
func linesOf(all []happened) map[string][2]int {
	lines := map[string][2]int{}
	for _, h := range all {
		n, known := lines[h.What]
		switch {
		case h.Kind == diaryFile:
			lines[h.What] = [2]int{n[0] + h.Added, n[1] + h.Removed}
		case h.Kind == diaryBack && h.Added+h.Removed == 0:
			delete(lines, h.What)
		case h.Kind == diaryBack && known:
			lines[h.What] = [2]int{h.Added, h.Removed}
		}
	}
	return lines
}

// files is the changed files with their lines, the most changed first.
func (s story) files() []string {
	lines := linesOf(s.happened)
	paths := slices.Sorted(maps.Keys(lines))
	var added, removed int
	for _, n := range lines {
		added, removed = added+n[0], removed+n[1]
	}
	if len(paths) == 0 {
		return nil
	}
	slices.SortStableFunc(paths, func(a, b string) int {
		return cmp.Compare(lines[b][0]+lines[b][1], lines[a][0]+lines[a][1])
	})
	names := make([]string, len(paths))
	for i, p := range paths {
		names[i] = fmt.Sprintf("%s +%d -%d", ui.ShortenPath(ui.SingleLineTermSafe(p), "", 2*recapName), lines[p][0], lines[p][1])
	}
	out := "1 file edited: " + names[0]
	if len(paths) > 1 {
		out = fmt.Sprintf("%d files edited, +%d -%d: %s", len(paths), added, removed, named(names))
	}
	if len(s.others) > 0 {
		out += " · by its commands: " + firstNames(s.others)
	}
	return []string{out}
}

// outsideAgain is the way for what the sandbox refused. The command as it was would end there again, and
// whether it may leave the sandbox is asked right before it does.
const outsideAgain = "what the sandbox refused: tell kode to run it outside of it, and it asks you first"

type storyRefusal struct {
	rawWhat string
	by      string
	why     string
	times   int
	allow   int
	status  string
}

func (s story) collectRefusals() (items []storyRefusal, more int, sandbox bool) {
	all := eachOnce(s.of(diaryRefused))
	for i, r := range all {
		allow, status := 0, ""
		ran := slices.ContainsFunc(s.of(diaryLet), func(h happened) bool { return h.What == r.What && h.At >= r.At })
		stale := ""
		if n := 1 + slices.IndexFunc(s.canRun, func(c refusal) bool { return c.same(r.happened) }); n > 0 && !ran {
			if stale = s.canRun[n-1].stale; stale == "" {
				allow = n
			}
		}
		if i >= 2*recapMost {
			continue // only counted
		}
		switch {
		case ran:
			status = "you let it run"
		case slices.ContainsFunc(s.of(diaryRan), func(h happened) bool { return h.What == r.What && h.At >= r.At }):
			status = "it ran later"
		case stale != "":
			status = stale
		}
		items = append(items, storyRefusal{rawWhat: r.What, by: r.By, why: r.Why, times: r.times, allow: allow, status: status})
	}
	return items, max(0, len(all)-2*recapMost), slices.ContainsFunc(all, func(r refusal) bool { return r.By == tools.HeldBySandbox })
}

func (s story) notAllowed() (out []string) {
	items, more, sandbox := s.collectRefusals()
	offered := false
	for _, r := range items {
		mark := "   "
		if r.allow > 0 {
			offered, mark = true, fmt.Sprintf("%d. ", r.allow)
		}
		row := mark + ui.WithoutMiddle(ui.ClipOneLine(r.rawWhat, 0), 3*recapName)
		if r.times > 1 {
			row += fmt.Sprintf(" · %d times", r.times)
		}
		if r.by != "" {
			row += " · by " + r.by + ":"
		} else {
			row += " ·"
		}
		after := ""
		if r.status != "" {
			after = " · " + r.status
		}
		out = append(out, strings.TrimRight(row+" "+r.why, ": ·")+after) // the user need not say why
	}
	if more > 0 {
		out = append(out, fmt.Sprintf("   and %d more", more))
	}
	if offered {
		out = append(out, "/recap allow <number> lets one with a number run, once")
	}
	if sandbox {
		out = append(out, outsideAgain)
	}
	return out
}

// forPage returns the structured recap for kode web from the exact same story as /recap,
// keeping refused commands whole without middle-truncation.
func (s story) forPage(folder string, copy *web.RecapCopy, all bool) web.Recap {
	done, failed := s.ended()
	items, _, sandbox := s.collectRefusals()
	out := web.Recap{
		Since:   ui.SingleLineTermSafe(s.heading()),
		All:     all,
		Before:  s.before,
		Empty:   s.empty() && copy == nil,
		Folder:  ui.SingleLineTermSafe(folder),
		Copy:    copy,
		Sandbox: sandbox,
	}
	for _, w := range s.waits {
		wait := web.RecapWait{Text: ui.SingleLineTermSafe(w)}
		switch {
		case strings.Contains(w, " · /goal resume "):
			text, _, _ := strings.Cut(w, " · /goal resume ")
			wait = web.RecapWait{Text: ui.SingleLineTermSafe(text), Action: "goal"}
		case strings.HasSuffix(w, " · /swarm board"), strings.HasSuffix(w, " · /teamwork board"):
			text := strings.TrimSuffix(strings.TrimSuffix(w, " · /swarm board"), " · /teamwork board")
			wait = web.RecapWait{Text: ui.SingleLineTermSafe(text), Action: "team"}
		}
		out.Waits = append(out.Waits, wait)
	}
	for _, d := range done {
		out.Done = append(out.Done, ui.SingleLineTermSafe(d))
	}
	for _, f := range failed {
		out.Failed = append(out.Failed, ui.SingleLineTermSafe(f))
	}
	for _, p := range s.place {
		if copy != nil && !strings.HasPrefix(p, "outside ") {
			continue // copy card already displays what is in the worktree copy
		}
		out.Place = append(out.Place, ui.SingleLineTermSafe(p))
	}
	if copy == nil {
		for _, t := range s.taken {
			out.Place = append(out.Place, ui.SingleLineTermSafe(t))
		}
	}
	for _, r := range items {
		cmd := strings.TrimPrefix(r.rawWhat, "bash: ")
		out.Refused = append(out.Refused, web.RecapRefusal{
			Command: ui.TermSafe(cmd),
			By:      ui.SingleLineTermSafe(r.by),
			Why:     ui.SingleLineTermSafe(r.why),
			Times:   r.times,
			Allow:   r.allow,
			Status:  ui.SingleLineTermSafe(r.status),
		})
	}
	for _, fig := range append(s.used(), s.spent...) {
		out.Figures = append(out.Figures, ui.SingleLineTermSafe(fig))
	}
	return out
}

// turnsOf counts turns, of which some broke off. Nobody counts these among the turns of a goal.
func turnsOf(all, broke int) string {
	whole := all - broke
	if broke == 0 || whole <= 0 {
		whole = max(1, all)
	}
	out := fmt.Sprintf("%d %s", whole, textutil.Plural(whole, "turn", "turns"))
	switch {
	case broke == 0:
		return out
	case all <= broke:
		return out + " that broke off"
	}
	return fmt.Sprintf("%s and %d that broke off", out, broke)
}

// clockOf is when h was, by the clock on the wall.
func clockOf(h happened) string { return time.UnixMilli(h.At).Format("15:04") }

// waited are the waits for the provider, each as long as it really was: the words of the user, or a turn
// that something else began, end one that was to last until a time.
func (s story) waited() (out []happened) {
	for i, h := range s.happened {
		if h.Kind != diaryWait {
			continue
		}
		if h.Until > 0 {
			over := min(h.Until, s.now.UnixMilli())
			for _, next := range s.happened[i+1:] {
				began := next.At - next.Took
				if (next.Kind == diaryTyped || next.Kind == diaryTurn) && began >= h.At {
					over = min(over, began)
				}
			}
			h.Took = over - h.At
		}
		out = append(out, h)
	}
	return out
}

// inThePast is why the provider had to be asked again, now that it is over.
func inThePast(why string) string {
	return strings.Replace(strings.Replace(why, " is ", " was ", 1), " has ", " had ", 1)
}

func (s story) used() []string {
	var total happened
	turns, waits, cut, broke := s.of(diaryTurn), s.waited(), 0, ""
	whole := 0
	for _, h := range turns {
		if !h.More {
			whole++
		}
		if h.Bad {
			if cut++; cut == 1 {
				broke = h.What
			} else if broke != h.What {
				broke = ""
			}
		}
		for _, w := range waits { // that is told apart
			if w.At < h.At && w.At >= h.At-h.Took {
				total.Took -= w.Took
			}
		}
		total.Took, total.Cost, total.In, total.Cached, total.Out = total.Took+h.Took, total.Cost+h.Cost, total.In+h.In, total.Cached+h.Cached, total.Out+h.Out
	}
	var out []string
	if len(turns) > 0 {
		worked := turnsOf(whole, cut)
		if why, _, _ := strings.Cut(broke, " (HTTP "); why != "" {
			worked += " (" + inThePast(why) + ")"
		}
		row := fmt.Sprintf("%s, %s at work", worked, plainDuration(max(time.Second, time.Duration(total.Took)*time.Millisecond).Round(time.Second)))
		if total.Cost > 0 {
			row = fmt.Sprintf("$%.2f · ", total.Cost) + row
		}
		if total.In > 0 {
			row += fmt.Sprintf(" · %s tokens in (%d%% cached), %s out", ui.FormatTokens(total.In), total.Cached*100/total.In, ui.FormatTokens(total.Out))
		}
		out = append(out, row)
	}
	var waited int64
	why := ""
	for _, h := range waits {
		if waited, why = waited+h.Took, h.Why; !h.More {
			why = inThePast(why)
		}
	}
	if waited >= noteworthyWait.Milliseconds() {
		out = append(out, "waited "+plainDuration((time.Duration(waited)*time.Millisecond).Round(time.Second))+" for the provider: "+why)
	}
	return out
}
