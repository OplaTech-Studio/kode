//go:build darwin

package procgroup

import (
	"os/exec"

	"golang.org/x/sys/unix"
)

// Without a child subreaper there is nothing to track: on macOS a command that
// leaves its process group is reparented to launchd, and the sandbox reaper
// (internal/sandbox) kills it from inside the command's sandbox instead.
func startTracked(cmd *exec.Cmd) error { return cmd.Start() }

func untrack(int) { /* there is no subreaper, so no command is tracked */ }

func reapOrphans() { /* launchd takes the orphans, the sandbox reaper kills them */ }

// maxSessionRounds bounds the sweeps for one that starts new processes all the time.
const maxSessionRounds = 50

// reapSession kills what is left of the session that sid led. A shell in a terminal gives
// each of its jobs a process group, so that the group of the shell does not have them.
func reapSession(sid int) {
	for range maxSessionRounds {
		procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
		if err != nil {
			return
		}
		found := false
		for _, p := range procs {
			pid := int(p.Proc.P_pid)
			if got, err := unix.Getsid(pid); err == nil && got == sid && pid != sid && pid > 1 && p.Proc.P_stat != zombie {
				found = true
				_ = unix.Kill(pid, unix.SIGKILL)
			}
		}
		if !found {
			return
		}
	}
}

const zombie = 5 // SZOMB of sys/proc.h
