package sandbox

import (
	"fmt"
	"math"
	"runtime"
	"syscall"
	"unsafe"
)

// Landlock watches TCP, and on newer kernels UDP and unix sockets. Without more, a
// command that has no network could send UDP packets, use Multipath TCP, or talk to
// what listens at a unix socket on this machine: ssh-agent, D-Bus, Docker, which
// makes whoever reaches it root. So a seccomp filter lets such a command open only
// the sockets that Landlock watches, as Seatbelt does on macOS. It cannot read the
// name of a unix socket, so below landlockUnixABI it closes them all, but for a
// debug session, whose adapter talks to kode through one.

// landlockUnixABI is from when Landlock keeps a command from the unix sockets of
// others, and leaves it those of its own.
const landlockUnixABI = 9

const (
	// Where struct seccomp_data has them; of an argument the lower half.
	dataNr, dataArch                   = 0, 4
	dataDomain, dataType, dataProtocol = 16, 24, 32

	socketTypeMask  = 0xf        // without SOCK_CLOEXEC and SOCK_NONBLOCK
	x32Syscall      = 0x40000000 // set in the numbers of the x32 ABI of amd64
	sysIOURingSetup = 425        // opens and connects sockets without their syscalls

	prSetSeccomp      = 22
	seccompModeFilter = 2
	seccompAllow      = 0x7fff0000
	seccompRefuse     = 0x00050000 | uint32(syscall.EACCES)
)

// auditArch names the architecture of a syscall as the kernel does.
var auditArch = map[string]uint32{"amd64": 0xc000003e, "arm64": 0xc00000b7}

// foreignSocketCalls are socketcall, socket and io_uring_setup in the 32-bit ABIs
// of x86 and ARM, whose arguments are not where the filter looks.
var foreignSocketCalls = []uint32{102, 281, 359, sysIOURingSetup}

// fieldIs is a condition on one field of a syscall.
type fieldIs struct {
	at, mask, value uint32
	not             bool
}

func is(at, value uint32) fieldIs { return fieldIs{at: at, mask: math.MaxUint32, value: value} }

// rule gives verdict when all conditions hold, else it goes on with what follows.
func rule(verdict uint32, when ...fieldIs) []syscall.SockFilter {
	const perCondition = 3
	var code []syscall.SockFilter
	for i, c := range when {
		past := uint8((len(when)-i-1)*perCondition + 1)
		jump := syscall.SockFilter{Code: syscall.BPF_JMP | syscall.BPF_JEQ | syscall.BPF_K, K: c.value, Jf: past}
		if c.not {
			jump.Jt, jump.Jf = past, 0
		}
		code = append(code,
			syscall.SockFilter{Code: syscall.BPF_LD | syscall.BPF_W | syscall.BPF_ABS, K: c.at},
			syscall.SockFilter{Code: syscall.BPF_ALU | syscall.BPF_AND | syscall.BPF_K, K: c.mask},
			jump)
	}
	return append(code, syscall.SockFilter{Code: syscall.BPF_RET | syscall.BPF_K, K: verdict})
}

// socketFilter is the filter for a command without network. One with a loopback of its
// own may use UDP there too.
func socketFilter(arch uint32, unixSockets, ownLoopback bool) []syscall.SockFilter {
	var code []syscall.SockFilter
	add := func(verdict uint32, when ...fieldIs) { code = append(code, rule(verdict, when...)...) }

	foreign := fieldIs{at: dataArch, mask: math.MaxUint32, value: arch, not: true}
	for _, nr := range foreignSocketCalls {
		add(seccompRefuse, foreign, is(dataNr, nr))
	}
	add(seccompAllow, foreign)
	add(seccompRefuse, fieldIs{at: dataNr, mask: x32Syscall, value: x32Syscall})
	add(seccompRefuse, is(dataNr, sysIOURingSetup))
	add(seccompAllow, fieldIs{at: dataNr, mask: math.MaxUint32, value: syscall.SYS_SOCKET, not: true})

	stream := fieldIs{at: dataType, mask: socketTypeMask, value: syscall.SOCK_STREAM}
	add(seccompAllow, is(dataDomain, syscall.AF_NETLINK)) // the addresses of this machine
	for _, domain := range []uint32{syscall.AF_INET, syscall.AF_INET6} {
		if ownLoopback {
			add(seccompAllow, is(dataDomain, domain))
			continue
		}
		for _, protocol := range []uint32{0, syscall.IPPROTO_TCP} {
			add(seccompAllow, is(dataDomain, domain), stream, is(dataProtocol, protocol))
		}
	}
	if unixSockets {
		add(seccompAllow, is(dataDomain, syscall.AF_UNIX))
	}
	add(seccompRefuse)
	return code
}

// closeSockets installs the filter in this thread, for the program it becomes.
// Landlock has set no_new_privs before, which the kernel asks for.
func closeSockets(policy Policy, landlockABI int) error {
	if policy.AllowNetwork {
		return nil
	}
	arch, ok := auditArch[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("no socket filter for %s", runtime.GOARCH)
	}
	code := socketFilter(arch, landlockABI >= landlockUnixABI || len(policy.LocalUnixSockets) > 0, policy.PrivateLoopback)
	prog := syscall.SockFprog{Len: uint16(len(code)), Filter: &code[0]}
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetSeccomp, seccompModeFilter, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(code)
	if errno != 0 {
		return fmt.Errorf("install the socket filter: %w", errno)
	}
	return nil
}
