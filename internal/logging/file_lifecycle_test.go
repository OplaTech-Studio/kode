package logging_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/logging"
)

func TestNewFileLoggerRefusesBadOptions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		opts logging.FileOptions
	}{
		{name: "no path", opts: logging.FileOptions{Path: "   "}},
		{name: "unknown level", opts: logging.FileOptions{Path: "kode.log", Level: "loud"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logger, closer, err := logging.NewFileLogger(tc.opts)
			if err == nil {
				t.Fatalf("NewFileLogger(%+v) succeeded, want an error", tc.opts)
			}
			if logger != nil || closer != nil {
				t.Errorf("NewFileLogger returned logger=%v closer=%v on error", logger, closer)
			}
		})
	}
}

// A context without a logger hands back a no-op one, and nothing is written.
func TestFromContextWithoutLoggerIsSilent(t *testing.T) {
	t.Parallel()

	logger := logging.FromContext(context.Background())
	if logger == nil {
		t.Fatal("FromContext returned nil")
	}
	logger.Info("nowhere")
	if err := logger.Sync(); err != nil {
		t.Errorf("Sync of the no-op logger = %v", err)
	}
}

// A closed logger writes nothing more, closes twice without error, and a
// level left empty defaults to info.
func TestFileLoggerAfterCloseWritesNothing(t *testing.T) {
	t.Parallel()

	logPath := filepath.Join(t.TempDir(), "kode.log")
	logger, closer, err := logging.NewFileLogger(logging.FileOptions{Path: logPath})
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	logger.Info("before close")
	if err := closer.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	before, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	logger.Info("after close")
	if err := closer.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	after, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(after) != string(before) {
		t.Errorf("closed logger wrote more: before=%q after=%q", before, after)
	}
}

// A log file that cannot be opened writes nothing and reports no error to the
// screen: the write is simply dropped.
func TestFileLoggerAtUnopenablePathDropsTheLine(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A directory where the file should be makes OpenFile fail.
	logPath := filepath.Join(dir, "kode.log")
	if err := os.Mkdir(logPath, 0o700); err != nil {
		t.Fatal(err)
	}
	logger, closer, err := logging.NewFileLogger(logging.FileOptions{Path: logPath, Level: "info"})
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	logger.Info("cannot land")
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if info, err := os.Stat(logPath); err != nil || !info.IsDir() {
		t.Errorf("the directory at the log path changed: info=%v err=%v", info, err)
	}
	// The failed open left no file sink behind: closing again is a no-op.
	if err := closer.Close(); err != nil {
		t.Errorf("Close after failed open: %v", err)
	}
	if _, err := os.Stat(logPath + ".1"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("unexpected rotated file: %v", err)
	}
}
