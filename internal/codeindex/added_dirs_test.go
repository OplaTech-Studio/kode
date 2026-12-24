package codeindex_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
)

// An added directory has an index of its own: its files are named absolutely,
// its deny rules hold, and a search without a path stays in the worktree.
func TestIndexToolsInAnAddedDirectory(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, lib := filepath.Join(base, "repo"), filepath.Join(base, "lib")
	writeTree(t, work, map[string]string{"main.go": "package main\n\nfunc OkapiHere() {}\n"})
	writeTree(t, lib, map[string]string{
		"pkg/lib.go":      "package pkg\n\nfunc OkapiThere() {}\n",
		"secrets/keys.go": "package secrets\n\nfunc OkapiVault() {}\n",
	})
	writeTree(t, filepath.Join(base, "outside"), map[string]string{"x.go": "package x\n\nfunc OkapiOutside() {}\n"})
	for at, target := range map[string]string{"repo/into": "../lib", "lib/out": "../outside"} {
		if err := os.Symlink(target, filepath.Join(base, at)); err != nil {
			t.Fatal(err)
		}
	}
	auth, err := agent.NewAuthorizer(agent.AuthorizerOptions{
		Config:       config.PermissionsConfig{DefaultMode: "auto", DenyPaths: []string{"secrets/**"}},
		WorktreeRoot: work, AddedDirs: []string{lib}, HomeKodeDir: filepath.Join(base, "home"), SandboxAvailable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore(t)
	added, _ := newTestIndexer(t, store, lib, codeindex.IndexerOptions{Authorizer: auth})
	idx, _ := newTestIndexer(t, store, work, codeindex.IndexerOptions{Authorizer: auth, Added: []*codeindex.Indexer{added}})
	list, err := codeindex.NewProvider(idx, nil).Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	outline, search := list[0], list[1]

	there := filepath.Join(lib, "pkg", "lib.go")
	for _, path := range []string{there, "../lib/pkg/lib.go", lib, filepath.Join(lib, "pkg") + "/", "../lib"} {
		out := runOutline(t, outline, path)
		if out.IsError || !strings.Contains(out.Content, there) || !strings.Contains(out.Content, "OkapiThere") || strings.Contains(out.Content, "Vault") {
			t.Errorf("outline of %s: %+v", path, out)
		}
	}
	for _, path := range []string{filepath.Join(lib, "secrets", "keys.go"), "../lib/secrets", filepath.Join(lib, "out", "x.go"), "../outside/x.go", lib + "/../outside/x.go", lib + "-other/x.go"} {
		if out := runOutline(t, outline, path); !out.IsError || strings.Contains(out.Content, "Okapi") {
			t.Errorf("outline of %s: %+v", path, out)
		}
	}

	for path, want := range map[string]string{"": "OkapiHere", ".": "OkapiHere", lib: "OkapiThere", "../lib/pkg": "OkapiThere", filepath.Join(work, "main.go"): "OkapiHere"} {
		out, err := search.Execute(context.Background(), mustRawJSON(t, map[string]any{"query": "okapi", "path": path}))
		if err != nil || out.IsError {
			t.Fatalf("search in %q: %+v, %v", path, out, err)
		}
		for _, name := range []string{"OkapiHere", "OkapiThere", "OkapiVault", "OkapiOutside"} {
			if strings.Contains(out.Content, name) != (name == want) {
				t.Errorf("search in %q finds or misses %s:\n%s", path, name, out.Content)
			}
		}
		if want == "OkapiThere" && !strings.Contains(out.Content, there+":") {
			t.Errorf("search in %q does not name the file absolutely:\n%s", path, out.Content)
		}
	}
	if got := indexedPaths(t, store, lib); !slices.Equal(got, []string{"pkg/lib.go"}) {
		t.Errorf("the index of the added directory holds %q", got)
	}
}
