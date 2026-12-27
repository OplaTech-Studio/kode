package procgroup

import (
	"os"
	"syscall"
)

const (
	capNetAdmin = 12
	capSysAdmin = 21
)

// childAttr is how a child of spec is started, always in a session of its own.
func childAttr(spec Spec) *syscall.SysProcAttr {
	attr := &syscall.SysProcAttr{Setsid: true}
	if !spec.OwnMounts {
		return attr
	}
	caps := []uintptr{capSysAdmin}
	attr.Cloneflags = syscall.CLONE_NEWNS
	if spec.OwnNetwork {
		attr.Cloneflags |= syscall.CLONE_NEWNET
		caps = append(caps, capNetAdmin)
	}
	if uid, gid := os.Getuid(), os.Getgid(); uid != 0 {
		attr.Cloneflags |= syscall.CLONE_NEWUSER
		attr.UidMappings = []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}}
		attr.GidMappings = []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}}
		attr.AmbientCaps = caps // any other user than root loses it with the exec
	}
	return attr
}
