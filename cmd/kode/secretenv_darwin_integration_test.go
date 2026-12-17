//go:build integration && darwin

package main

import "golang.org/x/sys/unix"

// execTimeEnvironment returns pid's argv and environment as the kernel holds
// them from its exec, the way ps eww reads them.
func execTimeEnvironment(pid int) ([]byte, error) {
	return unix.SysctlRaw("kern.procargs2", pid)
}

func parentPID(pid int) (int, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	return int(kp.Eproc.Ppid), nil
}
