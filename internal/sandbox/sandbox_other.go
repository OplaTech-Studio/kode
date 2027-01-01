//go:build !darwin && !linux

package sandbox

import (
	"context"
	"errors"
	"runtime"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// Detect reports that no OS sandbox backend is implemented for this GOOS.
func Detect(_ string) Status {
	return Status{
		Available: false,
		Backend:   "none",
		Detail:    "OS sandbox unsupported on " + runtime.GOOS,
	}
}

func ownUnixSockets() bool { return false }

// Wrap returns an error on unsupported operating systems so callers fall back to explicit approval.
func Wrap(_ context.Context, _ string, _ procgroup.Spec, _ Policy) (procgroup.Spec, error) {
	return procgroup.Spec{}, errors.New("OS sandbox unsupported on " + runtime.GOOS)
}

// RunHelper is unsupported outside Linux.
func RunHelper(_ []string) (int, error) {
	return 1, errors.New("__sandbox helper is only supported on linux")
}
