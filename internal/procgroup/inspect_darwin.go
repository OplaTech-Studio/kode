package procgroup

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/unix"
)

func inspect(pid int) (ProcessInfo, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return ProcessInfo{}, err
	}
	started := kp.Proc.P_starttime
	info := ProcessInfo{
		PID: pid, PPID: int(kp.Eproc.Ppid),
		UID: int(kp.Eproc.Pcred.P_ruid), EUID: int(kp.Eproc.Ucred.Uid),
		Started: fmt.Sprintf("%d.%06d", started.Sec, started.Usec),
	}
	// Refused for a process of another user.
	if raw, err := unix.SysctlRaw("kern.procargs2", pid); err == nil {
		info.Executable, info.Args = parseProcArgs(raw)
	}
	return info, nil
}

// parseProcArgs reads the program path and arguments from kern.procargs2: the
// argument count, the path, padding, the arguments and then the environment,
// which is left alone because it holds secrets.
func parseProcArgs(raw []byte) (executable string, args []string) {
	if len(raw) < 4 {
		return "", nil
	}
	count := binary.NativeEndian.Uint32(raw)
	path, rest, _ := bytes.Cut(raw[4:], []byte{0})
	rest = bytes.TrimLeft(rest, "\x00")
	for range count {
		arg, next, ended := bytes.Cut(rest, []byte{0})
		if !ended {
			break
		}
		args, rest = append(args, string(arg)), next
	}
	return string(path), args
}

// peerPID returns the process at the other end of a connected Unix socket.
func peerPID(fd int) (int, error) {
	return unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
}
