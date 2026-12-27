package logging_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/logging"
)

func TestLazyFileLoggerCreatesOnFirstWriteAndEnrichesContext(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	logPath := filepath.Join(base, "logs", "kode.log")

	logger, closer, err := logging.NewFileLogger(logging.FileOptions{
		Path:         logPath,
		Level:        "info",
		MaxSizeBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })

	// Lazy discipline (<30ms startup): directory and file must not be touched before first write.
	if _, statErr := os.Stat(filepath.Dir(logPath)); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected logs directory not to exist before first log write, got err=%v", statErr)
	}

	// Below-threshold debug log must not open the file either.
	logger.Debug("ignored debug event")
	if _, statErr := os.Stat(logPath); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("expected debug log below info level not to create file, got err=%v", statErr)
	}

	ctx := logging.WithLogger(context.Background(), logger.With(zap.String("session_id", "sess-42")))
	logging.FromContext(ctx).Info("tool executed", zap.String("tool", "read_file"))

	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var entry map[string]any
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatalf("Unmarshal JSON log line %q: %v", string(raw), err)
	}
	if entry["msg"] != "tool executed" {
		t.Errorf("msg = %v, want tool executed", entry["msg"])
	}
	if entry["session_id"] != "sess-42" {
		t.Errorf("session_id = %v, want sess-42", entry["session_id"])
	}
	if entry["tool"] != "read_file" {
		t.Errorf("tool = %v, want read_file", entry["tool"])
	}
}

func TestFileLoggerRotatesOversizedFileOnFirstOpen(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	logPath := filepath.Join(base, "kode.log")
	oldContent := strings.Repeat("x", 256)
	if err := os.WriteFile(logPath, []byte(oldContent), 0o600); err != nil {
		t.Fatalf("seed old log: %v", err)
	}

	logger, closer, err := logging.NewFileLogger(logging.FileOptions{
		Path:         logPath,
		Level:        "info",
		MaxSizeBytes: 128,
	})
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}

	logger.Info("fresh entry")
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rotated, err := os.ReadFile(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated %s.1 to exist: %v", logPath, err)
	}
	if string(rotated) != oldContent {
		t.Errorf("rotated content mismatch: got %d bytes, want %d", len(rotated), len(oldContent))
	}

	current, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read current log: %v", err)
	}
	if !strings.Contains(string(current), "fresh entry") {
		t.Errorf("current log missing fresh entry: %s", current)
	}
}

func TestFileLoggerRotatesDuringLongSession(t *testing.T) {
	t.Parallel()

	logPath := filepath.Join(t.TempDir(), "kode.log")
	logger, closer, err := logging.NewFileLogger(logging.FileOptions{
		Path:         logPath,
		Level:        "info",
		MaxSizeBytes: 512,
	})
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	for range 50 {
		logger.Info("entry written during one long-running session")
	}
	if err := closer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Fatalf("expected rotation to %s.1 within one session: %v", logPath, err)
	}
	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat current log: %v", err)
	}
	if info.Size() > 512 {
		t.Errorf("current log size = %d, want <= 512 after rotation", info.Size())
	}
}

// Nobody may write over the screen, also when a line of the log has no place.
func TestALogThatCannotBeWrittenSaysNothingOnTheScreen(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	screen, err := os.Create(filepath.Join(t.TempDir(), "screen"))
	if err != nil {
		t.Fatal(err)
	}
	real := os.Stderr
	os.Stderr = screen
	defer func() { os.Stderr = real }()
	logger, closer, err := logging.NewFileLogger(logging.FileOptions{Path: filepath.Join(file, "logs", "kode.log"), Level: "info", MaxSizeBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("hello")
	_ = closer.Close()
	if shown, err := os.ReadFile(screen.Name()); err != nil || len(shown) != 0 {
		t.Errorf("on the screen: %q, %v", shown, err)
	}
}
