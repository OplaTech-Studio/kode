package tools

import (
	"cmp"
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
	Dir string
	// LogDir holds, for the model to read, the parts of conversations that
	// compactions replaced.
	LogDir          string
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
	PostSHA256 string             `json:"post_sha256,omitempty"` // or fileAbsent after a delete or a move
	MovedFrom  []string           `json:"moved_from,omitempty"`  // files moved here in this turn
	// ForeignEdit: the file changed outside kode's file tools between two
	// kode writes of this turn.
	ForeignEdit bool `json:"foreign_edit,omitempty"`
}

// fileAbsent stands for the digest of a file that is not there.
const fileAbsent = "absent"

// fileState is the digest of a file's content, or fileAbsent.
func fileState(content []byte, exists bool) string {
	if !exists {
		return fileAbsent
	}
	return sha256Hex(content)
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
	logDir          string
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
		logDir:          opts.LogDir,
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
	if handled, existingWarnings := checkpointEntryAlreadyHandled(turnRoot, tm, turn, slashRel, preBytes, existed); handled {
		return nil, append(warnings, existingWarnings...)
	}

	entry, captureWarnings, err := s.captureCheckpointEntry(turnRoot, sessRoot, turn, &tm, slashRel, preBytes, prePerm, existed)
	if err != nil {
		return nil, append(append(warnings, captureWarnings...), "checkpoint: write snapshot failed: "+err.Error())
	}
	warnings = append(warnings, captureWarnings...)

	tm.Entries = append(tm.Entries, entry)
	if err := saveTurnManifest(turnRoot, tm); err != nil {
		if entry.BlobFile != "" {
			_ = turnRoot.Remove(entry.BlobFile)
		}
		return nil, append(warnings, "checkpoint: save manifest failed: "+err.Error())
	}

	blobToUndo := entry.BlobFile
	undo := func() { s.removeRecordedCheckpoint(sessID, turn, slashRel, blobToUndo) }
	return undo, warnings
}

func checkpointEntryAlreadyHandled(
	turnRoot *os.Root,
	tm turnManifest,
	turn int,
	slashRel string,
	preBytes []byte,
	existed bool,
) (bool, []string) {
	if i := slices.IndexFunc(tm.Entries, func(e checkpointEntry) bool { return e.RelPath == slashRel }); i >= 0 {
		// Already captured the pre-turn state before an earlier write in this same turn.
		return true, markForeignEdit(turnRoot, tm, i, preBytes, existed)
	}
	if len(tm.Entries) >= maxCheckpointEntriesPerTurn {
		return true, []string{fmt.Sprintf("checkpoint: turn %d reached %d-file snapshot cap", turn, maxCheckpointEntriesPerTurn)}
	}
	return false, nil
}

func (s *CheckpointStore) captureCheckpointEntry(
	turnRoot, sessRoot *os.Root,
	turn int,
	tm *turnManifest,
	slashRel string,
	preBytes []byte,
	prePerm os.FileMode,
	existed bool,
) (checkpointEntry, []string, error) {
	entry := checkpointEntry{RelPath: slashRel}
	if !existed {
		entry.PreState = CheckpointPreAbsent
		return entry, nil, nil
	}
	var warnings []string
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
				return entry, warnings, wErr
			}
			entry.PreState = CheckpointPrePresent
			entry.BlobFile = blobName
		}
	}
	return entry, warnings, nil
}

func (s *CheckpointStore) removeRecordedCheckpoint(sessID string, turn int, slashRel, blobToUndo string) {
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
	tRoot, tErr := openCheckpointChildRoot(sRoot, strconv.Itoa(turn), false)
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

// markForeignEdit flags entry i when the file about to be written no longer
// holds the bytes kode wrote there last: a restore would drop that change.
func markForeignEdit(turnRoot *os.Root, tm turnManifest, i int, preBytes []byte, existed bool) []string {
	entry := &tm.Entries[i]
	if entry.ForeignEdit || fileState(preBytes, existed) == entry.PostSHA256 {
		return nil
	}
	entry.ForeignEdit = true
	if err := saveTurnManifest(turnRoot, tm); err != nil {
		return []string{"checkpoint: save manifest failed: " + err.Error()}
	}
	return nil
}

func (s *CheckpointStore) recordPostWrite(relPath string, postBytes []byte) {
	s.recordPost(relPath, sha256Hex(postBytes), "", postBytes)
}

// recordPost notes the state a change left relPath in, and the file its content
// was moved from, if any. content is that of a file that is there.
func (s *CheckpointStore) recordPost(relPath, state, movedFrom string, content []byte) {
	if s == nil || s.dir == "" {
		return
	}
	slashRel := normalizeCheckpointRelPath(relPath)
	if slashRel == "" {
		return
	}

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
	if tm.Entries[idx].PostSHA256 == state && movedFrom == "" {
		return
	}
	tm.Entries[idx].PostSHA256 = state
	if from := normalizeCheckpointRelPath(movedFrom); from != "" {
		tm.Entries[idx].MovedFrom = append(tm.Entries[idx].MovedFrom, from)
	}
	_ = saveTurnManifest(turnRoot, tm)
	if state != fileAbsent {
		keepWritten(sessRoot, slashRel, content)
	}
}

// turnUsage is how many snapshot bytes one turn holds under a session.
type turnUsage struct {
	turn  int
	bytes int64
}

func (e checkpointEntry) hasSnapshotBlob() bool {
	return e.PreState == CheckpointPrePresent && e.BlobFile != ""
}

// snapshotBlobBytes is the size of e's snapshot blob: the file's when it is a
// regular file on disk, else the size recorded in the manifest.
func snapshotBlobBytes(tRoot *os.Root, e checkpointEntry) int64 {
	if linfo, err := tRoot.Lstat(e.BlobFile); err == nil && linfo.Mode().IsRegular() {
		return linfo.Size()
	}
	return max(0, e.PreSize)
}

func turnSnapshotBytes(sessRoot *os.Root, turn int) int64 {
	tRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(turn), false)
	if err != nil {
		return 0
	}
	defer func() { _ = tRoot.Close() }()
	tm, err := loadTurnManifest(tRoot, turn)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range tm.Entries {
		if e.hasSnapshotBlob() {
			total += snapshotBlobBytes(tRoot, e)
		}
	}
	return total
}

// sessionTurnUsage lists the turns before currentTurn that hold snapshot bytes,
// oldest first, and the bytes the session holds in all its turns.
func sessionTurnUsage(sessRoot *os.Root, currentTurn int) ([]turnUsage, int64) {
	var usages []turnUsage
	var total int64
	for _, t := range listTurnNumbersInRoot(sessRoot) {
		tBytes := turnSnapshotBytes(sessRoot, t)
		total += tBytes
		if t < currentTurn && tBytes > 0 {
			usages = append(usages, turnUsage{turn: t, bytes: tBytes})
		}
	}
	return usages, total
}

// evictTurnSnapshots removes every snapshot blob turn holds and marks its
// entries evicted in the manifest, reporting the bytes it freed. It reports
// false when the turn held no blob or its manifest could not be saved.
func evictTurnSnapshots(sessRoot *os.Root, turn int) (int64, bool) {
	tRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(turn), false)
	if err != nil {
		return 0, false
	}
	defer func() { _ = tRoot.Close() }()
	tm, err := loadTurnManifest(tRoot, turn)
	if err != nil {
		return 0, false
	}
	var freed int64
	evicted := false
	for i := range tm.Entries {
		e := &tm.Entries[i]
		if !e.hasSnapshotBlob() {
			continue
		}
		freed += snapshotBlobBytes(tRoot, *e)
		_ = tRoot.Remove(e.BlobFile)
		e.BlobFile = ""
		e.PreState = CheckpointPreEvicted
		evicted = true
	}
	if !evicted || saveTurnManifest(tRoot, tm) != nil {
		return 0, false
	}
	return freed, true
}

func (s *CheckpointStore) ensureSessionBudgetLocked(sessRoot *os.Root, currentTurn int, needBytes int64) (bool, []int) {
	usages, total := sessionTurnUsage(sessRoot, currentTurn)
	if total+needBytes <= s.maxSessionBytes {
		return true, nil
	}

	var evicted []int
	for _, u := range usages {
		if total+needBytes <= s.maxSessionBytes {
			break
		}
		freed, ok := evictTurnSnapshots(sessRoot, u.turn)
		if !ok {
			continue
		}
		total = max(0, total-freed)
		evicted = append(evicted, u.turn)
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

// KeepTurn has MaxTurn count turn although it changed no file. The history of a
// compacted conversation no longer says how many turns came before, and the turns
// after it would otherwise be given the files of others when it is resumed.
func (s *CheckpointStore) KeepTurn(sessionID string, turn int) error {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) || turn < 1 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	baseRoot, err := openCheckpointBaseRoot(s.dir, true)
	if err != nil {
		return err
	}
	defer func() { _ = baseRoot.Close() }()
	sessRoot, err := openCheckpointChildRoot(baseRoot, sessionID, true)
	if err != nil {
		return err
	}
	defer func() { _ = sessRoot.Close() }()
	turnRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(turn), true)
	if err != nil {
		return err
	}
	return turnRoot.Close()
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

// JoinTurnsFrom gives the changes of the turns from fromTurn on to the turn before them. That
// is the last one when those have left the conversation and the files stay as they are: a
// rewind to before it, or to before an earlier one, takes their changes back too. Before the
// first turn there is none that could have them.
func (s *CheckpointStore) JoinTurnsFrom(sessionID string, fromTurn int) error {
	if fromTurn <= 1 {
		return s.DiscardTurnsFrom(sessionID, fromTurn)
	}
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sessRoot, err := openCheckpointSession(s.dir, sessionID)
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
		if err := joinTurn(sessRoot, fromTurn-1, t); err != nil {
			return err
		}
	}
	return nil
}

func openCheckpointSession(dir, sessionID string) (*os.Root, error) {
	baseRoot, err := openCheckpointBaseRoot(dir, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseRoot.Close() }()
	return openCheckpointChildRoot(baseRoot, sessionID, false)
}

// joinTurn has the turn into have changed what the later turn from has.
func joinTurn(sessRoot *os.Root, into, from int) error {
	intoRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(into), true)
	if err != nil {
		return err
	}
	defer func() { _ = intoRoot.Close() }()
	tm, err := loadTurnManifest(intoRoot, into)
	if err != nil {
		return err
	}
	fromRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(from), false)
	if err != nil {
		return err
	}
	later, err := loadTurnManifest(fromRoot, from)
	_ = fromRoot.Close()
	if err != nil {
		return err
	}
	for _, e := range later.Entries {
		i := slices.IndexFunc(tm.Entries, func(was checkpointEntry) bool { return was.RelPath == e.RelPath })
		if i >= 0 {
			was := &tm.Entries[i]
			was.ForeignEdit = chainBroken([]loadedChainEntry{{entry: *was}, {entry: e}})
			was.PostSHA256 = e.PostSHA256
			was.MovedFrom = append(was.MovedFrom, e.MovedFrom...)
			continue
		}
		if e.hasSnapshotBlob() && validBlobFilename(e.BlobFile) {
			blob := strconv.Itoa(tm.NextSeq) + ".blob"
			tm.NextSeq++
			// One that is missing is found missing by the rewind that needs it.
			_ = sessRoot.Rename(strconv.Itoa(from)+"/"+e.BlobFile, strconv.Itoa(into)+"/"+blob)
			e.BlobFile = blob
		}
		tm.Entries = append(tm.Entries, e)
	}
	if err := saveTurnManifest(intoRoot, tm); err != nil {
		return err
	}
	return removeTurnDirInRoot(sessRoot, strconv.Itoa(from))
}

// Fork gives the session to a copy of what the session from has, and the turn under way
// goes on there. from may be open in another kode, which keeps its own.
func (s *CheckpointStore) Fork(from, to string) error {
	if s == nil || s.dir == "" || !validCheckpointSessionID(from) || !validCheckpointSessionID(to) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeSession == from {
		s.activeSession = to
	}
	root, err := openCheckpointBaseRoot(s.dir, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), from, func(name string, d fs.DirEntry, err error) error {
		switch copied := to + strings.TrimPrefix(name, from); {
		case errors.Is(err, fs.ErrNotExist): // no file was changed yet
			return nil
		case err != nil:
			return err
		case d.IsDir():
			return root.MkdirAll(copied, 0o700)
		default:
			data, err := root.ReadFile(name)
			if err != nil {
				return err
			}
			return root.WriteFile(copied, data, 0o600)
		}
	})
}

// DeleteSession removes every checkpoint of sessionID and the parts of its
// conversation in the log directory (used when the session itself is deleted, so
// they cannot outlive it).
func (s *CheckpointStore) DeleteSession(sessionID string) error {
	if s == nil || s.dir == "" || !validCheckpointSessionID(sessionID) {
		return nil
	}
	return errors.Join(s.deleteConversations(sessionID), s.deleteSnapshots(sessionID))
}

func (s *CheckpointStore) deleteSnapshots(sessionID string) error {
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
	return errors.Join(removeTurnDirInRoot(baseRoot, sessionID), removeTurnDirInRoot(baseRoot, sessionID+knownSuffix))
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

// PruneSessions applies the project-wide retention: that of pruneSnapshots, and
// the parts of conversations in the log directory go with their session, or once
// they are as old as a session may get.
func (s *CheckpointStore) PruneSessions(now time.Time) ([]string, error) {
	removed, err := s.pruneSnapshots(now)
	return removed, errors.Join(err, s.pruneConversations(removed, now))
}

// pruneSnapshots applies the retention to the checkpoint
// directory: it keeps the 20 most recently touched sessions, drops any
// untouched for 30 days, and then removes the oldest sessions until the
// total is within 1 GiB. The session of the active turn is never removed.
// It returns the IDs it removed.
func (s *CheckpointStore) pruneSnapshots(now time.Time) ([]string, error) {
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
	return removed, pruneKnown(baseRoot, func(session string) bool { return slices.Contains(removed, session) }, now)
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

func normalizeCheckpointRelPath(raw string) string {
	cleaned := filepath.Clean(strings.TrimSpace(raw))
	if cleaned == "" || cleaned == "." || cleaned == ".." ||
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
