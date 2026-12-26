package codeindex_test

import (
	"net/http"
	"path/filepath"
	"slices"
	"testing"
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
