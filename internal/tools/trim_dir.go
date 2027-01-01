package tools

import (
	"io/fs"
	"os"
	"slices"
	"time"
)

// DirLimit is how much may stay in a directory that nobody tidies up.
type DirLimit struct {
	Most  int64         // bytes; when there are more, a quarter of them goes
	Young time.Duration // what was written or used so recently stays
	// Full is the size from which on young files go too, 0 for never.
	Full int64
	// Last says which files go only when none of the others is left; nil for none.
	Last func(name string) bool
}

// TrimDir removes the files of dir, and of the directories in it, that were not used for
// the longest time, when they take more than limit allows.
func TrimDir(dir string, limit DirLimit, now time.Time) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return // nothing was written yet
	}
	defer func() { _ = root.Close() }()
	type entry struct {
		name string
		last bool
		size int64
		used time.Time
	}
	var entries []entry
	var total int64
	_ = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, _ error) error { // what cannot be read is left
		if d == nil || !d.Type().IsRegular() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			entries = append(entries, entry{name, limit.Last != nil && limit.Last(name), info.Size(), info.ModTime()})
			total += info.Size()
		}
		return nil
	})
	if total <= limit.Most {
		return
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if a.last != b.last {
			return map[bool]int{true: 1, false: -1}[a.last]
		}
		return a.used.Compare(b.used)
	})
	for _, e := range entries {
		if total <= limit.Most/4*3 {
			return
		}
		if now.Sub(e.used) < limit.Young && (limit.Full == 0 || total <= limit.Full) {
			return // as are the others, and it is not the turn of those that go last
		}
		if root.Remove(e.name) == nil {
			total -= e.size
		}
	}
}
