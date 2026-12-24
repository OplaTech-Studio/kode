package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/teamwork"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// scratchDir is where the challenger of a teamwork run may write.
	scratchDir = "kode-scratch"
	// checksPlace is the worktree in which the checks run.
	checksPlace = "checks"
	// checksName is what the user sees at work then.
	checksName = "teamwork-checks"
	// checkTimeout ends one that hangs.
	checkTimeout = 20 * time.Minute
	// maxGateDiffBytes is how much of a diff a reviewer gets.
	maxGateDiffBytes = 256 << 10
)

// teamworkFiles is the teamwork.Workspace of a run.
type teamworkFiles struct {
	app     *app
	tree    *teamTree
	crew    *teamworkCrew
	allowed sync.Map // checks that the user has allowed, by command
	asked   sync.Map // places whose agent was told that all it made is ignored
}

// Location implements teamwork.Workspace.
func (w *teamworkFiles) Location() string {
	dir := w.tree.ResultDir()
	return fmt.Sprintf("worktree %s (/worktrees shows it and applies it to your checkout), in %s", filepath.Base(dir), dir)
}

// Snapshot implements teamwork.Workspace.
func (w *teamworkFiles) Snapshot(context.Context) (string, error) { return w.tree.ResultTree(), nil }

// Diff implements teamwork.Workspace.
func (w *teamworkFiles) Diff(ctx context.Context, since string) (teamwork.Diff, error) {
	changes, err := w.tree.changed(ctx, since, w.tree.ResultTree())
	if err != nil || len(changes) == 0 {
		return teamwork.Diff{}, err
	}
	text, err := w.tree.diffText(ctx, since)
	return teamwork.Diff{Files: pathsOf(changes), Text: textutil.Cut(text, maxGateDiffBytes, "\n[the diff is longer; read the files]")}, err
}

// Open implements teamwork.Workspace.
func (w *teamworkFiles) Open(ctx context.Context, name string) (teamwork.Place, error) {
	name = agentLabel(name)
	_, err := w.tree.Fresh(ctx, name)
	return teamwork.Place{Name: name}, err
}

// Scratch implements teamwork.Workspace.
func (w *teamworkFiles) Scratch(ctx context.Context, name string) (teamwork.Place, error) {
	place, err := w.Open(ctx, name)
	place.ScratchDir = scratchDir
	return place, err
}

// Submit implements teamwork.Workspace.
func (w *teamworkFiles) Submit(ctx context.Context, place teamwork.Place, access teamwork.Access) (files []string, refused string, err error) {
	ignored, err := w.tree.Ignored(ctx, place.Name)
	if err != nil || ignored != "" {
		return nil, "git ignores files that you wrote, so they cannot be handed in: " + ui.TermSafe(ignored) + ". Put what belongs to the result where git does not ignore it, and remove the others", err
	}
	files, err = w.tree.Submit(ctx, place.Name, func(file string) string { return refusedBy(access, file) })
	if conflict, ok := errors.AsType[mergeConflict](err); ok {
		return nil, conflict.Error(), nil
	}
	if foreign, ok := errors.AsType[notHandedIn](err); ok {
		// The history may be hidden from the agent, so it is kode that goes back.
		err := w.tree.PutBack(ctx, place.Name, func(file string) bool { return refusedBy(access, file) != "" })
		return nil, ui.TermSafe(strings.Join(foreign, "; ")) + ". That is as it was before you began now. Look whether your work holds without it", err
	}
	if err != nil || len(files) > 0 {
		return files, "", err
	}
	// Nothing at all: a command may have made what git ignores. A task that has
	// nothing to hand in says so by answering again.
	if _, told := w.asked.LoadOrStore(place.Name, true); told {
		return nil, "", nil
	}
	below, err := w.tree.IgnoredBelow(ctx, place.Name, access.Owned)
	if err != nil || below == "" {
		return nil, "", err
	}
	return nil, "you hand in nothing, and git ignores what is in your paths: " + ui.ClipOneLine(below, 300) + ". Put what belongs to the result where git does not ignore it, or answer again if nothing of it does", nil
}

// MayRun implements teamwork.Workspace.
func (w *teamworkFiles) MayRun(check teamwork.Check) error {
	if check.Approved {
		return nil
	}
	if plan := w.asker(check, w.tree.ResultDir()).Authorizer.EvaluateShell(check.Command); plan.Decision == agent.DecisionDeny {
		return errors.New(plan.Reason)
	}
	return nil
}

// asker is on whose behalf the user is asked about a command that they have not
// seen.
func (w *teamworkFiles) asker(check teamwork.Check, dir string) *tools.AgentContext {
	auth := w.app.Authorizer.NarrowChild(false, nil).WithBounds(agent.Bounds{Forbidden: check.Forbidden, NoNetwork: !check.Network, Mode: w.crew.mode})
	return &tools.AgentContext{Name: checksName, IsSubagent: true, Authorizer: auth.WithWorktreeRoot(dir)}
}

// Run implements teamwork.Workspace. The command runs in a place of its own, so
// what it leaves behind reaches nobody.
func (w *teamworkFiles) Run(ctx context.Context, check teamwork.Check) (exitCode int, output string, err error) {
	dir, err := w.tree.Fresh(ctx, checksPlace)
	if err != nil {
		return 0, "", err
	}
	wt, err := w.tree.worktree(dir)
	if err != nil {
		return 0, "", err
	}
	// The code of the agents runs here too. Only what the user has a command use
	// is there for it.
	agreed := ""
	if check.Approved {
		agreed = check.Command
	}
	hidden, err := w.app.hiddenPaths(ctx, wt, slices.Concat(check.Forbidden, w.app.Authorizer.DeniedPaths()), agreed)
	if err != nil {
		return 0, "", err
	}
	ws := w.app.Workspace
	ws.HiddenPaths = hidden
	ws.WorktreeRoot, ws.CWD, ws.GitWritePaths = dir, dir, nil // it may change nothing else
	c := tools.CheckCommand{Command: check.Command, Workspace: ws, Network: check.Network, Timeout: checkTimeout}
	if _, asked := w.allowed.Load(check.Command); !check.Approved && !asked {
		c.Asker = w.asker(check, dir)
	}
	ctx, _, leave := w.crew.enter(ctx, checksName)
	defer leave()
	if exitCode, output, err = w.app.Tools.RunCheck(ctx, c); err == nil {
		w.allowed.Store(check.Command, true) // not to ask again after a repair
	}
	if exitCode != 0 && len(hidden) > 0 {
		output += "\n[forbidden files and the history of git are hidden from this command]"
	}
	return exitCode, output, err
}

// Close implements teamwork.Workspace.
func (w *teamworkFiles) Close(ctx context.Context, place teamwork.Place) error {
	return w.tree.Discard(ctx, place.Name)
}
