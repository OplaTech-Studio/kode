package procgroup_test

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// ExtraFiles reach the child from fd 3 on, and procgroup closes the parent's
// copies once the child has them, so the reader sees EOF when the child exits.
func TestStartBackgroundPassesExtraFilesAndClosesParentCopies(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	bg, err := procgroup.StartBackground(t.Context(), procgroup.Spec{
		Path:       "/bin/sh",
		Args:       []string{"-c", "echo via-fd3 >&3"},
		ExtraFiles: []*os.File{w},
	}, procgroup.BackgroundOptions{})
	if err != nil {
		t.Fatalf("StartBackground: %v", err)
	}
	defer func() { _ = bg.Kill() }()

	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("parent copy of the child's descriptor is still open after start")
	}
	_ = r.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read fd 3 output: %v (a lingering parent copy blocks EOF)", err)
	}
	if strings.TrimSpace(string(got)) != "via-fd3" {
		t.Fatalf("fd 3 output = %q, want via-fd3", got)
	}
}

func TestRunRejectsStatusFDWithExtraFilesAndClosesThem(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	if _, err := procgroup.Run(t.Context(), procgroup.Spec{
		Path:       "/bin/sh",
		Args:       []string{"-c", "true"},
		StatusFD:   true,
		ExtraFiles: []*os.File{w},
	}); err == nil {
		t.Fatal("Run accepted StatusFD together with ExtraFiles")
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("ExtraFiles were left open after a refused launch")
	}
}
