//go:build integration

package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/teamwork"
)

// A specification whose commands cannot start in a worktree would fail each of
// its requirements after all the work is done.
func TestACommandThatWorktreesDoNotHaveIsNamed(t *testing.T) {
	t.Parallel()
	r := newChangesRig(t)
	put(t, r.repo, ".gitignore", ".venv/\n", 0o644)
	put(t, r.repo, ".venv/bin/python", "#!/bin/sh\n", 0o755)
	put(t, r.repo, "bin/check", "#!/bin/sh\n", 0o755)
	tw := newTeamworkUI(t.Context(), r.app, func(string) bool { return false })
	full := filepath.Join(r.repo, ".venv", "bin", "python")
	for command, bad := range map[string]bool{
		".venv/bin/python -m pytest a": true, "PYTHONPATH=. ./.venv/bin/python -m pytest": true,
		"bin/check": false, "go test ./...": false, full + " -m pytest": false, "": false, "A=1": false,
	} {
		err := tw.notInWorktrees(teamwork.Spec{Requirements: []teamwork.Requirement{{ID: "R1", Command: command}}})
		if problems, ok := errors.AsType[teamwork.Problems](err); ok != bad || bad && !strings.Contains(problems.Error(), full) {
			t.Errorf("%q: %v", command, err)
		}
	}
}
