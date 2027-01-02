package tools

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// RestoreAction describes the workspace operation needed to revert a file.
type RestoreAction string

const (
	RestoreActionUpdate RestoreAction = "restore"
	RestoreActionDelete RestoreAction = "delete"
	RestoreActionCreate RestoreAction = "create"
)

// modifiedOutsideReason is the refusal of a restore whose file is no longer
// what kode's own file tools last wrote.
const modifiedOutsideReason = "modified outside kode's file tools"

// RestoreFilePlan describes the planned restoration (or refusal reason) for one file.
type RestoreFilePlan struct {
	RelPath    string
	Action     RestoreAction
	Added      int
	Removed    int
	ModeChange string
	Restorable bool
	Reason     string
	// Keeps says that others have changed the file since, and that their lines stay.
	Keeps bool

	cleanRel     string
	trackerKey   string
	preBytes     []byte // what it gets
	before       []byte // what it was before kode changed it: the same, but for one with Keeps
	preMode      os.FileMode
	expectedDisk string // the fileState the plan was made for
	movedGroup   string // the same for files that moves connect, see blockMovedTogether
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
		r.fsState.saveKnown()
	}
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
	blobLimit := max(maxFileBytes, s.maxFileBytes)
	for _, t := range turns {
		if t < fromTurn {
			continue
		}
		tRoot, err := openCheckpointChildRoot(sessRoot, strconv.Itoa(t), false)
		if err != nil {
			return nil, fmt.Errorf("open turn %d checkpoint: %w", t, err)
		}
		err = loadTurnChains(tRoot, t, chains, blobLimit)
		_ = tRoot.Close()
		if err != nil {
			return nil, fmt.Errorf("read turn %d manifest: %w", t, err)
		}
	}
	return chains, nil
}

func loadTurnChains(tRoot *os.Root, turn int, chains map[string][]loadedChainEntry, blobLimit int64) error {
	tm, err := loadTurnManifest(tRoot, turn)
	if err != nil {
		return err
	}
	for _, e := range tm.Entries {
		slashRel := normalizeCheckpointRelPath(e.RelPath)
		if slashRel == "" {
			continue
		}
		e.RelPath = slashRel
		item := loadedChainEntry{turn: turn, entry: e}
		if len(chains[slashRel]) == 0 && e.PreState == CheckpointPrePresent {
			item.preBytes, item.blobErr = readChainSnapshot(tRoot, e.BlobFile, e.PreSHA256, blobLimit)
		}
		chains[slashRel] = append(chains[slashRel], item)
	}
	return nil
}

func readChainSnapshot(tRoot *os.Root, blobFile, wantSHA string, maxBytes int64) ([]byte, string) {
	if blobFile == "" || !validBlobFilename(blobFile) {
		return nil, "checkpoint snapshot missing"
	}
	raw, err := readRegularInRoot(tRoot, blobFile, maxBytes)
	switch {
	case err != nil:
		return nil, "checkpoint snapshot unreadable: " + err.Error()
	case wantSHA != "" && sha256Hex(raw) != wantSHA:
		return nil, "checkpoint snapshot digest mismatch"
	default:
		return raw, ""
	}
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
		fp, keep := st.planSingleFileRestore(sessionID, slashRel, chains[slashRel])
		if keep {
			plan.Files = append(plan.Files, fp)
		}
	}
	blockMovedTogether(plan.Files, chains)
	return plan, nil
}

// blockMovedTogether keeps a rewind from losing a moved file: it removes the
// file from where it went only if it can put it back where it was. Files that
// moves connect are restored together or not at all.
func blockMovedTogether(files []RestoreFilePlan, chains map[string][]loadedChainEntry) {
	joined := make(map[string]string)
	group := func(p string) string {
		for joined[p] != "" {
			p = joined[p]
		}
		return p
	}
	for to, chain := range chains {
		for _, link := range chain {
			for _, from := range link.entry.MovedFrom {
				if a, b := group(from), group(to); a != b {
					joined[a] = b
				}
			}
		}
	}
	lost := make(map[string]string)
	for i := range files {
		files[i].movedGroup = group(files[i].RelPath)
		if !files[i].Restorable {
			lost[files[i].movedGroup] = files[i].RelPath
		}
	}
	for i := range files {
		if first := lost[files[i].movedGroup]; files[i].Restorable && first != "" {
			files[i].Restorable, files[i].Reason = false, movedTogetherReason(first)
		}
	}
}

func movedTogetherReason(other string) string {
	return "moved from or to " + other + ", which is not restorable"
}

func (s *sharedFSState) planSingleFileRestore(sessionID, slashRel string, chain []loadedChainEntry) (RestoreFilePlan, bool) {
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
	if fp.Reason = earliest.missing(); fp.Reason != "" {
		return fp, true
	}

	// 3. Check chain continuity inside and across turns (detecting intermediate shell edits).
	if chainBroken(chain) {
		fp.Reason = modifiedOutsideReason
		return fp, true
	}

	// 4. Read current workspace file and compare against kode's last recorded PostSHA256.
	diskBytes, diskPerm, diskExists, readOut := s.readForWrite(cleanRel)
	if readOut != nil {
		fp.Reason = readOut.Content
		return fp, true
	}
	if earliest.entry.PreState == CheckpointPreAbsent && !diskExists {
		// Already absent on disk; nothing to remove.
		return fp, false
	}
	fp.expectedDisk = fileState(diskBytes, diskExists)
	fp.before = earliest.preBytes
	if fp.expectedDisk != latest.entry.PostSHA256 {
		fp.Reason = modifiedOutsideReason
		if !diskExists {
			fp.Reason = "deleted outside kode's file tools"
			return fp, true
		}
		without, err := s.checkpoints.withoutKode(sessionID, slashRel, chain, diskBytes)
		if err != nil {
			return fp, true
		}
		fp.Reason, fp.Keeps, fp.Restorable = "", true, true
		fp.Action, fp.preBytes, fp.preMode = RestoreActionUpdate, without, diskPerm.Perm()
		fp.Added, fp.Removed = countLineDelta(string(diskBytes), string(without))
		return fp, !bytes.Equal(without, diskBytes)
	}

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
	sameMode := !diskExists || diskPerm.Perm() == wantPerm
	if diskExists && sameMode && bytes.Equal(diskBytes, earliest.preBytes) {
		return fp, false
	}

	fp.Action = RestoreActionUpdate
	if !diskExists {
		fp.Action = RestoreActionCreate
	}
	fp.Added, fp.Removed = countLineDelta(string(diskBytes), string(earliest.preBytes))
	if !sameMode {
		fp.ModeChange = fmt.Sprintf("%04o -> %04o", diskPerm.Perm(), wantPerm)
	}
	fp.preBytes = earliest.preBytes
	fp.preMode = wantPerm
	fp.Restorable = true
	return fp, true
}

// missing says why the content before the change is not known, or "".
func (e loadedChainEntry) missing() string {
	switch e.entry.PreState {
	case CheckpointPreEvicted:
		return "checkpoint evicted (session size limit)"
	case CheckpointPreSkippedLarge:
		return "file exceeded checkpoint size limit"
	case CheckpointPrePresent:
		return e.blobErr
	case CheckpointPreAbsent:
		return ""
	}
	return "unknown checkpoint state"
}

// chainBroken reports whether anything but kode's file tools changed the file
// between two of its writes, inside one turn or from one turn to the next.
func chainBroken(chain []loadedChainEntry) bool {
	for k, link := range chain {
		if link.entry.ForeignEdit {
			return true
		}
		if k == 0 {
			continue
		}
		prev := chain[k-1].entry
		if prev.PostSHA256 == "" ||
			(link.entry.PreState == CheckpointPreAbsent) != (prev.PostSHA256 == fileAbsent) ||
			(link.entry.PreSHA256 != "" && link.entry.PreSHA256 != prev.PostSHA256) {
			return true
		}
	}
	return false
}

func (s *sharedFSState) checkRestoreTargetSafety(cleanRel string) string {
	name, ok := s.fileName(cleanRel)
	if !ok && filepath.IsAbs(cleanRel) {
		return "its directory is not added to this session (--add-dir)"
	}
	if !ok || name != cleanRel || s.isWholeDir(name) {
		return "path escapes workspace root"
	}
	if denied := s.checkWritable(cleanRel); denied != nil {
		return denied.Content
	}
	root, below := s.at(cleanRel)
	segments := strings.Split(below, string(filepath.Separator))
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
		linfo, err := root.Lstat(cur)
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
	applied, err := st.restoreFiles(ctx, plan, &out)
	switch {
	case st.checkpoints == nil:
	case err == nil && clearTurns:
		_ = st.checkpoints.DiscardTurnsFrom(plan.SessionID, plan.FromTurn)
	case len(applied) > 0: // also when it was stopped: the next look at them would take what is here now for the work of others
		_ = st.checkpoints.clearRestoredPathsFrom(plan.SessionID, plan.FromTurn, applied)
	}
	return out, err
}

// restoreFiles puts the files of plan back and returns the paths of those that are, with an
// error too.
func (s *sharedFSState) restoreFiles(ctx context.Context, plan RestorePlan, out *RestoreOutcome) (applied []string, err error) {
	// A moved file is put back before it is removed from where it went.
	files := slices.Clone(plan.Files)
	slices.SortStableFunc(files, func(a, b RestoreFilePlan) int {
		return cmp.Compare(removalLast(a), removalLast(b))
	})
	skippedGroups := make(map[string]string)
	for _, fp := range files {
		if err := ctx.Err(); err != nil {
			return applied, err
		}
		if !fp.Restorable {
			out.Skipped = append(out.Skipped, fp)
			continue
		}
		var skipReason string
		if first := skippedGroups[fp.movedGroup]; first != "" {
			skipReason = movedTogetherReason(first)
		} else {
			var err error
			if skipReason, err = s.applySingleFileRestore(ctx, fp); err != nil {
				return applied, err
			}
		}
		if skipReason != "" {
			skipped := fp
			skipped.Restorable = false
			skipped.Reason = skipReason
			out.Skipped = append(out.Skipped, skipped)
			skippedGroups[fp.movedGroup] = fp.RelPath
			continue
		}
		applied = append(applied, fp.RelPath)
		if fp.Action != RestoreActionDelete {
			s.checkpoints.inSession(plan.SessionID, func(sessRoot *os.Root) { keepWritten(sessRoot, fp.RelPath, fp.before) })
		}
		if fp.Action == RestoreActionDelete {
			out.Deleted = append(out.Deleted, fp.RelPath)
		} else {
			out.Restored = append(out.Restored, fp.RelPath)
		}
	}
	return applied, nil
}

func removalLast(fp RestoreFilePlan) int {
	if fp.Action == RestoreActionDelete {
		return 1
	}
	return 0
}

func (s *sharedFSState) applySingleFileRestore(ctx context.Context, fp RestoreFilePlan) (skipReason string, err error) {
	unlock, lockErr := s.lockForChange(ctx, fp.trackerKey)
	if lockErr != nil {
		return "", lockErr
	}
	defer unlock()

	if reason := s.checkRestoreTargetSafety(fp.cleanRel); reason != "" {
		return reason, nil
	}

	diskBytes, _, diskExists, readOut := s.readForWrite(fp.cleanRel)
	if readOut != nil {
		return readOut.Content, nil
	}
	if fileState(diskBytes, diskExists) != fp.expectedDisk {
		return modifiedOutsideReason, nil
	}

	// Open the parent chain without following symlinks right before the
	// write, so a parent swapped for a symlink after the checks above is
	// refused instead of redirecting the write.
	create := fp.Action != RestoreActionDelete && !diskExists
	root, below := s.at(fp.cleanRel)
	parent, pErr := openRestoreParent(root, filepath.Dir(below), create)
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
