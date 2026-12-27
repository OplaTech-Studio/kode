//go:build !linux

package procgroup

import "syscall"

// childAttr is how a child is started, always in a session of its own.
func childAttr(Spec) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
