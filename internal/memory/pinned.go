package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
)

const (
	// MaxPinnedLines is the hard line ceiling for ~/.kode/projects/<repo-id>/MEMORY.md, the
	// same limit the prefix applies when it reads the file.
	MaxPinnedLines  = agent.MaxPinnedMemoryLines
	maxPinnedBytes  = agent.MaxPinnedMemoryBytes
	pinnedFileName  = "MEMORY.md"
	PinnedCacheNote = "changes to MEMORY.md take effect in a new session or after /clear (active prefix stays frozen for prompt cache)"
)

// ErrPinnedLineLimit is returned when a Save or Append would push MEMORY.md past 150 lines.
var ErrPinnedLineLimit = errors.New("MEMORY.md exceeds the 150-line limit")

// PinnedStore manages ~/.kode/projects/<repo-id>/MEMORY.md with atomic 0600 writes
// and a strict <= 150 line ceiling.
type PinnedStore struct {
	path string
	mu   sync.Mutex
}

// NewPinnedStore returns a PinnedStore rooted in projectStateDir.
func NewPinnedStore(projectStateDir string) *PinnedStore {
	return &PinnedStore{
		path: filepath.Join(projectStateDir, pinnedFileName),
	}
}

// Path returns the absolute path to MEMORY.md.
func (s *PinnedStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// Load reads MEMORY.md without touching disk when the file does not exist.
func (s *PinnedStore) Load() (content string, lineCount int, err error) {
	if s == nil || strings.TrimSpace(s.path) == "" {
		return "", 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return readPinnedUnlocked(s.path)
}

// Save atomically writes content to MEMORY.md (0600) after verifying <= 150 lines.
func (s *PinnedStore) Save(content string) (int, error) {
	if s == nil || strings.TrimSpace(s.path) == "" {
		return 0, errors.New("memory: MEMORY.md path is not configured")
	}
	normalized, lines, err := normalizeAndValidatePinned(content)
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := lockPinnedFile(s.path)
	if err != nil {
		return 0, err
	}
	defer unlock()

	if normalized == "" {
		if err := removeIfExists(s.path); err != nil {
			return 0, err
		}
		return 0, nil
	}
	if err := writePinnedAtomic(s.path, normalized); err != nil {
		return 0, err
	}
	return lines, nil
}

// Append adds entry onto MEMORY.md under an exclusive lock, failing with
// ErrPinnedLineLimit without modifying the file if the result would exceed 150 lines.
func (s *PinnedStore) Append(entry string) (int, error) {
	if s == nil || strings.TrimSpace(s.path) == "" {
		return 0, errors.New("memory: MEMORY.md path is not configured")
	}
	trimmed := strings.TrimSpace(strings.ReplaceAll(entry, "\r\n", "\n"))
	if trimmed == "" {
		return 0, errors.New("memory note must not be empty")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := lockPinnedFile(s.path)
	if err != nil {
		return 0, err
	}
	defer unlock()

	existing, _, err := readPinnedUnlocked(s.path)
	if err != nil {
		return 0, err
	}
	combined := trimmed
	if existing != "" {
		combined = existing + "\n" + trimmed
	}
	normalized, lines, err := normalizeAndValidatePinned(combined)
	if err != nil {
		return 0, err
	}
	if err := writePinnedAtomic(s.path, normalized); err != nil {
		return 0, err
	}
	return lines, nil
}

// Clear removes MEMORY.md if present.
func (s *PinnedStore) Clear() error {
	if s == nil || strings.TrimSpace(s.path) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := lockPinnedFile(s.path)
	if err != nil {
		return err
	}
	defer unlock()

	return removeIfExists(s.path)
}

func readPinnedUnlocked(path string) (string, int, error) {
	raw, err := config.ReadRegularFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", 0, nil
		}
		return "", 0, fmt.Errorf("read MEMORY.md: %w", err)
	}
	norm := strings.TrimRight(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if strings.TrimSpace(norm) == "" {
		return "", 0, nil
	}
	return norm, strings.Count(norm, "\n") + 1, nil
}

func normalizeAndValidatePinned(content string) (string, int, error) {
	if strings.IndexByte(content, 0) >= 0 {
		return "", 0, errors.New("MEMORY.md must not contain NUL bytes")
	}
	norm := strings.TrimRight(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if strings.TrimSpace(norm) == "" {
		return "", 0, nil
	}
	if len(norm) > maxPinnedBytes {
		return "", 0, fmt.Errorf("MEMORY.md exceeds %d KiB limit", maxPinnedBytes>>10)
	}
	lines := strings.Count(norm, "\n") + 1
	if lines > MaxPinnedLines {
		return "", lines, fmt.Errorf("%w (%d/%d lines); condense or move older facts to temporal memory", ErrPinnedLineLimit, lines, MaxPinnedLines)
	}
	return norm, lines, nil
}

func writePinnedAtomic(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create project state dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".memory-*")
	if err != nil {
		return fmt.Errorf("create temp MEMORY.md: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.WriteString(content + "\n"); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write MEMORY.md: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close MEMORY.md: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("save MEMORY.md: %w", err)
	}
	return nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove MEMORY.md: %w", err)
	}
	return nil
}

func lockPinnedFile(path string) (func(), error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create project state dir: %w", err)
	}
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open MEMORY.md lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock MEMORY.md: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
