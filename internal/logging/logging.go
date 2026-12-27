// Package logging constructs structured JSON file loggers under ~/.kode/logs/
// and carries request/session-scoped loggers in context. It never writes to
// stdout or stderr so terminal output stays clean.
package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// FileOptions configures lazy JSON file logging.
type FileOptions struct {
	Path         string
	Level        string
	MaxSizeBytes int64
}

// NewFileLogger builds a JSON zap.Logger backed by a lazy file sink that performs
// zero filesystem I/O until the first enabled log entry is written.
func NewFileLogger(opts FileOptions) (*zap.Logger, io.Closer, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return nil, nil, errors.New("log file path is required")
	}
	lvlStr := opts.Level
	if strings.TrimSpace(lvlStr) == "" {
		lvlStr = "info"
	}
	lvl, err := zapcore.ParseLevel(lvlStr)
	if err != nil {
		return nil, nil, fmt.Errorf("parse log level %q: %w", lvlStr, err)
	}

	sink := &lazyFileSink{
		path:         opts.Path,
		maxSizeBytes: opts.MaxSizeBytes,
	}

	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = "time"
	encCfg.EncodeTime = zapcore.ISO8601TimeEncoder

	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(encCfg),
		sink,
		zap.NewAtomicLevelAt(lvl),
	)
	// Zap would print to stderr that a line cannot be written, over the screen.
	logger := zap.New(core, zap.ErrorOutput(zapcore.AddSync(io.Discard)))
	return logger, &loggerCloser{logger: logger, sink: sink}, nil
}

type ctxKey struct{}

// WithLogger attaches l to ctx.
func WithLogger(ctx context.Context, l *zap.Logger) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

// FromContext extracts the logger stored in ctx, falling back to a no-op logger
// (never writing to terminal stdout/stderr).
func FromContext(ctx context.Context) *zap.Logger {
	if l, ok := ctx.Value(ctxKey{}).(*zap.Logger); ok && l != nil {
		return l
	}
	return zap.NewNop()
}

type loggerCloser struct {
	logger *zap.Logger
	sink   *lazyFileSink
}

func (c *loggerCloser) Close() error {
	_ = c.logger.Sync()
	return c.sink.Close()
}

type lazyFileSink struct {
	mu           sync.Mutex
	path         string
	maxSizeBytes int64
	file         *os.File
	size         int64
	closed       bool
}

func (s *lazyFileSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return 0, fs.ErrClosed
	}
	if s.file == nil {
		if err := s.openLocked(); err != nil {
			return 0, err
		}
	}
	if s.maxSizeBytes > 0 && s.size > 0 && s.size+int64(len(p)) > s.maxSizeBytes {
		_ = s.file.Close()
		s.file = nil
		_ = os.Rename(s.path, s.path+".1")
		if err := s.openLocked(); err != nil {
			return 0, err
		}
	}
	n, err := s.file.Write(p)
	s.size += int64(n)
	return n, err
}

func (s *lazyFileSink) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.file == nil || s.closed {
		return nil
	}
	return s.file.Sync()
}

func (s *lazyFileSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

func (s *lazyFileSink) openLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	if s.maxSizeBytes > 0 {
		if info, err := os.Stat(s.path); err == nil && info.Size() >= s.maxSizeBytes {
			_ = os.Rename(s.path, s.path+".1")
		}
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", s.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat log file %s: %w", s.path, err)
	}
	s.file = f
	s.size = info.Size()
	return nil
}
