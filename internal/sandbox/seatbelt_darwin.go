//go:build darwin

package sandbox

import (
	"context"
	"errors"
	"os"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

const darwinSandboxExec = "/usr/bin/sandbox-exec"

// Detect reports Seatbelt sandbox availability on macOS.
func Detect(_ string) Status {
	info, err := os.Stat(darwinSandboxExec)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return Status{
			Available: false,
			Backend:   "seatbelt",
			Detail:    darwinSandboxExec + " not available",
		}
	}
	return Status{
		Available: true,
		Backend:   "seatbelt",
		Detail:    darwinSandboxExec,
		Listens:   func(context.Context) bool { return ownUnixSockets() },
		Coverage: "commands write only in this project and its temporary folder, and not into the hooks and config of git; " +
			"they cannot read your keys and sign-ins, open apps or look into other programs, and have no network unless they need it (seatbelt)",
	}
}

// ownUnixSockets reports whether a command without network may use unix sockets in the
// temporary directory of the project.
func ownUnixSockets() bool { return true }

// Wrap wraps spec using macOS Seatbelt (/usr/bin/sandbox-exec).
func Wrap(_ context.Context, _ string, spec procgroup.Spec, policy Policy) (procgroup.Spec, error) {
	st := Detect("")
	if !st.Available {
		return procgroup.Spec{}, errors.New(st.Detail)
	}
	return WrapForSeatbelt(darwinSandboxExec, spec, policy)
}

// RunHelper is unused on macOS because Seatbelt uses /usr/bin/sandbox-exec directly.
func RunHelper(_ []string) (int, error) {
	return 1, errors.New("__sandbox helper is only supported on linux")
}
