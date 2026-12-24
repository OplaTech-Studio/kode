package procgroup

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func inspect(pid int) (ProcessInfo, error) {
	dir := fmt.Sprintf("/proc/%d/", pid)
	stat, err := os.ReadFile(dir + "stat")
	if err != nil {
		return ProcessInfo{}, err
	}
	status, err := os.ReadFile(dir + "status")
	if err != nil {
		return ProcessInfo{}, err
	}
	info := ProcessInfo{PID: pid, UID: -1, EUID: -1}
	// The program's name, in parentheses, may hold anything.
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	if len(fields) < 20 {
		return ProcessInfo{}, errors.New("cannot read its state")
	}
	if _, err := fmt.Sscan(fields[1], &info.PPID); err != nil {
		return ProcessInfo{}, err
	}
	info.Started = fields[19]
	for line := range strings.Lines(string(status)) {
		if ids, ok := strings.CutPrefix(line, "Uid:"); ok {
			if _, err := fmt.Sscan(ids, &info.UID, &info.EUID); err != nil {
				return ProcessInfo{}, err
			}
		}
	}
	// Refused for a process of another user.
	info.Executable, _ = os.Readlink(dir + "exe")
	if cmdline, err := os.ReadFile(dir + "cmdline"); err == nil && len(cmdline) > 0 {
		info.Args = strings.Split(strings.TrimSuffix(string(cmdline), "\x00"), "\x00")
	}
	return info, nil
}

// peerPID returns the process at the other end of a connected Unix socket.
func peerPID(fd int) (int, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, err
	}
	return int(cred.Pid), nil
}
