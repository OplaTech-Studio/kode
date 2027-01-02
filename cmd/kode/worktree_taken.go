package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
	"github.com/OplaTech-Studio/kode/internal/web"
)

const maxRecapCopyFiles = 30

// takenOver is what the user has applied of a worktree with /worktrees.
type takenOver struct {
	at  time.Time // the last time, zero for never
	had []string  // the files that it was about
	new []string  // those that are others in the worktree since
	// gone are those whose change is not whole in the folder of the user any more; had is without them.
	gone []string
	// unseen are the submodules of which kode cannot say that.
	unseen []string
}

// takenOf reads what was applied of wt. start is the commit that it was made at, or "" to find
// that out. For a worktree that nothing was taken of it costs a look for one file.
func (a *app) takenOf(ctx context.Context, wt taskWorktree, start string) (t takenOver) {
	path := a.appliedPath(filepath.Base(wt.dir))
	info, err := os.Stat(path)
	if err != nil {
		return t
	}
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	then, err := config.ReadRegularFileMax(path, procgroup.MaxOutputBytes)
	if err == nil && start == "" {
		start, err = a.startOf(ctx, wt)
	}
	if err != nil {
		return t
	}
	now, err := a.changesSince(ctx, wt, start)
	if err != nil || now.checkPatch() != nil {
		return t
	}
	t.at, t.unseen = info.ModTime(), now.submodules
	t.had, t.new = diffApplied(then, now, a.wasThere(filepath.Base(wt.dir)))
	after := patchOfEach(now.patch)
	for i, name := range t.new { // or a file that applying it would delete reads like one that it brings
		if head, _, _ := strings.Cut(after[name], "\n@@"); strings.Contains(head, "\ndeleted file mode ") {
			t.new[i] = name + " (deleted)"
		}
	}
	home, done, err := a.atHome()
	if err == nil {
		t.gone, err = home.takenOut(ctx, start, then)
		done()
	}
	if err != nil {
		a.Logger.Warn("look whether what was applied is still there", zap.Error(err))
	}
	t.had = slices.DeleteFunc(t.had, func(file string) bool { return slices.Contains(t.gone, file) })
	return t
}

// diffApplied compares the patch applied last (then) with what the worktree holds now. had are the
// files that then touched, and fresh are those that differ in now (added, changed, or gone since). What
// was there before it was applied is not taken out again, so that it is no news when it is gone.
func diffApplied(then []byte, now gitChanges, there []string) (had, fresh []string) {
	before, after := patchOfEach(then), patchOfEach(now.patch)
	for _, f := range splitPatch(string(then)) {
		file, _, _ := readFilePatch(f)
		had = append(had, file.path)
		if _, still := after[file.path]; !still && !slices.Contains(there, file.path) {
			fresh = append(fresh, file.path)
		}
	}
	for _, f := range now.files {
		if before[f.path] != after[f.path] {
			fresh = append(fresh, f.path)
		}
	}
	return had, fresh
}

// copyWaitingFiles counts how many changed files wait in wt beyond what was already applied.
func (a *app) copyWaitingFiles(ctx context.Context, wt taskWorktree) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	start, err := a.startOf(ctx, wt)
	if err != nil {
		return 0, err
	}
	now, err := a.changesSince(ctx, wt, start)
	if err != nil || len(now.files) == 0 {
		return 0, err
	}
	then, err := config.ReadRegularFileMax(a.appliedPath(filepath.Base(wt.dir)), procgroup.MaxOutputBytes)
	if err != nil || now.checkPatch() != nil {
		return len(now.files), nil
	}
	_, fresh := diffApplied(then, now, a.wasThere(filepath.Base(wt.dir)))
	return len(fresh), nil
}

// copyOf names the folder that the session works in a copy of, as "in the copy of ~/shop", or is "".
func (b *bgSession) copyOf(userHome string) string {
	if b == nil || b.wt.dir == "" {
		return ""
	}
	return "in the copy of " + ui.ShortenPath(termSafe(b.origin), userHome, 0)
}

// lastTaken is when the user has last applied what the session has changed, zero for never.
func (b *bgSession) lastTaken() (at time.Time) {
	if info, err := os.Stat(b.applied); err == nil {
		at = info.ModTime()
	}
	return at
}

// tellPlace says after a turn, or at the end of a goal, where the changes of the session are. What is half
// done is nothing to apply yet.
func (b *bgSession) tellPlace(ctx context.Context) {
	if b.repl.app.goalAtWork() {
		return
	}
	where, taken := b.changesAt(ctx)
	if where == "" {
		return
	}
	onPage, sum := b.placeOnPage(ctx), b.copyStands(ctx)
	if taken {
		where = "its changes were " + where
		onPage = where
	}
	b.mu.Lock()
	known := taken && (b.saidTaken == where || b.appliedHere)
	b.appliedHere = false
	if b.saidTaken = ""; taken {
		b.saidTaken = where
	}
	b.mu.Unlock()
	if news := b.talk.changed(onPage, sum); news && !taken || taken && !known {
		b.repl.activity.Info(where)
	}
}

// copyStands stands for what the copy holds that the folder of the user does not have: its commit, and
// the files that are in none, by their sizes and times. Of a new folder only the names in it count.
func (b *bgSession) copyStands(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, cwdGitTimeout)
	defer cancel()
	sum := sha256.New()
	head, _ := b.repl.app.runGitIn(ctx, b.wt, "rev-parse", "HEAD")
	_, _ = fmt.Fprintln(sum, head)
	names, _, _ := b.repl.app.openNamesIn(ctx, b.wt)
	for _, name := range names {
		size, at := int64(-1), time.Time{} // of one that was deleted
		if info, err := os.Lstat(filepath.Join(b.wt.dir, filepath.FromSlash(name))); err == nil {
			size, at = info.Size(), info.ModTime()
		}
		_, _ = fmt.Fprintln(sum, name, size, at.UnixNano())
	}
	return hex.EncodeToString(sum.Sum(nil)[:8])
}

// appliesHere says that the user applies the changes in the terminal of the session itself, which
// tells them so right there.
func (b *bgSession) appliesHere() {
	if b != nil {
		b.mu.Lock()
		b.appliedHere = true
		b.mu.Unlock()
	}
}

type copyReport struct {
	where  string
	taken  bool
	branch string
}

// copySummary inspects a session's worktree copy without mutating the registry.
func (a *app) copySummary(ctx context.Context, wt taskWorktree, origin string) (copyReport, error) {
	if wt.dir == "" {
		return copyReport{}, nil
	}
	branch, open, commits, err := a.changesIn(ctx, wt)
	if err != nil {
		return copyReport{}, err
	}
	rep := copyReport{branch: branch}
	home := ui.ShortenPath(termSafe(origin), a.Workspace.UserHomeDir, 0)
	if t := a.takenOf(ctx, wt, ""); !t.at.IsZero() && (open+commits > 0 || len(t.new) > 0) {
		rep.where, rep.taken = t.says(true), true
		if len(t.new) > 0 {
			rep.where += " · /worktrees in a terminal applies that to " + home
		}
		return rep, nil
	}
	if open+commits == 0 {
		return rep, nil
	}
	it := textutil.Plural(open+commits, "it", "them")
	rep.where = a.inCopyFor(ctx, wt, home, open, commits) + " · /diff shows " + it + " · /worktrees applies " + it
	return rep, nil
}

// recapCopy returns the structured copy-worktree state for the web recap screen, or nil when
// the session has no worktree copy with pending or applied changes.
func (a *app) recapCopy(ctx context.Context, wt taskWorktree) *web.RecapCopy {
	if wt.dir == "" {
		return nil
	}
	_, open, commits, err := a.changesIn(ctx, wt)
	if err != nil {
		return nil
	}
	t := a.takenOf(ctx, wt, "")
	if open+commits == 0 && t.at.IsZero() {
		return nil
	}
	start, err := a.startOf(ctx, wt)
	var files []web.RecapFile
	more := 0
	if err == nil {
		if changes, err := a.changesSince(ctx, wt, start); err == nil {
			for i, f := range changes.files {
				if i >= maxRecapCopyFiles {
					more = len(changes.files) - maxRecapCopyFiles
					break
				}
				files = append(files, web.RecapFile{Path: ui.SingleLineTermSafe(f.path), Added: f.added, Deleted: f.deleted})
			}
		}
	}
	applied := !t.at.IsZero() && len(t.new) == 0
	note := ""
	if !t.at.IsZero() {
		note = ui.SingleLineTermSafe(t.says(true))
	}
	if !applied && len(files) == 0 && commits == 0 {
		return nil
	}
	return &web.RecapCopy{Files: files, Commits: commits, Applied: applied, Note: note, More: more}
}

// changesAt says where the changes of a session are that works in a worktree of its own, "" when there
// are none or the folder of the user has them. taken says that the user has applied some, which
// is what it tells of then.
func (b *bgSession) changesAt(ctx context.Context) (where string, taken bool) {
	if b == nil || b.wt.dir == "" {
		return "", false
	}
	rep, err := b.repl.app.copySummary(ctx, b.wt, b.origin)
	if err != nil {
		b.log("look at the worktree", err)
		return "", false
	}
	b.write("note the branch", func(ctx context.Context, id string) error {
		return b.store.SetPlace(ctx, id, b.repl.app.Workspace.CWD, b.wt.dir, rep.branch)
	})
	return rep.where, rep.taken
}

// inCopyFor says what the session has made, and that the folder of the user does not have it yet.
func (a *app) inCopyFor(ctx context.Context, wt taskWorktree, home string, open, commits int) string {
	var made []string
	if commits > 0 {
		made = append(made, fmt.Sprintf("%d %s", commits, textutil.Plural(commits, "commit", "commits")))
	}
	if open > 0 {
		files := fmt.Sprintf("%d changed %s", open, textutil.Plural(open, "file", "files"))
		if names, _, err := a.openNamesIn(ctx, wt); err == nil && len(names) > 0 {
			files += " (" + firstNames(names) + ")"
		}
		made = append(made, files)
	}
	return fmt.Sprintf("%s in a copy of %s, and not in the folder itself yet", strings.Join(made, " and "), home)
}

// home is the folder that the user has chosen for the session, as they read it.
func (b *bgSession) home() string {
	return ui.ShortenPath(termSafe(b.origin), b.repl.app.Workspace.UserHomeDir, 0)
}

func patchOfEach(patch []byte) map[string]string {
	out := map[string]string{}
	for _, section := range splitPatch(string(patch)) {
		file, _, _ := readFilePatch(section)
		out[file.path] = section
	}
	return out
}

// when is the time of day, with the day if that is not today.
func (t takenOver) when() string {
	if at := t.at.Local(); at.Format(time.DateOnly) != time.Now().Format(time.DateOnly) {
		return at.Format("Jan 2 15:04")
	}
	return t.at.Local().Format("15:04")
}

// says tells when something was applied, and what is to be had since. With names it says which
// files that was about.
func (t takenOver) says(names bool) string {
	switch {
	case len(t.had) == 0 && len(t.gone) > 0:
		return "applied at " + t.when() + ", and " + t.news()
	case names:
		return "applied at " + t.when() + ": " + firstNames(t.had) + "; " + t.news()
	}
	return "applied at " + t.when() + ", " + t.news()
}

// news is what is to be had since.
func (t takenOver) news() string {
	var parts []string
	if len(t.new) > 0 {
		parts = append(parts, "new since then: "+firstNames(t.new))
	}
	if len(t.gone) > 0 {
		parts = append(parts, "not all of it is in the folder now: "+firstNames(t.gone))
	}
	news := cmp.Or(strings.Join(parts, "; "), "nothing new since")
	if len(t.unseen) > 0 {
		news += " · kode does not look into " + firstNames(t.unseen)
	}
	return news
}

// firstNames are the first three of names, and how many more there are.
func firstNames(names []string) string {
	const most = 3
	out := ui.TermSafe(strings.Join(names[:min(len(names), most)], ", "))
	if more := len(names) - most; more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}
