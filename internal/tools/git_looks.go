package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// askAboutGit has a person or the second model decide about a git command that may print a
// file which deny_paths forbids, when git has a copy of one. It reports whether it does.
func (t *shellTool) askAboutGit(ctx context.Context, auth *agent.Authorizer, plan *agent.ShellPlan) (asks bool, err error) {
	if plan.Decision == agent.DecisionDeny {
		return false, nil
	}
	why, err := t.state.gitTells(ctx, auth, plan.GitLooks)
	if err != nil || why == "" {
		return false, err
	}
	if plan.Decision == agent.DecisionAsk && plan.Reason != "" {
		why = plan.Reason + "; " + why
	}
	plan.Decision, plan.Reason, plan.PersistPrefixes, plan.CanPersistPrefix = agent.DecisionAsk, why, nil, false
	return true, nil
}

// gitTells returns why one of looks may print a file that auth may not read, or "". An error
// is that of ctx.
func (s *sharedFSState) gitTells(ctx context.Context, auth *agent.Authorizer, looks []agent.GitLook) (string, error) {
	for _, look := range looks {
		dirs := look.Dirs
		if len(dirs) == 0 {
			dirs = []string{"."}
		}
		for _, dir := range dirs {
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(s.ws.WorktreeRoot, dir)
			}
			why := s.gitPrints(ctx, auth, look, dir)
			if ctx.Err() != nil || why != "" {
				return why, ctx.Err()
			}
		}
	}
	return "", nil
}

// historyWait bounds the look at what git has. A history of a hundred thousand commits takes
// longer, and is asked about.
const historyWait = 5 * time.Second

// gitPrints returns why the git command of look may print a file that auth may not read, where
// it runs in dir, or "".
func (s *sharedFSState) gitPrints(ctx context.Context, auth *agent.Authorizer, look agent.GitLook, dir string) string {
	name, err := s.gitFile(ctx, auth, look, dir)
	if err != nil {
		return "this may print what deny_paths forbids: " + err.Error()
	}
	if name == "" {
		return ""
	}
	if rel, ok := s.worktreeRel(name); ok {
		name = rel
	}
	return fmt.Sprintf("git has a copy of %s, which deny_paths forbids, and this may print it", name)
}

// gitFile returns the first such file that git names.
func (s *sharedFSState) gitFile(ctx context.Context, auth *agent.Authorizer, look agent.GitLook, dir string) (string, error) {
	if look.Stored == agent.GitAnywhere {
		return "", errors.New("kode cannot tell which files git has there by then")
	}
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.historyWait, historyWait))
	defer cancel()
	g, err := s.openGit(ctx, dir, look.Globals)
	if err != nil || g == nil || s.contained(auth) && g.isHidden(ctx) {
		return "", err
	}
	if !look.Silent && g.showsSubmodules(ctx) {
		return "", errors.New("its settings have git show what changed in submodules")
	}
	commits, sure, err := g.commits(ctx, look.Revs)
	if err != nil || sure && look.Silent {
		return "", err
	}
	if !sure && slices.Equal(look.Revs, []string{"stash@{0}"}) {
		return "", nil // there is none to show
	}
	if sure && look.Names != nil {
		if names, listed, err := g.lists(ctx, look.Names); err != nil || listed {
			return g.denied(auth, names), err
		}
	}
	names, err := g.has(ctx, look.Stored, commits)
	if err != nil {
		return "", err
	}
	return g.denied(auth, names), nil
}

// gitRepo is the repository around dir. top is the root of its files. One that has none may
// be a copy of the project's, and counts as if they were there.
type gitRepo struct {
	s        *sharedFSState
	globals  []string
	dir, top string
	gitDir   string
	bare     bool
	project  bool // it is a worktree of the project's repository
}

// denied returns the first of names that auth may not read. In another worktree of the
// project a rule that is relative counts from its root as well.
func (g *gitRepo) denied(auth *agent.Authorizer, names []string) string {
	name := auth.FirstDenied(g.top, names)
	if name == "" && g.project {
		name = auth.FirstDenied(g.s.ws.WorktreeRoot, names)
	}
	return name
}

// noRepo is what git says where there is none.
var noRepo = textutil.Lazily(`not a git repository|cannot change to`)

// openGit returns nil where there is no repository.
func (s *sharedFSState) openGit(ctx context.Context, dir string, globals []string) (*gitRepo, error) {
	g := &gitRepo{s: s, dir: dir, globals: globals}
	out, code, err := g.run(ctx, "rev-parse", "--absolute-git-dir")
	switch {
	case err != nil:
		return nil, err
	case code != 0 && noRepo.Get().MatchString(out):
		return nil, nil
	case code != 0:
		return nil, errors.New("git does not open the repository")
	}
	g.gitDir = strings.TrimSpace(out)
	top, code, err := g.run(ctx, "rev-parse", "--show-toplevel")
	if g.top = strings.TrimSpace(top); code != 0 {
		g.top, g.bare = s.ws.WorktreeRoot, true
	}
	if err == nil && g.top != s.ws.WorktreeRoot {
		common := []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}
		here, _, hereErr := g.run(ctx, common...)
		project, code, projectErr := (&gitRepo{s: s, dir: s.ws.WorktreeRoot}).run(ctx, common...)
		g.project, err = code == 0 && here == project, errors.Join(hereErr, projectErr)
	}
	return g, err
}

// run runs git in the sandbox. out is what it says of a failure when it fails.
func (g *gitRepo) run(ctx context.Context, args ...string) (out string, code int, err error) {
	res, err := g.s.runner(ctx, procgroup.Spec{
		Path: "git", Args: slices.Concat([]string{"-c", "core.fsmonitor=false", "--no-optional-locks", "-C", g.dir}, g.globals, args),
		Dir: g.s.ws.WorktreeRoot, Env: append(childEnv(g.s.cfg, g.s.ws), "LC_ALL=C"),
	}, g.s.sandboxPolicy(false))
	switch {
	case err != nil || ctx.Err() != nil:
		return "", 0, errors.New("git takes too long to list its files")
	case res.Truncated:
		return "", 0, errors.New("git has too many files to look through")
	case res.ExitCode != 0:
		return string(res.Stderr), res.ExitCode, nil
	}
	return string(res.Stdout), 0, nil
}

// must is run for what fails only in a repository that is broken.
func (g *gitRepo) must(ctx context.Context, args ...string) (string, error) {
	out, code, err := g.run(ctx, args...)
	if err == nil && code != 0 {
		err = errors.New("git cannot list its files")
	}
	return out, err
}

// isHidden reports whether the sandbox keeps from every command what git has stored, as it
// does for the members of a team with forbidden files. Git shows nothing then, here or there.
func (g *gitRepo) isHidden(ctx context.Context) bool {
	if len(g.s.ws.HiddenPaths) == 0 {
		return false
	}
	// Not its absolute path: git would look at the directory, which the sandbox of macOS forbids.
	objects, code, err := g.run(ctx, "rev-parse", "--git-path", "objects")
	if err != nil || code != 0 {
		return false
	}
	if objects = strings.TrimSpace(objects); !filepath.IsAbs(objects) {
		objects = filepath.Join(g.dir, objects)
	}
	there, err := os.Stat(objects)
	return err == nil && slices.ContainsFunc(g.s.ws.HiddenPaths, func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && os.SameFile(info, there)
	})
}

// showsSubmodules reports whether the settings of the user or the repository have git print
// the changes in the submodules of this one, which a list of its files does not name.
func (g *gitRepo) showsSubmodules(ctx context.Context) bool {
	if _, err := os.Lstat(filepath.Join(g.top, ".gitmodules")); err != nil {
		return false
	}
	how, _, err := g.run(ctx, "config", "--get", "diff.submodule")
	return err != nil || strings.TrimSpace(how) == "diff"
}

// names reports whether git finds something under the name rev.
func (g *gitRepo) names(ctx context.Context, rev string) (bool, error) {
	if strings.HasPrefix(rev, "-") {
		return false, nil
	}
	_, code, err := g.run(ctx, "rev-parse", "--verify", "-q", rev)
	return code == 0, err
}

// commits returns those of revs that are commits, or the sides of a range of them. sure says
// that all are, or else files that are there. The content of a file and a directory have a
// number of their own in git, which does not say what they are.
func (g *gitRepo) commits(ctx context.Context, revs []string) (found []string, sure bool, err error) {
	sure = true
	for _, rev := range revs {
		if in, _, ok := strings.Cut(rev, ":"); ok && !strings.Contains(in, "{") {
			if rev = in; rev == "" { // in the index, by its path
				continue
			}
		}
		for _, side := range sidesOf(rev) {
			if is, err := g.names(ctx, side+"^{commit}"); err != nil {
				return nil, false, err
			} else if is {
				found = append(found, side)
				continue
			}
			known, err := g.names(ctx, side)
			if known && err == nil {
				err = fmt.Errorf("%s is a file or directory by its number, and kode cannot tell which", side)
			}
			if err != nil {
				return nil, false, err
			}
			_, missing := os.Lstat(filepath.Join(g.dir, side))
			sure = sure && missing == nil
		}
	}
	return found, sure, nil
}

// sidesOf are the commits that a range such as main..HEAD, ^main or HEAD^! names.
func sidesOf(rev string) []string {
	rev = strings.TrimPrefix(rev, "^")
	for _, all := range []string{"^!", "^@", "^-"} {
		rev = strings.TrimSuffix(rev, all)
	}
	if strings.Contains(rev, "{") {
		return []string{rev}
	}
	sides := strings.SplitN(strings.Replace(rev, "...", "..", 1), "..", 2)
	for i := range sides {
		if sides[i] == "" {
			sides[i] = "HEAD"
		}
	}
	return sides
}

// lists returns the files that git names when it is run with args. listed is false when it
// fails.
func (g *gitRepo) lists(ctx context.Context, args []string) (names []string, listed bool, err error) {
	out, code, err := g.run(ctx, args...)
	greps := args[0] == "grep"
	if err != nil || code != 0 && (!greps || code != 1) { // 1 is that it found nothing
		return nil, false, err
	}
	if code != 0 {
		return nil, true, nil
	}
	for name := range strings.SplitSeq(out, "\x00") {
		name = strings.TrimLeft(name, "\n")
		names = append(names, name)
		for i, r := range name { // HEAD:a.txt, and there may be a colon in either
			if greps && r == ':' {
				names = append(names, name[i+1:])
			}
		}
	}
	return names, true, nil
}

// gitCopies keeps the names of all files that a repository has or had, as long as its
// commits stay what they are.
type gitCopies struct {
	mu    sync.Mutex
	known map[string]gitNames
}

type gitNames struct {
	tips  string
	names []string
}

// has returns the names of the files that git has, as stored says, and in commits.
func (g *gitRepo) has(ctx context.Context, stored agent.GitStore, commits []string) (names []string, err error) {
	lists := [][]string{}
	if !g.bare {
		lists = append(lists, []string{"ls-files", "-z", "--full-name", ":/"})
		if stored == agent.GitAdded {
			lists = append(lists, []string{"ls-files", "-z", "--full-name", "--others", "--exclude-standard", ":/"})
		}
	}
	born, err := g.names(ctx, "HEAD")
	switch {
	case err != nil:
		return nil, err
	case stored > agent.GitNow:
		if names, err = g.history(ctx, born, commits); err != nil {
			return nil, err
		}
	case born:
		lists = append(lists, []string{"ls-tree", "-r", "-z", "--name-only", "--full-tree", "HEAD"})
	}
	names = slices.Clone(names)
	for _, args := range lists {
		out, err := g.must(ctx, args...)
		if err != nil {
			return nil, err
		}
		names = append(names, strings.Split(out, "\x00")...)
	}
	return names, nil
}

// history returns the names of all files and directories in the commits that git can still
// reach, and in others that a command names. born says that HEAD is one of them.
func (g *gitRepo) history(ctx context.Context, born bool, others []string) ([]string, error) {
	from := slices.Concat([]string{"--ignore-missing", "--all", "--reflog"}, g.heads(), others)
	if born {
		from = append(from, "HEAD")
	}
	tips, err := g.must(ctx, append([]string{"rev-list", "--no-walk"}, from...)...)
	if err != nil {
		return nil, err
	}
	copies := &g.s.gitCopies
	copies.mu.Lock()
	defer copies.mu.Unlock()
	if known, ok := copies.known[g.top]; ok && known.tips == tips {
		return known.names, nil
	}
	objects, err := g.must(ctx, append([]string{"rev-list", "--objects"}, from...)...)
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.Lines(objects) {
		if _, name, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " "); ok && name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if copies.known == nil {
		copies.known = map[string]gitNames{}
	}
	copies.known[g.top] = gitNames{tips, names}
	return names, nil
}

// objectName is a commit as FETCH_HEAD and its like name it.
var objectName = textutil.Lazily(`(?m)^[0-9a-f]{40,64}\b`)

// heads are the commits that git keeps beside its branches, such as what was fetched last.
func (g *gitRepo) heads() (commits []string) {
	files, _ := filepath.Glob(filepath.Join(g.gitDir, "*_HEAD"))
	for _, f := range files {
		if raw, err := config.ReadRegularFileMax(f, 1<<20); err == nil {
			commits = append(commits, objectName.Get().FindAllString(string(raw), -1)...)
		}
	}
	return commits
}
