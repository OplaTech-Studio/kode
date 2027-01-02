package codeindex_test

import (
	"net/http"
	"path/filepath"
	"slices"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// deleteTree is DELETE /code/{repo_key}/{tree_id}.
func (f *strictCodeServer) deleteTree(w http.ResponseWriter, r *http.Request) {
	repoKey, treeID := r.PathValue("repo"), r.PathValue("tree")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, treeID)
	delete(f.trees, fakeTreeKey{repoKey, treeID})
	_, _ = w.Write([]byte(`{}`))
}

// The index of a worktree goes with the worktree.
func TestTheServerForgetsACheckoutThatIsGone(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeWorkers(t, repo, 2)
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
	if _, err := fx.idx.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	db, err := fx.db.DB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const key = "kode-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	gone, there := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	for root, id := range map[string]string{filepath.Join(filepath.Dir(repo), "removed"): gone, filepath.Dir(repo): there} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO codeindex_remote_trees VALUES (?, ?, ?, ?, 1);`, root, srv.URL, key, id); err != nil {
			t.Fatal(err)
		}
	}
	fx.settle(t)
	fake.mu.Lock()
	deleted := slices.Clone(fake.deleted)
	fake.mu.Unlock()
	if !slices.Equal(deleted, []string{gone}) {
		t.Errorf("deleted %v, want the one whose directory is gone", deleted)
	}
	var left int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM codeindex_remote_trees;`).Scan(&left); err != nil || left != 2 {
		t.Errorf("%d checkouts are known here, %v; want this one and the other that exists", left, err)
	}
}

// A removed worktree whose local index was purged (explicitly by PurgeWorktree
// or lazily by purgeMissingWorktrees during beginSync) must keep its remote
// tree id until dropGoneTrees deletes it on the server.
func TestServerForgetsRemovedWorktreeAfterPurgeOrMissingDir(t *testing.T) {
	t.Parallel()
	const key = "kode-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const (
		purgedID  = "11111111111111111111111111111111"
		missingID = "22222222222222222222222222222222"
	)
	fake, srv := newStrictCodeServer(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	writeWorkers(t, repo, 2)
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{repoKey: key})

	// Seed the shared state.db before the first Sync so purgeMissingWorktrees
	// runs inside beginSync on the missing checkout, while PurgeWorktree runs
	// explicitly on the purged checkout.
	db, err := fx.db.DB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO code_contents (id, rel_path, sha256, language, line_count) VALUES (1, 'a.go', 'aa', 'go', 1);`); err != nil {
		t.Fatal(err)
	}
	purgedDir := filepath.Join(base, "wt-purged")
	missingDir := filepath.Join(base, "wt-missing")
	for _, tc := range []struct {
		dir, id string
	}{
		{purgedDir, purgedID},
		{missingDir, missingID},
	} {
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO code_files (worktree_root, rel_path, content_id, byte_size, mtime_ns, inode) VALUES (?, 'a.go', 1, 10, 1, 1);`,
			tc.dir); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO codeindex_remote_trees (worktree_root, remote_url, repo_key, tree_id, in_sync) VALUES (?, ?, ?, ?, 1);`,
			tc.dir, srv.URL, key, tc.id); err != nil {
			t.Fatal(err)
		}
	}

	// Explicit purge path (e.g. removing a sub-agent worktree).
	if err := codeindex.NewStore(fx.db).PurgeWorktree(t.Context(), purgedDir); err != nil {
		t.Fatal(err)
	}
	// Trigger Sync (which runs purgeMissingWorktrees on missingDir) + RemoteSyncer (dropGoneTrees).
	fx.settle(t)

	fake.mu.Lock()
	deleted := slices.Clone(fake.deleted)
	fake.mu.Unlock()
	slices.Sort(deleted)
	if want := []string{purgedID, missingID}; !slices.Equal(deleted, want) {
		t.Fatalf("deleted remote trees = %v, want %v", deleted, want)
	}
	var left int
	if err := db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM codeindex_remote_trees WHERE worktree_root IN (?, ?);`,
		purgedDir, missingDir).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d gone remote tree rows still left (%v), want 0 after server DELETE", left, err)
	}
	// Verify local files of both gone worktrees were purged too.
	var filesLeft int
	if err := db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM code_files WHERE worktree_root IN (?, ?);`,
		purgedDir, missingDir).Scan(&filesLeft); err != nil || filesLeft != 0 {
		t.Errorf("%d gone code_files rows left (%v), want 0", filesLeft, err)
	}
}
