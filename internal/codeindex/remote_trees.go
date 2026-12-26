package codeindex

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"

	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// dropGoneTrees removes from the server the checkouts of the repository that do
// not exist on this machine any more, such as worktrees of work that is done:
// each holds a whole copy of the index, and a client that names no checkout may be
// answered from it. It looks once per session; r.mu is held.
func (r *RemoteSyncer) dropGoneTrees(ctx context.Context, repoKey string) error {
	if r.lookedForGone {
		return nil
	}
	r.lookedForGone = true
	trees, err := r.store.remoteTrees(ctx, r.baseURL, repoKey)
	if err != nil {
		return err
	}
	for root, id := range trees {
		if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		err := r.client.DoJSON(ctx, http.MethodDelete, "/code/"+url.PathEscape(repoKey)+"/"+url.PathEscape(id), nil, nil)
		if status, ok := errors.AsType[*httpclient.StatusError](err); err != nil && (!ok || status.StatusCode != http.StatusNotFound) {
			return fmt.Errorf("remove the index of %s: %w", root, err)
		}
		if err := r.store.forgetRemoteTree(ctx, root, r.baseURL, repoKey); err != nil {
			return err
		}
	}
	return nil
}

// remoteTrees returns the tree ids of the checkouts that this machine has sent to
// remoteURL under repoKey, by their directory.
func (s *Store) remoteTrees(ctx context.Context, remoteURL, repoKey string) (map[string]string, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT worktree_root, tree_id FROM codeindex_remote_trees WHERE remote_url = ? AND repo_key = ?;`, remoteURL, repoKey)
	if err != nil {
		return nil, fmt.Errorf("query codeindex_remote_trees: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var root, id string
		if err := rows.Scan(&root, &id); err != nil {
			return nil, fmt.Errorf("scan codeindex_remote_trees: %w", err)
		}
		out[root] = id
	}
	return out, rows.Err()
}

func (s *Store) forgetRemoteTree(ctx context.Context, worktreeRoot, remoteURL, repoKey string) error {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	for _, table := range []string{"codeindex_remote_files", "codeindex_remote_rejected", "codeindex_remote_trees"} {
		if _, err := db.ExecContext(ctx,
			`DELETE FROM `+table+` WHERE worktree_root = ? AND remote_url = ? AND repo_key = ?;`, worktreeRoot, remoteURL, repoKey,
		); err != nil {
			return fmt.Errorf("forget %s in %s: %w", worktreeRoot, table, err)
		}
	}
	return nil
}
