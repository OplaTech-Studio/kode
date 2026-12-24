package procgroup

import (
	"fmt"
	"os"
)

// ProcessInfo describes a running process of this host.
type ProcessInfo struct {
	PID        int
	PPID       int
	UID, EUID  int
	Executable string   // empty when this user may not see it
	Args       []string // likewise
	// Started tells the process apart from a later one with the same PID.
	Started string
}

// Inspect looks up a running process.
func Inspect(pid int) (ProcessInfo, error) {
	if pid <= 0 {
		return ProcessInfo{}, fmt.Errorf("%d is not a process id", pid)
	}
	info, err := inspect(pid)
	if err != nil {
		return ProcessInfo{}, fmt.Errorf("no process %d: %w", pid, err)
	}
	return info, nil
}

// IsSelfOrAncestor reports whether pid is this process or one it was started
// from, such as its shell or terminal.
func IsSelfOrAncestor(pid int) bool {
	// The bound only matters if the table changes while it is walked.
	for cur, depth := os.Getpid(), 0; cur > 0 && depth < 64; depth++ {
		if cur == pid {
			return true
		}
		info, err := Inspect(cur)
		if err != nil {
			return false
		}
		cur = info.PPID
	}
	return false
}
