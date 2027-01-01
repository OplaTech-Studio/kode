package codeindex_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

func readOutlineTool(t *testing.T, idx *codeindex.Indexer) tools.Tool {
	t.Helper()
	return indexTool(t, idx, "read_outline")
}

func indexTool(t *testing.T, idx *codeindex.Indexer, name string) tools.Tool {
	t.Helper()
	list, err := codeindex.NewProvider(idx, nil).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range list {
		if tl.Spec().Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func writeRepoFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func runOutline(t *testing.T, tl tools.Tool, path string) tools.CallOutput {
	t.Helper()
	out, err := tl.Execute(context.Background(), mustRawJSON(t, map[string]any{"path": path}))
	if err != nil {
		t.Fatalf("read_outline %s: %v", path, err)
	}
	return out
}

func TestReadOutlineDirectorySkipsHardLinkIntoKodeHome(t *testing.T) {
	t.Parallel()
	ws, idx := setupTestIndexer(t, nil, nil, nil)

	secret := filepath.Join(ws.HomeDir, "MEMORY.md")
	if err := os.WriteFile(secret, []byte("# PrivateMemoryHeading\n\nsecret notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, ws.WorktreeRoot, "notes/readme.md", "# PublicHeading\n")
	if err := os.Link(secret, filepath.Join(ws.WorktreeRoot, "notes", "mem.md")); err != nil {
		t.Fatal(err)
	}

	tl := readOutlineTool(t, idx)
	for _, dir := range []string{"notes", "."} {
		out := runOutline(t, tl, dir)
		if out.IsError || !strings.Contains(out.Content, "PublicHeading") {
			t.Fatalf("read_outline %s: %+v", dir, out)
		}
		if strings.Contains(out.Content, "PrivateMemoryHeading") {
			t.Fatalf("directory outline %s read a hard link into kode home:\n%s", dir, out.Content)
		}
	}
}

func TestReadOutlineAcceptsAbsolutePathThroughSymlinkAlias(t *testing.T) {
	t.Parallel()
	ws, idx := setupTestIndexer(t, nil, nil, nil)
	writeRepoFile(t, ws.WorktreeRoot, "pkg/a.go", "package pkg\n\nfunc AliasedFunc() {}\n")

	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(ws.WorktreeRoot), alias); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(alias, filepath.Base(ws.WorktreeRoot), "pkg", "a.go")

	out := runOutline(t, readOutlineTool(t, idx), abs)
	if out.IsError || !strings.Contains(out.Content, "AliasedFunc") {
		t.Fatalf("read_outline via alias %s: %+v", abs, out)
	}
}

func TestReadOutlineFollowsDirectorySymlinkInsideWorktree(t *testing.T) {
	t.Parallel()
	ws, idx := setupTestIndexer(t, nil, nil, nil)
	writeRepoFile(t, ws.WorktreeRoot, "internal/svc/handler.go", "package svc\n\nfunc ServeLinked() {}\n")
	if err := os.Symlink(filepath.Join("internal", "svc"), filepath.Join(ws.WorktreeRoot, "svclink")); err != nil {
		t.Fatal(err)
	}

	out := runOutline(t, readOutlineTool(t, idx), "svclink")
	if out.IsError || !strings.Contains(out.Content, "handler.go") || !strings.Contains(out.Content, "ServeLinked") {
		t.Fatalf("read_outline through a directory symlink: %+v", out)
	}
}

func TestReadOutlineCapsLargeOutline(t *testing.T) {
	t.Parallel()
	ws, idx := setupTestIndexer(t, nil, nil, nil)
	var sb strings.Builder
	sb.WriteString("package big\n\n")
	for i := range 6000 {
		_, _ = fmt.Fprintf(&sb, "func GeneratedFunction%05d() {}\n", i)
	}
	writeRepoFile(t, ws.WorktreeRoot, "big/gen.go", sb.String())

	out := runOutline(t, readOutlineTool(t, idx), "big/gen.go")
	if out.IsError {
		t.Fatalf("read_outline: %+v", out)
	}
	if len(out.Content) > 32*1024+256 {
		t.Fatalf("outline is %d bytes, want it capped near 32 KB", len(out.Content))
	}
	if !strings.Contains(out.Content, "truncated") {
		t.Fatalf("capped outline has no truncation note:\n...%s", out.Content[max(0, len(out.Content)-300):])
	}
}

// Behind the files that kode looks through a directory is not empty.
func TestReadOutlineSaysWhatItDidNotLookThrough(t *testing.T) {
	t.Parallel()
	ws, idx := setupTestIndexer(t, nil, nil, nil)
	writeRepoFile(t, ws.WorktreeRoot, "a/one.go", "package a\n")
	writeRepoFile(t, ws.WorktreeRoot, "z/last.go", "package z\n")
	codeindex.SetMaxFiles(idx, 1)
	tl := readOutlineTool(t, idx)
	// An error of the tool itself, not one in its answer, would end the turn.
	for _, path := range []string{"z", "a", "."} {
		if out := runOutline(t, tl, path); !strings.Contains(out.Content, "more than the 1 files that kode looks through") {
			t.Errorf("%s: %+v", path, out)
		}
	}
}

// A search that finds nothing in a source file it never opened says which one that is.
func TestWhatIsNotLookedThroughIsNamed(t *testing.T) {
	t.Parallel()
	ws, idx := setupTestIndexer(t, nil, nil, nil)
	writeRepoFile(t, ws.WorktreeRoot, "gen/big.go", "package gen\n\nfunc DeepInside() {}\n"+strings.Repeat("// filler\n", 110_000))
	writeRepoFile(t, ws.WorktreeRoot, "gen/data.csv", strings.Repeat("1,2,3\n", 200_000))
	writeRepoFile(t, ws.WorktreeRoot, "app/main.go", "package app\n")
	writeRepoFile(t, ws.WorktreeRoot, "shut/in.go", "package shut\n")
	shut := filepath.Join(ws.WorktreeRoot, "shut")
	if err := os.Chmod(shut, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shut, 0o755) })
	const big, closed = "gen/big.go (over 1 MiB)", "shut (unreadable)"
	_, readErr := os.ReadDir(shut) // root reads it
	for path, want := range map[string][]string{".": {big, closed}, "gen": {big}, "app": nil, "shut": {closed}} {
		if readErr == nil {
			want = slices.DeleteFunc(slices.Clone(want), func(s string) bool { return s == closed })
		}
		found, err := indexTool(t, idx, "semantic_search").Execute(t.Context(), mustRawJSON(t, map[string]any{"query": "DeepInside", "path": path}))
		if err != nil {
			t.Fatal(err)
		}
		for tool, said := range map[string]string{"semantic_search": found.Content, "read_outline": runOutline(t, readOutlineTool(t, idx), path).Content} {
			if strings.Contains(said, "not looked through") != (len(want) > 0) || strings.Contains(said, "data.csv (") {
				t.Errorf("%s of %s: %s", tool, path, said)
			}
			for _, w := range want {
				if !strings.Contains(said, w) {
					t.Errorf("%s of %s does not name %s: %s", tool, path, w, said)
				}
			}
		}
	}
}
