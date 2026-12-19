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
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	defaultMaxMentionEntries = 10_000
	defaultMaxMentionVisited = 25_000
	defaultMentionWaitBudget = 250 * time.Millisecond
	defaultMentionRefreshTTL = 2 * time.Second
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
	scanning    bool
	scanDone    chan struct{}
	closed      bool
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
	f.invalidated = true
	f.mu.Unlock()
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
	staleTTL := f.hasSnapshot && !f.invalidated && time.Since(f.lastScan) >= f.refreshTTL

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
	f.wg.Go(func() {
		defer crash.Recover()
		defer close(done)
		scanned, ok := f.scanOnce()

		var notify func()
		f.mu.Lock()
		f.scanning = false
		f.scanDone = nil
		if ok && !f.closed {
			changed := !slices.Equal(f.entries, scanned)
			f.entries = scanned
			f.hasSnapshot = true
			f.invalidated = false
			f.lastScan = time.Now()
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

func (f *FileList) scanOnce() ([]string, bool) {
	guards, err := pathguard.NewGuards(f.ws.WorktreeRoot, f.ws.HomeDir, f.ws.UserHomeDir)
	if err != nil {
		return nil, false
	}

	var baseRules []gitignoreRule
	for _, text := range config.GitExcludeRules(f.ws) {
		baseRules = append(baseRules, parseGitignore(text)...)
	}

	var stack []gitignoreLayer
	if len(baseRules) > 0 {
		stack = append(stack, gitignoreLayer{baseDir: "", rules: baseRules})
	}
	if rootRules := loadGitignoreRules(f.wsRoot, ".gitignore"); len(rootRules) > 0 {
		stack = append(stack, gitignoreLayer{baseDir: "", rules: rootRules})
	}

	var entries []string
	visited := 0
	walkErr := fs.WalkDir(f.wsRoot.FS(), ".", func(slashPath string, d fs.DirEntry, err error) error {
		select {
		case <-f.stop:
			return fs.SkipAll
		default:
		}
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if slashPath == "." {
			return nil
		}
		visited++
		if visited > f.maxVisited {
			return fs.SkipAll
		}

		for len(stack) > 0 && stack[len(stack)-1].baseDir != "" {
			layerDir := stack[len(stack)-1].baseDir
			if slashPath != layerDir && !strings.HasPrefix(slashPath, layerDir+"/") {
				stack = stack[:len(stack)-1]
				continue
			}
			break
		}

		isDir := d.IsDir()
		name := d.Name()
		if strings.EqualFold(name, ".git") || strings.EqualFold(slashPath, tools.WorktreesDir) {
			if isDir {
				return fs.SkipDir
			}
			return nil
		}

		relOS := filepath.FromSlash(slashPath)
		isSymlink := d.Type()&fs.ModeSymlink != 0
		if (isDir || isSymlink) && pathguard.CheckAll(guards, relOS) != nil {
			if isDir {
				return fs.SkipDir
			}
			return nil
		}

		if isDir {
			if isIgnoredByStack(stack, slashPath, true) {
				return fs.SkipDir
			}
			if len(entries) >= f.maxEntries {
				return fs.SkipAll
			}
			entries = append(entries, slashPath+"/")
			if rules := loadGitignoreRules(f.wsRoot, filepath.Join(relOS, ".gitignore")); len(rules) > 0 {
				stack = append(stack, gitignoreLayer{baseDir: slashPath, rules: rules})
			}
			return nil
		}

		if isSymlink {
			symDir, ok := classifyMentionSymlink(f.wsRoot, relOS)
			if !ok {
				return nil
			}
			if symDir {
				if isIgnoredByStack(stack, slashPath, true) {
					return nil
				}
				if len(entries) >= f.maxEntries {
					return fs.SkipAll
				}
				entries = append(entries, slashPath+"/")
				return nil
			}
			if isSecretFile(name) || isIgnoredByStack(stack, slashPath, false) {
				return nil
			}
			if len(entries) >= f.maxEntries {
				return fs.SkipAll
			}
			entries = append(entries, slashPath)
			return nil
		}

		if isSecretFile(name) || isIgnoredByStack(stack, slashPath, false) {
			return nil
		}
		typ := d.Type()
		if !typ.IsRegular() {
			if typ != fs.ModeIrregular {
				return nil
			}
			if _, ok := regularFileInfo(f.wsRoot, relOS, d, false); !ok {
				return nil
			}
		}
		if len(entries) >= f.maxEntries {
			return fs.SkipAll
		}
		entries = append(entries, slashPath)
		return nil
	})
	select {
	case <-f.stop:
		return nil, false
	default:
	}
	if walkErr != nil {
		return nil, false
	}
	slices.Sort(entries)
	return entries, true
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
