package codeindex

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/gitignore"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	// A file beyond these is never offered, so they are what a large repository has. A
	// scan of so many takes about half a second, in the background.
	defaultMaxMentionEntries = 50_000
	defaultMaxMentionVisited = 100_000
	defaultMentionWaitBudget = 250 * time.Millisecond
	defaultMentionRefreshTTL = 2 * time.Second
	// scanShare is how many times as long as a scan took the next one waits.
	scanShare = 10
)

// FileListOptions configures a lazy, bounded worktree path cache for @-mentions.
type FileListOptions struct {
	Workspace     config.WorkspacePaths
	WorkspaceRoot *os.Root
	MaxEntries    int
	MaxVisited    int
	WaitBudget    time.Duration
	RefreshTTL    time.Duration
	// OnUpdate runs after a background scan updates the cached path list.
	OnUpdate func()
}

// FileList lazily scans and caches workspace-relative file and directory paths
// (directories suffixed with "/"), respecting .gitignore, git exclude files,
// pathguard boundaries, and codeindex secret-file exclusions.
type FileList struct {
	ws         config.WorkspacePaths
	wsRoot     *os.Root
	maxEntries int
	maxVisited int
	waitBudget time.Duration
	refreshTTL time.Duration
	onUpdate   func()

	stop chan struct{}
	wg   sync.WaitGroup

	mu          sync.Mutex
	entries     []string
	hasSnapshot bool
	invalidated bool
	lastScan    time.Time
	took        time.Duration
	scanning    bool
	scanDone    chan struct{}
	closed      bool
	changes     int // how often it was invalidated
}

// NewFileList constructs a FileList without performing any filesystem I/O.
func NewFileList(opts FileListOptions) *FileList {
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxMentionEntries
	}
	maxVisited := opts.MaxVisited
	if maxVisited <= 0 {
		maxVisited = max(defaultMaxMentionVisited, maxEntries*3)
	}
	waitBudget := opts.WaitBudget
	if waitBudget == 0 {
		waitBudget = defaultMentionWaitBudget
	} else if waitBudget < 0 {
		waitBudget = 0
	}
	refreshTTL := opts.RefreshTTL
	if refreshTTL <= 0 {
		refreshTTL = defaultMentionRefreshTTL
	}
	return &FileList{
		ws:         opts.Workspace,
		wsRoot:     opts.WorkspaceRoot,
		maxEntries: maxEntries,
		maxVisited: maxVisited,
		waitBudget: waitBudget,
		refreshTTL: refreshTTL,
		onUpdate:   opts.OnUpdate,
		stop:       make(chan struct{}),
	}
}

// WarmAsync starts an asynchronous background scan if no snapshot is cached or
// the cache was invalidated. It returns immediately without blocking.
func (f *FileList) WarmAsync() {
	if f == nil || f.wsRoot == nil {
		return
	}
	f.mu.Lock()
	if !f.closed && (!f.hasSnapshot || f.invalidated) {
		_ = f.startScanLocked()
	}
	f.mu.Unlock()
}

// Invalidate marks the cached path list stale so the next lookup or WarmAsync
// refreshes it.
func (f *FileList) Invalidate() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.invalidateLocked()
	f.mu.Unlock()
}

func (f *FileList) invalidateLocked() {
	f.invalidated = true
	f.changes++
}

// Entries returns the sorted workspace file and directory list (directories end
// with "/"). On cold start or explicit invalidation it waits at most WaitBudget
// for the background scan so huge repositories never block input; TTL refreshes
// run strictly in the background while returning the existing snapshot.
func (f *FileList) Entries() []string {
	if f == nil || f.wsRoot == nil {
		return nil
	}
	f.mu.Lock()
	if f.closed {
		out := f.entries
		f.mu.Unlock()
		return out
	}

	needWait := !f.hasSnapshot || f.invalidated
	staleTTL := f.hasSnapshot && !f.invalidated && time.Since(f.lastScan) >= max(f.refreshTTL, scanShare*f.took)

	var waitCh chan struct{}
	if needWait || staleTTL {
		done := f.startScanLocked()
		if needWait && f.waitBudget > 0 {
			waitCh = done
		}
	}
	out := f.entries
	budget := f.waitBudget
	f.mu.Unlock()

	if waitCh == nil {
		return out
	}

	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-waitCh:
	case <-timer.C:
	case <-f.stop:
	}

	f.mu.Lock()
	out = f.entries
	f.mu.Unlock()
	return out
}

// Close cancels any running background scan and waits for it to finish before
// the caller closes WorkspaceRoot.
func (f *FileList) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	if !f.closed {
		f.closed = true
		close(f.stop)
	}
	f.mu.Unlock()
	f.wg.Wait()
	return nil
}

func (f *FileList) startScanLocked() chan struct{} {
	if f.scanning {
		return f.scanDone
	}
	done := make(chan struct{})
	f.scanning = true
	f.scanDone = done
	before := f.changes
	f.wg.Go(func() {
		defer crash.Recover()
		defer close(done)
		began := time.Now()
		scanned, ok := f.scanOnce()

		var notify func()
		f.mu.Lock()
		f.scanning = false
		f.scanDone = nil
		if ok && !f.closed {
			changed := !slices.Equal(f.entries, scanned)
			f.entries = scanned
			f.hasSnapshot = true
			f.invalidated = f.changes != before // the scan may have passed what changed since
			f.lastScan, f.took = time.Now(), time.Since(began)
			if changed && f.onUpdate != nil {
				notify = f.onUpdate
			}
		}
		f.mu.Unlock()

		if notify != nil {
			notify()
		}
	})
	return done
}

// mentionScan is one walk of the workspace for the mention path list: the
// guards and ignore rules it judges entries by, and the entries it collected.
type mentionScan struct {
	f       *FileList
	guards  []*pathguard.Guard
	rules   *gitignore.Stack
	entries []string
	visited int
}

func (f *FileList) scanOnce() ([]string, bool) {
	guards, err := pathguard.NewGuards(f.ws.WorktreeRoot, f.ws.HomeDir, f.ws.UserHomeDir)
	if err != nil {
		return nil, false
	}

	s := &mentionScan{
		f:      f,
		guards: guards,
		rules:  gitignore.New(f.wsRoot, config.GitExcludeRules(f.ws)),
	}
	walkErr := fs.WalkDir(f.wsRoot.FS(), ".", s.visit)
	if s.stopped() || walkErr != nil {
		return nil, false
	}
	slices.Sort(s.entries)
	return s.entries, true
}

func (s *mentionScan) stopped() bool {
	select {
	case <-s.f.stop:
		return true
	default:
		return false
	}
}

// visit is the fs.WalkDir callback: it drops what a mention cannot name and
// hands the rest to record within the visit and entry ceilings.
func (s *mentionScan) visit(slashPath string, d fs.DirEntry, err error) error {
	if s.stopped() {
		return fs.SkipAll
	}
	if err != nil {
		return skipIfDir(d)
	}
	if slashPath == "." {
		return nil
	}
	s.visited++
	if s.visited > s.f.maxVisited {
		return fs.SkipAll
	}
	if isGitMetadata(slashPath, d.Name()) {
		return skipIfDir(d)
	}

	relOS := filepath.FromSlash(slashPath)
	if (d.IsDir() || isSymlinkEntry(d)) && pathguard.CheckAll(s.guards, relOS) != nil {
		return skipIfDir(d)
	}
	return s.record(slashPath, d, relOS)
}

// record adds the entry the walk reached in the form a mention names it: a
// directory with a trailing "/" (which brings its ignore rules into force), a
// symlink by what it points at, and a plain file that is one a mention opens.
func (s *mentionScan) record(slashPath string, d fs.DirEntry, relOS string) error {
	switch {
	case d.IsDir():
		return s.recordDir(slashPath)
	case isSymlinkEntry(d):
		return s.recordSymlink(slashPath, d, relOS)
	default:
		return s.recordFile(slashPath, d)
	}
}

func (s *mentionScan) recordDir(slashPath string) error {
	if s.rules.Ignored(slashPath, true) {
		return fs.SkipDir
	}
	if err := s.add(slashPath + "/"); err != nil {
		return err
	}
	s.rules.Enter(slashPath)
	return nil
}

func (s *mentionScan) recordSymlink(slashPath string, d fs.DirEntry, relOS string) error {
	symDir, ok := classifyMentionSymlink(s.f.wsRoot, relOS)
	if !ok {
		return nil
	}
	if symDir {
		if s.rules.Ignored(slashPath, true) {
			return nil
		}
		return s.add(slashPath + "/")
	}
	if isSecretFile(d.Name()) || s.rules.Ignored(slashPath, false) {
		return nil
	}
	return s.add(slashPath)
}

func (s *mentionScan) recordFile(slashPath string, d fs.DirEntry) error {
	if isSecretFile(d.Name()) || s.rules.Ignored(slashPath, false) {
		return nil
	}
	if !regularEntry(d) {
		return nil
	}
	return s.add(slashPath)
}

// add appends one entry, ending the walk once the list is full.
func (s *mentionScan) add(entry string) error {
	if len(s.entries) >= s.f.maxEntries {
		return fs.SkipAll
	}
	s.entries = append(s.entries, entry)
	return nil
}

// skipIfDir drops the directory subtree the walk must not enter, and the
// single entry alone when it is no directory.
func skipIfDir(d fs.DirEntry) error {
	if d != nil && d.IsDir() {
		return fs.SkipDir
	}
	return nil
}

// isGitMetadata reports the repository's own metadata and the sub-agent
// worktrees, which never appear in a mention list.
func isGitMetadata(slashPath, name string) bool {
	return strings.EqualFold(name, ".git") || strings.EqualFold(slashPath, tools.WorktreesDir)
}

func isSymlinkEntry(d fs.DirEntry) bool {
	return d.Type()&fs.ModeSymlink != 0
}

// regularEntry reports whether a walked entry is a regular file: an irregular
// type has to be stat'ed to tell.
func regularEntry(d fs.DirEntry) bool {
	typ := d.Type()
	if typ.IsRegular() {
		return true
	}
	if typ != fs.ModeIrregular {
		return false
	}
	_, ok := regularFileInfo(d)
	return ok
}

func classifyMentionSymlink(root *os.Root, relOS string) (isDir, ok bool) {
	info, err := root.Stat(relOS)
	if err != nil {
		return false, false
	}
	if info.IsDir() {
		return true, true
	}
	return false, info.Mode().IsRegular()
}
