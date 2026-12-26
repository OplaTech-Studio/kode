//go:build !linux

package procgroup

import "os/exec"

// Without a child subreaper there is nothing to track: on macOS a command that
// leaves its process group is reparented to launchd, and the sandbox reaper
// (internal/sandbox) kills it from inside the command's sandbox instead.
func startTracked(cmd *exec.Cmd) error { return cmd.Start() }

func untrack(int) { /* there is no subreaper, so no command is tracked */ }

func reapOrphans() { /* launchd takes the orphans, the sandbox reaper kills them */ }
