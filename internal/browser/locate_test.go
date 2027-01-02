package browser

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// On Ubuntu chromium is a link to the program snap, which answered "unknown flag headless".
func TestAChromiumOfSnapIsPassedOver(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"snap", "google-chrome-stable"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "chromium")
	if err := os.Symlink(filepath.Join(dir, "snap"), link); err != nil {
		t.Fatal(err)
	}
	nowhere := func() []string { return nil }
	if got, err := LocateChromeBinary(LocateOptions{Candidates: []string{link}, PathDirs: nowhere}); !errors.Is(err, ErrChromeNotFound) || !strings.Contains(err.Error(), "install Google Chrome") {
		t.Errorf("only the snap: %q, %v", got, err)
	}
	other := filepath.Join(dir, "google-chrome-stable")
	if got, err := LocateChromeBinary(LocateOptions{Candidates: []string{link, other}, PathDirs: nowhere}); err != nil || filepath.Base(got) != "google-chrome-stable" {
		t.Errorf("another beside it: %q, %v", got, err)
	}
}
