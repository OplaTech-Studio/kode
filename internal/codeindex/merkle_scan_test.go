package codeindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

func TestCountLinesBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"", 0},
		{"a", 1},
		{"a\n", 1},
		{"a\nb", 2},
	} {
		if got := countLinesBytes([]byte(tc.in)); got != tc.want {
			t.Errorf("countLinesBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestReadAndHashFileSkipsMissingBinaryAndOversizedFiles(t *testing.T) {
	t.Parallel()

	wt := t.TempDir()
	files := map[string][]byte{
		"ok.go":     []byte("package ok"),
		"empty.go":  nil,
		"bin.go":    []byte("package b\x00inary"),
		"big.go":    []byte(strings.Repeat("a", 64)),
		"trail.txt": []byte("line\n"),
	}
	for rel, body := range files {
		if err := os.WriteFile(filepath.Join(wt, rel), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	g, err := pathguard.New(wt, filepath.Join(t.TempDir(), "home", ".kode"))
	if err != nil {
		t.Fatal(err)
	}
	guards := []*pathguard.Guard{g}

	if err := os.Symlink("ok.go", filepath.Join(wt, "since.go")); err != nil { // the walk lists no link
		t.Fatal(err)
	}
	if _, data, ok := readAndHashFile(root, guards, "since.go", 1<<20); ok {
		t.Errorf("what has become a link since is read: %q", data)
	}

	sf, data, ok := readAndHashFile(root, guards, "ok.go", 1<<20)
	if !ok || string(data) != "package ok" || sf.LineCount != 1 || sf.Language != "go" {
		t.Fatalf("readAndHashFile(ok.go) = (%+v, %q, %v)", sf, data, ok)
	}
	if _, data, ok := readAndHashFile(root, guards, "empty.go", 1<<20); !ok || len(data) != 0 {
		t.Errorf("empty.go read = %q, %v; want empty file accepted", data, ok)
	}
	if _, _, ok := readAndHashFile(root, guards, "bin.go", 1<<20); ok {
		t.Error("binary file with NUL was accepted")
	}
	if _, _, ok := readAndHashFile(root, guards, "big.go", 8); ok {
		t.Error("oversized file was accepted")
	}
	if _, _, ok := readAndHashFile(root, guards, "missing.go", 1<<20); ok {
		t.Error("missing file was accepted")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readFilesParallel(ctx, root, guards, []string{"ok.go", "trail.txt"}, 1<<20); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled readFilesParallel error = %v, want context.Canceled", err)
	}
	hashed, err := readFilesParallel(context.Background(), root, guards, []string{"trail.txt", "ok.go", "bin.go"}, 1<<20)
	if err != nil || len(hashed) != 2 || hashed[0].file.RelPath != "ok.go" || hashed[1].file.RelPath != "trail.txt" {
		t.Fatalf("readFilesParallel = %+v, %v", hashed, err)
	}
}

func TestSourceStampsFiltersMatchesAndReportsBadRoots(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	wt := filepath.Join(base, "repo")
	home := filepath.Join(base, "home")
	for _, dir := range []string{filepath.Join(wt, "nested"), filepath.Join(home, ".kode")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for rel, body := range map[string]string{
		"a.go":        "package a\n",
		"nested/b.go": "package b\n",
		"ignored.go":  "package ignored\n",
		"readme.txt":  "text\n",
		".gitignore":  "ignored.go\n",
	} {
		if err := os.WriteFile(filepath.Join(wt, filepath.FromSlash(rel)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	ws := config.WorkspacePaths{WorktreeRoot: wt, HomeDir: filepath.Join(home, ".kode"), UserHomeDir: home}
	stamps, err := SourceStamps(context.Background(), ws, root, func(rel string) bool { return strings.HasSuffix(rel, ".go") })
	if err != nil {
		t.Fatalf("SourceStamps: %v", err)
	}
	keys := mapKeys(stamps)
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"a.go", "nested/b.go"}) {
		t.Fatalf("SourceStamps keys = %v, want the two non-ignored Go files", keys)
	}
	if stamps["a.go"] == (FileStamp{}) {
		t.Error("stamp of a.go is zero")
	}

	missing := ws
	missing.WorktreeRoot = filepath.Join(base, "absent")
	if _, err := SourceStamps(context.Background(), missing, root, func(string) bool { return true }); err == nil {
		t.Error("SourceStamps with a missing worktree succeeded")
	}
}

func TestSourceStampsDetectsSameSizeSameMtimeEditWithinRacyWindow(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	wt := filepath.Join(base, "repo")
	home := filepath.Join(base, "home")
	for _, dir := range []string{wt, filepath.Join(home, ".kode")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	filePath := filepath.Join(wt, "a.go")
	if err := os.WriteFile(filePath, []byte("package a\n\nconst V = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	mt := info.ModTime()

	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	ws := config.WorkspacePaths{WorktreeRoot: wt, HomeDir: filepath.Join(home, ".kode"), UserHomeDir: home}
	onlyGo := func(rel string) bool { return strings.HasSuffix(rel, ".go") }

	stamps1, err := SourceStamps(context.Background(), ws, root, onlyGo)
	if err != nil {
		t.Fatalf("SourceStamps 1: %v", err)
	}
	// Unmodified file within the racy window produces an equal stamp.
	stamps1Again, err := SourceStamps(context.Background(), ws, root, onlyGo)
	if err != nil {
		t.Fatalf("SourceStamps 1 again: %v", err)
	}
	if stamps1["a.go"] != stamps1Again["a.go"] {
		t.Fatalf("unmodified recent file changed stamp: %+v != %+v", stamps1["a.go"], stamps1Again["a.go"])
	}

	// Overwrite in-place with the exact same byte length, inode and mtime.
	if err := os.WriteFile(filePath, []byte("package a\n\nconst V = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filePath, mt, mt); err != nil {
		t.Fatal(err)
	}
	stamps2, err := SourceStamps(context.Background(), ws, root, onlyGo)
	if err != nil {
		t.Fatalf("SourceStamps 2: %v", err)
	}
	if stamps1["a.go"] == stamps2["a.go"] {
		t.Fatalf("SourceStamps missed same-size same-mtime edit within racy window: %+v", stamps2["a.go"])
	}

	// Once the mtime ages past racyMtimeWindow, it still differs from the racy stamp
	// and then stabilizes across subsequent checks.
	oldTime := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(filePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	stampsOld1, err := SourceStamps(context.Background(), ws, root, onlyGo)
	if err != nil {
		t.Fatalf("SourceStamps old 1: %v", err)
	}
	stampsOld2, err := SourceStamps(context.Background(), ws, root, onlyGo)
	if err != nil {
		t.Fatalf("SourceStamps old 2: %v", err)
	}
	if stampsOld1["a.go"] != stampsOld2["a.go"] {
		t.Fatalf("aged file stamp did not stabilize: %+v != %+v", stampsOld1["a.go"], stampsOld2["a.go"])
	}
}

func mapKeys[K comparable, V any](m map[K]V) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
