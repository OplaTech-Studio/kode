package tools

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultCheckpointMaxSessionBytes bounds total pre-image snapshot bytes per session.
	DefaultCheckpointMaxSessionBytes int64 = 200 << 20
	// DefaultCheckpointMaxFileBytes bounds a single pre-image snapshot file.
	DefaultCheckpointMaxFileBytes int64 = maxReadableFileBytes

	maxCheckpointManifestBytes   int64 = 2 << 20
	maxCheckpointEntriesPerTurn  int   = 4096
	maxCheckpointTurnsPerSession int   = 1000
	checkpointManifestFile             = "manifest.json"
)

// CheckpointPreState describes the state of a file before a turn touched it.
type CheckpointPreState string

const (
	CheckpointPrePresent      CheckpointPreState = "present"
	CheckpointPreAbsent       CheckpointPreState = "absent"
	CheckpointPreSkippedLarge CheckpointPreState = "skipped_large"
	CheckpointPreEvicted      CheckpointPreState = "evicted"
)

// CheckpointOptions configures per-turn workspace file checkpoint storage.
type CheckpointOptions struct {
	Dir             string
	MaxSessionBytes int64
	MaxFileBytes    int64
	OnWarning       func(string)
}

type checkpointEntry struct {
	RelPath    string             `json:"rel_path"`
	PreState   CheckpointPreState `json:"pre_state"`
	BlobFile   string             `json:"blob_file,omitempty"`
	PreMode    uint32             `json:"pre_mode,omitempty"`
	PreSize    int64              `json:"pre_size,omitempty"`
	PreSHA256  string             `json:"pre_sha256,omitempty"`
	PostSHA256 string             `json:"post_sha256,omitempty"`
}

type turnManifest struct {
	Turn    int               `json:"turn"`
	NextSeq int               `json:"next_seq"`
	Entries []checkpointEntry `json:"entries"`
}

// CheckpointStore persists per-turn file pre-images and post-write digests under
// ~/.kode/projects/<id>/checkpoints/<session>/<turn>/ with 0700 directories and
// 0600 atomic files, never exposed to model tools.
type CheckpointStore struct {
	dir             string
	maxSessionBytes int64
	maxFileBytes    int64
	onWarning       func(string)

	mu            sync.Mutex
	activeSession string
	activeTurn    int
}

// NewCheckpointStore constructs a lazy CheckpointStore rooted at opts.Dir.
func NewCheckpointStore(opts CheckpointOptions) *CheckpointStore {
	maxSess := opts.MaxSessionBytes
	if maxSess <= 0 {
		maxSess = DefaultCheckpointMaxSessionBytes
	}
	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = DefaultCheckpointMaxFileBytes
	}
	return &CheckpointStore{
		dir:             strings.TrimSpace(opts.Dir),
		maxSessionBytes: maxSess,
		maxFileBytes:    maxFile,
		onWarning:       opts.OnWarning,
	}
}

// Dir returns the checkpoint base directory.
func (s *CheckpointStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

func (s *CheckpointStore) warn(msg string) {
	if s != nil && s.onWarning != nil && msg != "" {
		s.onWarning(msg)
	}
}

// BeginTurn sets the active session and 1-based turn number for subsequent writes.
func (s *CheckpointStore) BeginTurn(sessionID string, turn int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if validCheckpointSessionID(sessionID) && turn >= 1 {
		s.activeSession = sessionID
		s.activeTurn = turn
	} else {
		s.activeSession = ""
		s.activeTurn = 0
	}
	s.mu.Unlock()
}

// EndTurn clears the active turn on the checkpoint store.
func (s *CheckpointStore) EndTurn() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.activeSession = ""
	s.activeTurn = 0
	s.mu.Unlock()
}

// recordPreWrite snapshots relPath before its first write in the active turn.
// The returned undo func removes a newly added entry if the workspace write itself fails.
func (s *CheckpointStore) recordPreWrite(relPath string, preBytes []byte, prePerm os.FileMode, existed bool) func() {
	if s == nil || s.dir == "" {
		return nil
	}
	slashRel := normalizeCheckpointRelPath(relPath)
	if slashRel == "" {
		return nil
	}

	var warnings []string
	var undo func()

	s.mu.Lock()
	sessID, turn := s.activeSession, s.activeTurn
	if sessID != "" && turn >= 1 {
		undo, warnings = s.recordPreWriteLocked(sessID, turn, slashRel, preBytes, prePerm, existed)
	}
	s.mu.Unlock()

	for _, w := range warnings {
		s.warn(w)
	}
	return undo
}

func (s *CheckpointStore) recordPreWriteLocked(
	sessID string,
	turn int,
	slashRel string,
	preBytes []byte,
	prePerm os.FileMode,
	existed bool,
) (func(), []string) {
	baseRoot, err := openCheckpointBaseRoot(s.dir, true)
	if err != nil {
		return nil, []string{"checkpoint: storage unavailable: " + err.Error()}
	}
	defer func() { _ = baseRoot.Close() }()

	sessRoot, err := openCheckpointChildRoot(baseRoot, sessID, true)
	if err != nil {
		return nil, []string{"checkpoint: session storage unavailable: " + err.Error()}
	}
	defer func() { _ = sessRoot.Close() }()

	var warnings []string
	if evictedDirs := pruneExcessTurnDirs(sessRoot, turn); len(evictedDirs) > 0 {
		warnings = append(warnings, fmt.Sprintf("checkpoint: evicted %d oldest turn checkpoints (turn count limit)", len(evictedDirs)))
	}

	turnStr := strconv.Itoa(turn)
	turnRoot, err := openCheckpointChildRoot(sessRoot, turnStr, true)
	if err != nil {
		return nil, append(warnings, "checkpoint: turn storage unavailable: "+err.Error())
	}
	defer func() { _ = turnRoot.Close() }()

	tm, err := loadTurnManifest(turnRoot, turn)
	if err != nil {
		return nil, append(warnings, "checkpoint: manifest unreadable: "+err.Error())
	}
	if slices.ContainsFunc(tm.Entries, func(e checkpointEntry) bool { return e.RelPath == slashRel }) {
		// Already captured the pre-turn state before an earlier write in this same turn.
		return nil, warnings
	}
	if len(tm.Entries) >= maxCheckpointEntriesPerTurn {
		return nil, append(warnings, fmt.Sprintf("checkpoint: turn %d reached %d-file snapshot cap", turn, maxCheckpointEntriesPerTurn))
	}

	entry := checkpointEntry{
		RelPath: slashRel,
	}
	if !existed {
		entry.PreState = CheckpointPreAbsent
	} else {
		size := int64(len(preBytes))
		perm := prePerm.Perm()
		if perm == 0 {
			perm = 0o644
		}
		entry.PreMode = uint32(perm)
		entry.PreSize = size
		entry.PreSHA256 = sha256Hex(preBytes)

		switch {
		case size > s.maxFileBytes:
			entry.PreState = CheckpointPreSkippedLarge
			warnings = append(warnings, fmt.Sprintf("checkpoint: skipped snapshotting %s (%d bytes exceeds %d-byte file limit)", slashRel, size, s.maxFileBytes))
		case size > s.maxSessionBytes:
			entry.PreState = CheckpointPreSkippedLarge
			warnings = append(warnings, fmt.Sprintf("checkpoint: skipped snapshotting %s (%d bytes exceeds %d-byte session limit)", slashRel, size, s.maxSessionBytes))
		default:
			canStore, evictedTurns := s.ensureSessionBudgetLocked(sessRoot, turn, size)
			if len(evictedTurns) > 0 {
				warnings = append(warnings, formatEvictionWarning(evictedTurns, s.maxSessionBytes))
			}
			if !canStore {
				entry.PreState = CheckpointPreSkippedLarge
				warnings = append(warnings, fmt.Sprintf("checkpoint: skipped snapshotting %s (turn snapshots reached %d-byte session limit)", slashRel, s.maxSessionBytes))
			} else {
				blobName := strconv.Itoa(tm.NextSeq) + ".blob"
				tm.NextSeq++
				if wErr := writeAtomicInRoot(turnRoot, blobName, preBytes); wErr != nil {
					return nil, append(warnings, "checkpoint: write snapshot failed: "+wErr.Error())
				}
				entry.PreState = CheckpointPrePresent
				entry.BlobFile = blobName
			}
		}
	}

	tm.Entries = append(tm.Entries, entry)
	if err := saveTurnManifest(turnRoot, tm); err != nil {
		if entry.BlobFile != "" {
			_ = turnRoot.Remove(entry.BlobFile)
		}
		return nil, append(warnings, "checkpoint: save manifest failed: "+err.Error())
	}

	blobToUndo := entry.BlobFile
	undo := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		bRoot, bErr := openCheckpointBaseRoot(s.dir, false)
		if bErr != nil {
			return
		}
		defer func() { _ = bRoot.Close() }()
		sRoot, sErr := openCheckpointChildRoot(bRoot, sessID, false)
		if sErr != nil {
			return
		}
		defer func() { _ = sRoot.Close() }()
		tRoot, tErr := openCheckpointChildRoot(sRoot, turnStr, false)
		if tErr != nil {
			return
		}
		defer func() { _ = tRoot.Close() }()
		cur, lErr := loadTurnManifest(tRoot, turn)
		if lErr != nil {
			return
		}
		idx := slices.IndexFunc(cur.Entries, func(e checkpointEntry) bool { return e.RelPath == slashRel && e.PostSHA256 == "" })
		if idx < 0 {
			return
		}
		if blobToUndo != "" {
			_ = tRoot.Remove(blobToUndo)
		}
		cur.Entries = slices.Delete(cur.Entries, idx, idx+1)
		_ = saveTurnManifest(tRoot, cur)
	}
	return undo, warnings
}

func (s *CheckpointStore) recordPostWrite(relPath string, postBytes []byte) {
	if s == nil || s.dir == "" {
		return
	}
	slashRel := normalizeCheckpointRelPath(relPath)
	if slashRel == "" {
		return
	}
	postSum := sha256Hex(postBytes)

	s.mu.Lock()
	defer s.mu.Unlock()
	sessID, turn := s.activeSession, s.activeTurn
	if sessID == "" || turn < 1 {
		return
	}
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if err != nil {
		return
	}
	defer func() { _ = baseRoot.Close() }()
	sessRoot, err := openCheckpointChildRoot(baseRoot, sessID, false)
	if err != nil {
		return
	}
	defer func() { _ = sessRoot.Close() }()
	turnRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(turn), false)
	if err != nil {
		return
	}
	defer func() { _ = turnRoot.Close() }()

	tm, err := loadTurnManifest(turnRoot, turn)
	if err != nil {
		return
	}
	idx := slices.IndexFunc(tm.Entries, func(e checkpointEntry) bool { return e.RelPath == slashRel })
	if idx < 0 {
		return
	}
	if tm.Entries[idx].PostSHA256 == postSum {
		return
	}
	tm.Entries[idx].PostSHA256 = postSum
	_ = saveTurnManifest(turnRoot, tm)
}

func (s *CheckpointStore) ensureSessionBudgetLocked(sessRoot *os.Root, currentTurn int, needBytes int64) (bool, []int) {
	turns := listTurnNumbersInRoot(sessRoot)
	type turnUsage struct {
		turn  int
		bytes int64
	}
	var usages []turnUsage
	var total int64
	for _, t := range turns {
		tRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(t), false)
		if err != nil {
			continue
		}
		tm, err := loadTurnManifest(tRoot, t)
		var tBytes int64
		if err == nil {
			for _, e := range tm.Entries {
				if e.PreState == CheckpointPrePresent && e.BlobFile != "" {
					if linfo, lErr := tRoot.Lstat(e.BlobFile); lErr == nil && linfo.Mode().IsRegular() {
						tBytes += linfo.Size()
					} else {
						tBytes += max(0, e.PreSize)
					}
				}
			}
		}
		_ = tRoot.Close()
		total += tBytes
		if t < currentTurn && tBytes > 0 {
			usages = append(usages, turnUsage{turn: t, bytes: tBytes})
		}
	}

	if total+needBytes <= s.maxSessionBytes {
		return true, nil
	}

	var evicted []int
	for _, u := range usages {
		if total+needBytes <= s.maxSessionBytes {
			break
		}
		tRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(u.turn), false)
		if err != nil {
			continue
		}
		tm, err := loadTurnManifest(tRoot, u.turn)
		if err != nil {
			_ = tRoot.Close()
			continue
		}
		changed := false
		var freed int64
		for i := range tm.Entries {
			e := &tm.Entries[i]
			if e.PreState == CheckpointPrePresent && e.BlobFile != "" {
				var sz int64
				if linfo, lErr := tRoot.Lstat(e.BlobFile); lErr == nil && linfo.Mode().IsRegular() {
					sz = linfo.Size()
				} else {
					sz = max(0, e.PreSize)
				}
				_ = tRoot.Remove(e.BlobFile)
				e.BlobFile = ""
				e.PreState = CheckpointPreEvicted
				freed += sz
				changed = true
			}
		}
		if changed {
			if sErr := saveTurnManifest(tRoot, tm); sErr == nil {
				total = max(0, total-freed)
				evicted = append(evicted, u.turn)
			}
		}
		_ = tRoot.Close()
	}

	return total+needBytes <= s.maxSessionBytes, evicted
}

func pruneExcessTurnDirs(sessRoot *os.Root, currentTurn int) []int {
	turns := listTurnNumbersInRoot(sessRoot)
	if !slices.Contains(turns, currentTurn) {
		turns = append(turns, currentTurn)
		slices.Sort(turns)
	}
	excess := len(turns) - maxCheckpointTurnsPerSession
	if excess <= 0 {
		return nil
	}
	var removed []int
	for _, t := range turns {
		if excess <= 0 {
			break
		}
		if t == currentTurn {
			continue
		}
		if err := removeTurnDirInRoot(sessRoot, strconv.Itoa(t)); err == nil {
			removed = append(removed, t)
			excess--
		}
	}
	return removed
}

func formatEvictionWarning(evicted []int, capBytes int64) string {
	limitDesc := fmt.Sprintf("%d bytes", capBytes)
	if capBytes >= 1<<20 && capBytes%(1<<20) == 0 {
		limitDesc = fmt.Sprintf("%d MiB", capBytes>>20)
	}
	if len(evicted) == 1 {
		return fmt.Sprintf("checkpoint: evicted turn %d snapshot to stay within %s session limit", evicted[0], limitDesc)
	}
	return fmt.Sprintf("checkpoint: evicted turns %d-%d snapshots to stay within %s session limit", evicted[0], evicted[len(evicted)-1], limitDesc)
}

// TurnFileCount returns how many file changes were captured in turn.
func (s *CheckpointStore) TurnFileCount(sessionID string, turn int) int {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) || turn < 1 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := s.turnCountsLocked(sessionID)
	return counts[turn]
}

// TurnCounts returns a map of 1-based turn number to captured file change count.
func (s *CheckpointStore) TurnCounts(sessionID string) map[int]int {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnCountsLocked(sessionID)
}

func (s *CheckpointStore) turnCountsLocked(sessionID string) map[int]int {
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if err != nil {
		return nil
	}
	defer func() { _ = baseRoot.Close() }()
	sessRoot, err := openCheckpointChildRoot(baseRoot, sessionID, false)
	if err != nil {
		return nil
	}
	defer func() { _ = sessRoot.Close() }()

	turns := listTurnNumbersInRoot(sessRoot)
	if len(turns) == 0 {
		return nil
	}
	out := make(map[int]int, len(turns))
	for _, t := range turns {
		tRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(t), false)
		if err != nil {
			continue
		}
		tm, err := loadTurnManifest(tRoot, t)
		_ = tRoot.Close()
		if err == nil {
			out[t] = len(tm.Entries)
		}
	}
	return out
}

// MaxTurn returns the highest turn number stored on disk for sessionID.
func (s *CheckpointStore) MaxTurn(sessionID string) int {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if err != nil {
		return 0
	}
	defer func() { _ = baseRoot.Close() }()
	sessRoot, err := openCheckpointChildRoot(baseRoot, sessionID, false)
	if err != nil {
		return 0
	}
	defer func() { _ = sessRoot.Close() }()
	turns := listTurnNumbersInRoot(sessRoot)
	if len(turns) == 0 {
		return 0
	}
	return turns[len(turns)-1]
}

// DiscardTurnsFrom removes checkpoint directories for turns >= fromTurn.
func (s *CheckpointStore) DiscardTurnsFrom(sessionID string, fromTurn int) error {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) || fromTurn < 1 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = baseRoot.Close() }()
	sessRoot, err := openCheckpointChildRoot(baseRoot, sessionID, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = sessRoot.Close() }()

	for _, t := range listTurnNumbersInRoot(sessRoot) {
		if t >= fromTurn {
			if err := removeTurnDirInRoot(sessRoot, strconv.Itoa(t)); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteSession removes every checkpoint of sessionID (used when the session
// itself is deleted, so its snapshots cannot outlive it).
func (s *CheckpointStore) DeleteSession(sessionID string) error {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = baseRoot.Close() }()
	return removeTurnDirInRoot(baseRoot, sessionID)
}

// Project-wide checkpoint retention, applied at session start on top of the
// per-session byte cap.
const (
	checkpointKeepSessions          = 20
	checkpointMaxSessionAge         = 30 * 24 * time.Hour
	checkpointMaxProjectBytes int64 = 1 << 30
)

type checkpointSessionUsage struct {
	id       string
	modified time.Time
	bytes    int64
}

// PruneSessions applies the project-wide retention to the checkpoint
// directory: it keeps the 20 most recently touched sessions, drops any
// untouched for 30 days, and then removes the oldest sessions until the
// total is within 1 GiB. The session of the active turn is never removed.
// It returns the IDs it removed.
func (s *CheckpointStore) PruneSessions(now time.Time) ([]string, error) {
	if s == nil || s.dir == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseRoot.Close() }()

	entries, err := fs.ReadDir(baseRoot.FS(), ".")
	if err != nil {
		return nil, err
	}
	var sessions []checkpointSessionUsage
	var total int64
	for _, e := range entries {
		id := e.Name()
		if !validCheckpointSessionID(id) || id == s.activeSession {
			continue
		}
		u, ok := checkpointSessionUsageIn(baseRoot, id)
		if !ok {
			continue
		}
		sessions = append(sessions, u)
		total += u.bytes
	}
	// Newest first.
	slices.SortFunc(sessions, func(a, b checkpointSessionUsage) int { return b.modified.Compare(a.modified) })

	keep := checkpointKeepSessions
	if s.activeSession != "" {
		keep-- // the active session counts against the limit
	}
	var removed []string
	remove := func(u checkpointSessionUsage) {
		if removeTurnDirInRoot(baseRoot, u.id) == nil {
			removed = append(removed, u.id)
			total -= u.bytes
		}
	}
	var kept []checkpointSessionUsage
	for i, u := range sessions {
		if i >= keep || now.Sub(u.modified) > checkpointMaxSessionAge {
			remove(u)
			continue
		}
		kept = append(kept, u)
	}
	for i := len(kept) - 1; i >= 0 && total > checkpointMaxProjectBytes; i-- {
		remove(kept[i])
	}
	return removed, nil
}

// checkpointSessionUsageIn measures one session directory: the newest
// modification time of the directory and its turn directories, and the bytes
// of the regular files under it. Symlinks are neither followed nor counted.
func checkpointSessionUsageIn(baseRoot *os.Root, id string) (checkpointSessionUsage, bool) {
	linfo, err := baseRoot.Lstat(id)
	if err != nil || !linfo.IsDir() {
		return checkpointSessionUsage{}, false
	}
	u := checkpointSessionUsage{id: id, modified: linfo.ModTime()}
	// An entry that cannot be read is skipped: it is not counted, and the
	// walk goes on with the rest.
	_ = fs.WalkDir(baseRoot.FS(), id, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr == nil {
			if info, iErr := d.Info(); iErr == nil {
				if info.ModTime().After(u.modified) {
					u.modified = info.ModTime()
				}
				if info.Mode().IsRegular() {
					u.bytes += info.Size()
				}
			}
		}
		return nil
	})
	return u, true
}

// clearRestoredPathsFrom removes restored slashRelPaths and their blobs from turns >= fromTurn.
func (s *CheckpointStore) clearRestoredPathsFrom(sessionID string, fromTurn int, restoredSlashPaths []string) error {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) || fromTurn < 1 || len(restoredSlashPaths) == 0 {
		return nil
	}
	set := make(map[string]bool, len(restoredSlashPaths))
	for _, p := range restoredSlashPaths {
		set[p] = true
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = baseRoot.Close() }()
	sessRoot, err := openCheckpointChildRoot(baseRoot, sessionID, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = sessRoot.Close() }()

	for _, t := range listTurnNumbersInRoot(sessRoot) {
		if t < fromTurn {
			continue
		}
		turnStr := strconv.Itoa(t)
		tRoot, err := openCheckpointChildRoot(sessRoot, turnStr, false)
		if err != nil {
			continue
		}
		tm, err := loadTurnManifest(tRoot, t)
		if err != nil {
			_ = tRoot.Close()
			continue
		}
		kept := tm.Entries[:0]
		changed := false
		for _, e := range tm.Entries {
			if !set[e.RelPath] {
				kept = append(kept, e)
				continue
			}
			if e.BlobFile != "" {
				_ = tRoot.Remove(e.BlobFile)
			}
			changed = true
		}
		tm.Entries = kept
		if changed {
			if len(tm.Entries) == 0 {
				_ = tRoot.Close()
				_ = removeTurnDirInRoot(sessRoot, turnStr)
				continue
			}
			_ = saveTurnManifest(tRoot, tm)
		}
		_ = tRoot.Close()
	}
	return nil
}

// RestoreAction describes the workspace operation needed to revert a file.
type RestoreAction string

const (
	RestoreActionUpdate RestoreAction = "restore"
	RestoreActionDelete RestoreAction = "delete"
	RestoreActionCreate RestoreAction = "create"
)

// RestoreFilePlan describes the planned restoration (or refusal reason) for one file.
type RestoreFilePlan struct {
	RelPath    string
	Action     RestoreAction
	Added      int
	Removed    int
	ModeChange string
	Restorable bool
	Reason     string

	cleanRel           string
	trackerKey         string
	preBytes           []byte
	preMode            os.FileMode
	expectedDiskExists bool
	expectedDiskSHA256 string
}

// RestorePlan holds the computed file restoration plan back to before FromTurn.
type RestorePlan struct {
	SessionID string
	FromTurn  int
	Files     []RestoreFilePlan
}

// RestorableCount returns how many files in the plan can be restored safely.
func (p RestorePlan) RestorableCount() int {
	n := 0
	for _, f := range p.Files {
		if f.Restorable {
			n++
		}
	}
	return n
}

// UnrestorableCount returns how many files in the plan cannot be restored.
func (p RestorePlan) UnrestorableCount() int {
	return len(p.Files) - p.RestorableCount()
}

// RestoreOutcome summarizes what ExecuteRestore changed and what it skipped.
type RestoreOutcome struct {
	Restored []string
	Deleted  []string
	Skipped  []RestoreFilePlan
}

// Checkpoints returns the Registry's CheckpointStore, or nil when disabled.
func (r *Registry) Checkpoints() *CheckpointStore {
	if r == nil || r.fsState == nil {
		return nil
	}
	return r.fsState.checkpoints
}

// BeginTurn activates checkpoint recording for sessionID and 1-based turn.
func (r *Registry) BeginTurn(sessionID string, turn int) {
	if cs := r.Checkpoints(); cs != nil {
		cs.BeginTurn(sessionID, turn)
	}
}

// EndTurn finishes checkpoint recording for the current turn.
func (r *Registry) EndTurn() {
	if cs := r.Checkpoints(); cs != nil {
		cs.EndTurn()
	}
}

// ForgetRead clears any cached read hash for relPath on the default ReadTracker.
func (r *Registry) ForgetRead(relPath string) {
	if r == nil || r.fsState == nil || r.fsState.defaultTracker == nil {
		return
	}
	r.fsState.defaultTracker.Forget(r.fsState.trackerKeyForRel(filepath.FromSlash(relPath)))
}

type loadedChainEntry struct {
	turn     int
	entry    checkpointEntry
	preBytes []byte
	blobErr  string
}

func (s *CheckpointStore) loadChainsFrom(sessionID string, fromTurn int, maxFileBytes int64) (map[string][]loadedChainEntry, error) {
	if s == nil || s.dir == "" {
		return nil, nil
	}
	if !validCheckpointSessionID(sessionID) || fromTurn < 1 {
		return nil, errors.New("invalid checkpoint session or turn")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	baseRoot, err := openCheckpointBaseRoot(s.dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseRoot.Close() }()

	sessRoot, err := openCheckpointChildRoot(baseRoot, sessionID, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = sessRoot.Close() }()

	turns := listTurnNumbersInRoot(sessRoot)
	chains := make(map[string][]loadedChainEntry)
	for _, t := range turns {
		if t < fromTurn {
			continue
		}
		tRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(t), false)
		if err != nil {
			return nil, fmt.Errorf("open turn %d checkpoint: %w", t, err)
		}
		tm, err := loadTurnManifest(tRoot, t)
		if err != nil {
			_ = tRoot.Close()
			return nil, fmt.Errorf("read turn %d manifest: %w", t, err)
		}
		for _, e := range tm.Entries {
			slashRel := normalizeCheckpointRelPath(e.RelPath)
			if slashRel == "" {
				continue
			}
			e.RelPath = slashRel
			item := loadedChainEntry{turn: t, entry: e}
			if len(chains[slashRel]) == 0 && e.PreState == CheckpointPrePresent {
				if e.BlobFile == "" || !validBlobFilename(e.BlobFile) {
					item.blobErr = "checkpoint snapshot missing"
				} else {
					raw, rErr := readRegularInRoot(tRoot, e.BlobFile, max(maxFileBytes, s.maxFileBytes))
					switch {
					case rErr != nil:
						item.blobErr = "checkpoint snapshot unreadable: " + rErr.Error()
					case e.PreSHA256 != "" && sha256Hex(raw) != e.PreSHA256:
						item.blobErr = "checkpoint snapshot digest mismatch"
					default:
						item.preBytes = raw
					}
				}
			}
			chains[slashRel] = append(chains[slashRel], item)
		}
		_ = tRoot.Close()
	}
	return chains, nil
}

// PlanRestore computes the workspace restoration plan back to before fromTurn.
func (r *Registry) PlanRestore(sessionID string, fromTurn int) (RestorePlan, error) {
	plan := RestorePlan{SessionID: sessionID, FromTurn: fromTurn}
	if r == nil || r.fsState == nil || r.fsState.checkpoints == nil {
		return plan, nil
	}
	st := r.fsState
	chains, err := st.checkpoints.loadChainsFrom(sessionID, fromTurn, maxReadableFileBytes)
	if err != nil {
		return plan, err
	}
	if len(chains) == 0 {
		return plan, nil
	}

	paths := make([]string, 0, len(chains))
	for p := range chains {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	for _, slashRel := range paths {
		fp, keep := st.planSingleFileRestore(slashRel, chains[slashRel])
		if keep {
			plan.Files = append(plan.Files, fp)
		}
	}
	return plan, nil
}

func (s *sharedFSState) planSingleFileRestore(slashRel string, chain []loadedChainEntry) (RestoreFilePlan, bool) {
	cleanRel := filepath.FromSlash(slashRel)
	trackerKey := s.trackerKeyForRel(cleanRel)
	fp := RestoreFilePlan{
		RelPath:    slashRel,
		cleanRel:   cleanRel,
		trackerKey: trackerKey,
	}

	unlock := s.pathLocks.Lock(trackerKey)
	defer unlock()

	// 1. Check pathguard + root.Lstat on every ancestor and on the target itself.
	if reason := s.checkRestoreTargetSafety(cleanRel); reason != "" {
		fp.Reason = reason
		return fp, true
	}

	earliest := chain[0]
	latest := chain[len(chain)-1]

	// 2. Check whether the earliest pre-image is available.
	switch earliest.entry.PreState {
	case CheckpointPreEvicted:
		fp.Reason = "checkpoint evicted (session size limit)"
		return fp, true
	case CheckpointPreSkippedLarge:
		fp.Reason = "file exceeded checkpoint size limit"
		return fp, true
	case CheckpointPrePresent:
		if earliest.blobErr != "" {
			fp.Reason = earliest.blobErr
			return fp, true
		}
	case CheckpointPreAbsent:
	default:
		fp.Reason = "unknown checkpoint state"
		return fp, true
	}

	// 3. Check chain continuity across turns (detecting intermediate shell edits).
	for k := 1; k < len(chain); k++ {
		prev := chain[k-1].entry
		cur := chain[k].entry
		if prev.PostSHA256 == "" || cur.PreState == CheckpointPreAbsent || (cur.PreSHA256 != "" && cur.PreSHA256 != prev.PostSHA256) {
			fp.Reason = "modified outside kode's file tools"
			return fp, true
		}
	}

	// 4. Read current workspace file and compare against kode's last recorded PostSHA256.
	diskBytes, diskPerm, diskExists, readOut := readWorkspaceFileForWrite(s.wsRoot, cleanRel)
	if readOut != nil {
		fp.Reason = readOut.Content
		return fp, true
	}
	diskSHA := ""
	if diskExists {
		diskSHA = sha256Hex(diskBytes)
	}

	if earliest.entry.PreState == CheckpointPreAbsent && !diskExists {
		// Already absent on disk; nothing to remove.
		return fp, false
	}
	if !diskExists {
		fp.Reason = "deleted outside kode's file tools"
		return fp, true
	}
	if latest.entry.PostSHA256 == "" || diskSHA != latest.entry.PostSHA256 {
		fp.Reason = "modified outside kode's file tools"
		return fp, true
	}

	fp.expectedDiskExists = true
	fp.expectedDiskSHA256 = diskSHA

	if earliest.entry.PreState == CheckpointPreAbsent {
		fp.Action = RestoreActionDelete
		fp.Added, fp.Removed = countLineDelta(string(diskBytes), "")
		fp.Restorable = true
		return fp, true
	}

	wantPerm := os.FileMode(earliest.entry.PreMode).Perm()
	if wantPerm == 0 {
		wantPerm = 0o644
	}
	sameBytes := bytes.Equal(diskBytes, earliest.preBytes)
	sameMode := diskPerm.Perm() == wantPerm
	if sameBytes && sameMode {
		return fp, false
	}

	fp.Action = RestoreActionUpdate
	fp.Added, fp.Removed = countLineDelta(string(diskBytes), string(earliest.preBytes))
	if !sameMode {
		fp.ModeChange = fmt.Sprintf("%04o -> %04o", diskPerm.Perm(), wantPerm)
	}
	fp.preBytes = earliest.preBytes
	fp.preMode = wantPerm
	fp.Restorable = true
	return fp, true
}

func (s *sharedFSState) checkRestoreTargetSafety(cleanRel string) string {
	if cleanRel == "" || cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "path escapes workspace root"
	}
	if denied := s.checkWritable(cleanRel); denied != nil {
		return denied.Content
	}
	segments := strings.Split(cleanRel, string(filepath.Separator))
	cur := ""
	for i, seg := range segments {
		if seg == "" || seg == "." {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur = cur + string(filepath.Separator) + seg
		}
		isLast := i == len(segments)-1
		linfo, err := s.wsRoot.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Sprintf("inspect %s: %v", filepath.ToSlash(cur), err)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			if isLast {
				return "path is a symbolic link"
			}
			return fmt.Sprintf("parent directory %s is a symbolic link", filepath.ToSlash(cur))
		}
		if isLast {
			if !linfo.Mode().IsRegular() {
				return "path is not a regular file"
			}
		} else if !linfo.IsDir() {
			return fmt.Sprintf("parent %s is not a directory", filepath.ToSlash(cur))
		}
	}
	return ""
}

// ExecuteRestore applies all restorable entries of plan under workspace write locks,
// re-verifying pathguard, root.Lstat, and expected disk hashes to close any TOCTOU window.
func (r *Registry) ExecuteRestore(ctx context.Context, plan RestorePlan, clearTurns bool) (RestoreOutcome, error) {
	var out RestoreOutcome
	if r == nil || r.fsState == nil {
		return out, nil
	}
	st := r.fsState
	var appliedPaths []string

	for _, fp := range plan.Files {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !fp.Restorable {
			out.Skipped = append(out.Skipped, fp)
			continue
		}
		skipReason, err := st.applySingleFileRestore(ctx, fp)
		if err != nil {
			return out, err
		}
		if skipReason != "" {
			skipped := fp
			skipped.Restorable = false
			skipped.Reason = skipReason
			out.Skipped = append(out.Skipped, skipped)
			continue
		}
		if st.defaultTracker != nil {
			st.defaultTracker.Forget(fp.trackerKey)
		}
		appliedPaths = append(appliedPaths, fp.RelPath)
		if fp.Action == RestoreActionDelete {
			out.Deleted = append(out.Deleted, fp.RelPath)
		} else {
			out.Restored = append(out.Restored, fp.RelPath)
		}
	}

	if st.checkpoints != nil {
		if clearTurns {
			_ = st.checkpoints.DiscardTurnsFrom(plan.SessionID, plan.FromTurn)
		} else if len(appliedPaths) > 0 {
			_ = st.checkpoints.clearRestoredPathsFrom(plan.SessionID, plan.FromTurn, appliedPaths)
		}
	}
	return out, nil
}

func (s *sharedFSState) applySingleFileRestore(ctx context.Context, fp RestoreFilePlan) (skipReason string, err error) {
	unlockPath := s.pathLocks.Lock(fp.trackerKey)
	defer unlockPath()

	unlockFlock, flockErr := acquireRepoFlock(ctx, s.ws.WriteLockPath)
	if flockErr != nil {
		return "", flockErr
	}
	defer unlockFlock()

	if reason := s.checkRestoreTargetSafety(fp.cleanRel); reason != "" {
		return reason, nil
	}

	diskBytes, _, diskExists, readOut := readWorkspaceFileForWrite(s.wsRoot, fp.cleanRel)
	if readOut != nil {
		return readOut.Content, nil
	}
	if diskExists != fp.expectedDiskExists {
		return "modified outside kode's file tools", nil
	}
	if diskExists && sha256Hex(diskBytes) != fp.expectedDiskSHA256 {
		return "modified outside kode's file tools", nil
	}

	// Open the parent chain without following symlinks right before the
	// write, so a parent swapped for a symlink after the checks above is
	// refused instead of redirecting the write.
	create := fp.Action != RestoreActionDelete && !diskExists
	parent, pErr := openRestoreParent(s.wsRoot, filepath.Dir(fp.cleanRel), create)
	if pErr != nil {
		if fp.Action == RestoreActionDelete && errors.Is(pErr, fs.ErrNotExist) {
			return "", nil
		}
		return fmt.Sprintf("open parent directory: %v", pErr), nil
	}
	defer func() { _ = parent.Close() }()
	base := filepath.Base(fp.cleanRel)

	switch fp.Action {
	case RestoreActionDelete:
		if !diskExists {
			return "", nil
		}
		linfo, lErr := parent.Lstat(base)
		if lErr != nil {
			if errors.Is(lErr, fs.ErrNotExist) {
				return "", nil
			}
			return fmt.Sprintf("stat %s: %v", fp.RelPath, lErr), nil
		}
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			return "refusing to delete non-regular file or symbolic link", nil
		}
		if rErr := parent.Remove(base); rErr != nil {
			return fmt.Sprintf("remove %s: %v", fp.RelPath, rErr), nil
		}
		return "", nil

	case RestoreActionUpdate, RestoreActionCreate:
		perm := fp.preMode
		if perm == 0 {
			perm = 0o644
		}
		if wErr := atomicWriteViaRoot(parent, base, fp.preBytes, perm); wErr != nil {
			return fmt.Sprintf("restore %s: %v", fp.RelPath, wErr), nil
		}
		return "", nil

	default:
		return "unsupported restore action", nil
	}
}

// openRestoreParent opens relDir under root one component at a time without
// following symlinks, creating missing components when create is set. Each
// component must be a real directory, and the handle opened must be the
// directory that was checked (same identity).
func openRestoreParent(root *os.Root, relDir string, create bool) (*os.Root, error) {
	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	cleaned := filepath.Clean(relDir)
	if cleaned == "." || cleaned == "" {
		return cur, nil
	}
	for seg := range strings.SplitSeq(cleaned, string(filepath.Separator)) {
		if create {
			if mkErr := cur.Mkdir(seg, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				_ = cur.Close()
				return nil, mkErr
			}
		}
		next, openErr := openDirNoFollow(cur, seg)
		_ = cur.Close()
		if openErr != nil {
			return nil, openErr
		}
		cur = next
	}
	return cur, nil
}

// openDirNoFollow opens the directory name inside parent, refusing a symlink
// and a directory replaced between the check and the open.
func openDirNoFollow(parent *os.Root, name string) (*os.Root, error) {
	linfo, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return nil, fmt.Errorf("%s is not a directory (symbolic links are not followed)", name)
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if rinfo, sErr := sub.Stat("."); sErr != nil || !os.SameFile(linfo, rinfo) {
		_ = sub.Close()
		return nil, fmt.Errorf("directory %s changed while it was opened", name)
	}
	return sub, nil
}

func normalizeCheckpointRelPath(raw string) string {
	cleaned := filepath.Clean(strings.TrimSpace(raw))
	if cleaned == "" || cleaned == "." || cleaned == ".." || filepath.IsAbs(cleaned) ||
		strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return ""
	}
	slash := filepath.ToSlash(cleaned)
	if strings.ContainsRune(slash, 0) {
		return ""
	}
	return slash
}

func validCheckpointSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		ok := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_'
		if !ok {
			return false
		}
	}
	return true
}

func validBlobFilename(name string) bool {
	base, ok := strings.CutSuffix(name, ".blob")
	if !ok || base == "" {
		return false
	}
	n, err := strconv.Atoi(base)
	return err == nil && n >= 0 && strconv.Itoa(n) == base
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func ensurePrivateDirNoSymlink(target string) error {
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	var missing []string
	cur := abs
	for {
		linfo, lErr := os.Lstat(cur)
		if lErr == nil {
			if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
				return fmt.Errorf("%s is not a regular directory", filepath.Base(cur))
			}
			break
		}
		if !errors.Is(lErr, fs.ErrNotExist) {
			return lErr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		missing = append(missing, cur)
		cur = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
			return mkErr
		}
		linfo, lErr := os.Lstat(dir)
		if lErr != nil {
			return lErr
		}
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
			return fmt.Errorf("%s is not a regular directory", filepath.Base(dir))
		}
	}
	return nil
}

func openCheckpointBaseRoot(dir string, create bool) (*os.Root, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("checkpoint dir is empty")
	}
	if create {
		if err := ensurePrivateDirNoSymlink(dir); err != nil {
			return nil, err
		}
	}
	linfo, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return nil, errors.New("checkpoints path is not a regular directory")
	}
	df, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	finfo, statErr := df.Stat()
	if statErr != nil || !finfo.IsDir() || !os.SameFile(linfo, finfo) {
		_ = df.Close()
		return nil, errors.New("checkpoints directory identity changed")
	}
	if create || finfo.Mode().Perm() != 0o700 {
		_ = df.Chmod(0o700)
	}
	_ = df.Close()

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	rinfo, rErr := root.Stat(".")
	if rErr != nil || !os.SameFile(linfo, rinfo) {
		_ = root.Close()
		return nil, errors.New("checkpoints root identity mismatch")
	}
	return root, nil
}

func openCheckpointChildRoot(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	linfo, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return nil, fmt.Errorf("checkpoint entry %s is not a regular directory", name)
	}
	df, err := parent.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	finfo, statErr := df.Stat()
	if statErr != nil || !finfo.IsDir() || !os.SameFile(linfo, finfo) {
		_ = df.Close()
		return nil, fmt.Errorf("checkpoint directory %s identity changed", name)
	}
	if create || finfo.Mode().Perm() != 0o700 {
		_ = df.Chmod(0o700)
	}
	_ = df.Close()

	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	rinfo, rErr := sub.Stat(".")
	if rErr != nil || !os.SameFile(linfo, rinfo) {
		_ = sub.Close()
		return nil, fmt.Errorf("checkpoint root %s identity mismatch", name)
	}
	return sub, nil
}

func listTurnNumbersInRoot(sessRoot *os.Root) []int {
	entries, err := fs.ReadDir(sessRoot.FS(), ".")
	if err != nil {
		return nil
	}
	var turns []int
	for _, e := range entries {
		name := e.Name()
		t, convErr := strconv.Atoi(name)
		if convErr != nil || t < 1 || strconv.Itoa(t) != name {
			continue
		}
		linfo, lErr := sessRoot.Lstat(name)
		if lErr != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
			continue
		}
		turns = append(turns, t)
	}
	slices.SortFunc(turns, cmp.Compare[int])
	return turns
}

func removeTurnDirInRoot(sessRoot *os.Root, turnStr string) error {
	linfo, err := sessRoot.Lstat(turnStr)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return sessRoot.Remove(turnStr)
	}
	return sessRoot.RemoveAll(turnStr)
}

func loadTurnManifest(turnRoot *os.Root, turn int) (turnManifest, error) {
	raw, err := readRegularInRoot(turnRoot, checkpointManifestFile, maxCheckpointManifestBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return turnManifest{Turn: turn}, nil
	}
	if err != nil {
		return turnManifest{}, err
	}
	var tm turnManifest
	if err := json.Unmarshal(raw, &tm); err != nil {
		return turnManifest{}, err
	}
	if tm.Turn == 0 {
		tm.Turn = turn
	}
	if tm.Turn != turn {
		return turnManifest{}, fmt.Errorf("manifest turn %d does not match directory %d", tm.Turn, turn)
	}
	if tm.NextSeq < len(tm.Entries) {
		tm.NextSeq = len(tm.Entries)
	}
	return tm, nil
}

func saveTurnManifest(turnRoot *os.Root, tm turnManifest) error {
	raw, err := json.MarshalIndent(tm, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicInRoot(turnRoot, checkpointManifestFile, append(raw, '\n'))
}

func writeAtomicInRoot(root *os.Root, name string, data []byte) error {
	if linfo, err := root.Lstat(name); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular checkpoint file %s", name)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	tmp := fmt.Sprintf(".tmp-%d-%d", os.Getpid(), atomicTmpSeq.Add(1))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = root.Remove(tmp)
		return werr
	}

	if linfo, err := root.Lstat(name); err == nil && (linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular()) {
		_ = root.Remove(tmp)
		return fmt.Errorf("refusing to overwrite non-regular checkpoint file %s", name)
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

func readRegularInRoot(root *os.Root, name string, maxBytes int64) ([]byte, error) {
	linfo, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || !os.SameFile(linfo, st) {
		return nil, fmt.Errorf("%s changed file identity", name)
	}
	if st.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", name, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d-byte limit", name, maxBytes)
	}
	return data, nil
}
