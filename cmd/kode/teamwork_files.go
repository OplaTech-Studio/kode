package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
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
	if w.tree.Dir(name) == "" {
		_, err := w.tree.Fresh(ctx, name)
		return teamwork.Place{Name: name}, err
	}
	_, err := w.tree.Place(ctx, name)
	conflict, _ := errors.AsType[mergeConflict](err)
	if err != nil && conflict == nil {
		return teamwork.Place{}, err
	}
	files, err := w.tree.Unsubmitted(ctx, name)
	return teamwork.Place{Name: name, Kept: ui.TermSafe(strings.Join(append(files, conflict...), "\n"))}, err
}

// Scratch implements teamwork.Workspace.
func (w *teamworkFiles) Scratch(ctx context.Context, name string) (teamwork.Place, error) {
	place, err := w.Open(ctx, name)
	if err == nil && place.Kept != "" { // it was cut off: what it judges is the result, whatever it did to that
		err = w.tree.PutBack(ctx, place.Name, func(file string) bool { return !pathguard.LexicallyWithin(scratchDir, file) })
	}
	return teamwork.Place{Name: place.Name, ScratchDir: scratchDir}, err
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

// Run implements teamwork.Workspace.
func (w *teamworkFiles) Run(ctx context.Context, check teamwork.Check) (exitCode int, output string, err error) {
	c := treeCheck{command: check.Command, network: check.Network, forbidden: check.Forbidden}
	if check.Approved {
		c.agreed = check.Command
	} else if _, asked := w.allowed.Load(check.Command); !asked {
		c.asker = func(dir string) *tools.AgentContext { return w.asker(check, dir) }
	}
	ctx, _, leave := w.crew.enter(ctx, checksName)
	defer leave()
	if exitCode, output, err = w.tree.check(ctx, c); err == nil {
		w.allowed.Store(check.Command, true) // not to ask again after a repair
	}
	return exitCode, output, err
}

// Close implements teamwork.Workspace.
func (w *teamworkFiles) Close(ctx context.Context, place teamwork.Place) error {
	return w.tree.Discard(ctx, place.Name)
}
