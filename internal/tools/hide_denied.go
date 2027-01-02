package tools

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// deniedFiles keeps what Authorizer.DeniedPlaces found for the hooks of the project, which
// may run after every edit. A command of the model gets a list of its own each time: the one
// before it may have made or moved such a file, and a list of before would show it.
type deniedFiles struct {
	mu     sync.Mutex
	places []string
	err    error
	until  time.Time
}

// lookingShare is one part in how much of the time may go into looking for the
// denied files: a workspace that takes a second to walk is walked twice a minute.
const lookingShare = 30

func (d *deniedFiles) find(ctx context.Context, auth *agent.Authorizer) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	start := time.Now()
	if start.Before(d.until) {
		return d.places, d.err
	}
	places, err := auth.DeniedPlaces(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	end := time.Now()
	d.places, d.err, d.until = places, err, end.Add(lookingShare*end.Sub(start))
	return places, err
}

// projectHookPolicy is the sandbox of the hooks of a repository: that of the model's
// commands, without what deny_paths forbids as far as it can be found. The user has
// trusted the hooks, but not seen what they read. Git's own files stay, for a hook
// that asks git.
func (s *sharedFSState) projectHookPolicy(ctx context.Context) *sandbox.Policy {
	hidden, _ := s.denied.find(ctx, s.defaultAuth)
	p := s.sandboxPolicy(false)
	p.DenyReadPaths = append(p.DenyReadPaths, slices.DeleteFunc(slices.Clone(hidden), inGitDir)...)
	return p
}

// hideDenied returns what the sandbox has to hide from the command of plan. asks
// is set when kode cannot tell that and a person has to decide.
func (t *shellTool) hideDenied(ctx context.Context, ac AgentContext, plan *agent.ShellPlan) (hidden []string, asks bool, err error) {
	if !plan.HideDenied || !t.state.contained(ac.Authorizer) {
		return nil, false, nil
	}
	places, err := ac.Authorizer.DeniedPlaces(ctx)
	switch {
	case ctx.Err() != nil:
		return nil, false, ctx.Err()
	case !plan.Unseen:
		// The rules let it run as it is. Git would not work without its own files.
		if plan.GitAlone {
			places = slices.DeleteFunc(slices.Clone(places), inGitDir)
		}
		return places, false, nil
	case err == nil && len(places) > 0:
		var stored []string
		stored, err = t.state.storedByGit(ctx, places)
		places = slices.Concat(places, stored)
	}
	if err != nil {
		plan.Decision, plan.Reason = agent.DecisionAsk, "may read what deny_paths forbids: "+err.Error()
		return places, true, ctx.Err()
	}
	return places, false, nil
}

// hiddenFromCheck is what the sandbox has to hide from a command that kode runs by itself
// and that nobody has read, or an error when it may not run.
func (t *shellTool) hiddenFromCheck(ctx context.Context, command string) ([]string, error) {
	auth := t.state.defaultAuth
	plan := auth.EvaluateShell(command)
	plan.HideDenied = true
	hidden, asks, err := t.hideDenied(ctx, AgentContext{Authorizer: auth}, &plan)
	if err == nil && !asks {
		asks, err = t.askAboutGit(ctx, auth, &plan)
	}
	if err == nil && (asks || plan.Decision == agent.DecisionDeny) {
		err = errors.New("the check may not run: " + plan.Reason)
	}
	return hidden, err
}

func inGitDir(p string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(p), "/"), ".git")
}

// storedByGit returns where the repository keeps the content of its files when it
// has one of places, so that nothing gets it from there.
//
// ponytail: a file that only an older commit has is not looked for, which would
// mean to walk the whole history before a command. Hide the objects of every
// repository once that matters more than a build that asks git for its version.
func (s *sharedFSState) storedByGit(ctx context.Context, places []string) ([]string, error) {
	args := []string{"-c", "core.fsmonitor=false", "ls-files", "-z", "--"}
	for _, p := range places {
		if rel, ok := pathguard.LexicalRel(s.ws.WorktreeRoot, p); ok && !inGitDir(p) {
			args = append(args, ":(top,literal)"+filepath.ToSlash(rel))
		}
	}
	if args[len(args)-1] == "--" {
		return nil, nil
	}
	git := func(args ...string) (string, error) {
		res, err := s.runner(ctx, procgroup.Spec{Path: "git", Args: args, Dir: s.ws.WorktreeRoot, Env: childEnv(s.cfg, s.ws)}, s.sandboxPolicy(false))
		if err != nil {
			return "", err
		}
		if res.ExitCode != 0 {
			return "", nil // no repository
		}
		return strings.TrimSpace(string(res.Stdout)), nil
	}
	if tracked, err := git(args...); err != nil || tracked == "" {
		return nil, err
	}
	common, err := git("rev-parse", "--path-format=absolute", "--git-common-dir")
	if err == nil && !filepath.IsAbs(common) {
		err = errors.New("git has a copy of a forbidden file, and kode cannot find where")
	}
	if err != nil {
		return nil, err
	}
	return []string{filepath.Join(common, "objects"), filepath.Join(common, "modules")}, nil
}

// refusals are the words for it of C, of Java, of .NET and of what hides the reason.
const refusals = `permission denied|\bEACCES\b|AccessDeniedException|access to the path [^\n]* is denied|check your permissions`

// refusedAccess matches what programs print when the sandbox keeps a file from
// them.
var refusedAccess = regexp.MustCompile(`(?i)operation not permitted|\bEPERM\b|` + refusals)

const maxNamedHidden = 5

// explainHidden tells the model which files a command did not get for deny_paths,
// when it names one of them.
func (s *sharedFSState) explainHidden(out CallOutput, hidden []string) CallOutput {
	tail := textutil.TailUTF8(out.Content, offlineTail)
	if len(hidden) == 0 || !refusedAccess.MatchString(tail) {
		return out
	}
	var names []string
	for _, p := range hidden {
		if !strings.Contains(tail, filepath.Base(p)) {
			continue
		}
		if rel, ok := s.fileName(p); ok {
			p = rel
		}
		if names = append(names, p); len(names) == maxNamedHidden {
			break
		}
	}
	if len(names) > 0 {
		out.Content += "\n[The user's deny_paths hide this from your commands: " + strings.Join(names, ", ") + ". If the command needs it, do without and say so in your answer.]"
	}
	return out
}
