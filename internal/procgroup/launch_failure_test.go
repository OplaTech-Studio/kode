package procgroup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestRunAndStartRefuseCancelledContextBeforeLaunch(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res, err := procgroup.Run(ctx, procgroup.Spec{Path: os.Args[0]}); !errors.Is(err, context.Canceled) || res.ExitCode != 0 {
		t.Errorf("Run(canceled) = %+v, %v; want context.Canceled", res, err)
	}
	if code, err := procgroup.RunAttached(ctx, procgroup.Spec{Path: os.Args[0]}, nil, nil, nil); !errors.Is(err, context.Canceled) || code != 0 {
		t.Errorf("RunAttached(canceled) = %d, %v; want context.Canceled", code, err)
	}
}

func TestRunAndStartRefuseMissingProgramAndCloseExtraFiles(t *testing.T) {
	t.Parallel()

	missingDir := filepath.Join(t.TempDir(), "missing-dir")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := procgroup.Run(t.Context(), procgroup.Spec{Path: os.Args[0], Dir: missingDir, ExtraFiles: []*os.File{w}}); err == nil {
		t.Error("Run launched a program in a directory that does not exist")
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Error("Run left an ExtraFiles descriptor open after a failed launch")
	}

	if _, err := procgroup.Start(t.Context(), procgroup.Spec{
		Path: os.Args[0], Dir: missingDir, StatusFD: true,
	}); err == nil {
		t.Error("Start launched a program in a directory that does not exist")
	}
	if _, err := procgroup.StartBackground(t.Context(), procgroup.Spec{
		Path: os.Args[0], Dir: missingDir, StatusFD: true,
	}, procgroup.BackgroundOptions{}); err == nil {
		t.Error("StartBackground launched a program in a directory that does not exist")
	}
}

func TestRunAttachedReportsMissingProgram(t *testing.T) {
	t.Parallel()

	out := writeFile(t, "attached-out")
	defer func() { _ = out.Close() }()
	missingDir := filepath.Join(t.TempDir(), "missing-dir")
	code, err := procgroup.RunAttached(context.Background(), procgroup.Spec{Path: os.Args[0], Dir: missingDir}, os.Stdin, out, out)
	if err == nil || code != 0 {
		t.Errorf("RunAttached(missing dir) = %d, %v; want an error and code 0", code, err)
	}
}
