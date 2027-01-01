package procgroup

import (
	"fmt"
	"os"
	"syscall"
	"time"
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

// endPatience is how long EndGroup gives a program to end by itself.
const endPatience = 3 * time.Second

// EndGroup ends what an earlier kode has started as a group of its own and left behind. started
// is ProcessInfo.Started from then: another process may have the number by now.
func EndGroup(pid int, started string) {
	runs := func() bool {
		info, err := Inspect(pid)
		return err == nil && info.Started == started
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if !runs() || killGroup(pid, sig) != nil {
			return
		}
		for end := time.Now().Add(endPatience); runs() && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
	}
}
