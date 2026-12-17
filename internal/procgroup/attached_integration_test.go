//go:build integration

package procgroup_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

func TestRunAttachedUsesTheGivenFilesAndReportsTheExitCode(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()

	code, err := procgroup.RunAttached(context.Background(), procgroup.Spec{
		Path: "/bin/sh",
		Args: []string{"-c", "echo written; exit 3"},
	}, in, out, out)
	if err != nil || code != 3 {
		t.Fatalf("RunAttached = %d, %v", code, err)
	}
	got, _ := os.ReadFile(out.Name())
	if !strings.Contains(string(got), "written") {
		t.Fatalf("output = %q", got)
	}
}
