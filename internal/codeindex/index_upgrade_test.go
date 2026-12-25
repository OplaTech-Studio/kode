package codeindex_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// toOldTables moves the index at path to the tables an earlier kode kept it in,
// those of the first count migrations.
func toOldTables(t *testing.T, path string, count int) *sqlite.LazyDB {
	t.Helper()
	fresh := path + ".new"
	if err := os.Rename(path, fresh); err != nil {
		t.Fatal(err)
	}
	old := sqlite.NewLazy(path, codeindex.Migrations()[:count])
	t.Cleanup(func() { _ = old.Close() })
	db, err := old.DB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `
		ATTACH DATABASE ? AS fresh;
		INSERT INTO merkle_files (worktree_root, rel_path, sha256, language, line_count, byte_size, indexed_at, mtime_ns, inode)
			SELECT f.worktree_root, f.rel_path, c.sha256, c.language, c.line_count, f.byte_size, '', f.mtime_ns, f.inode
			FROM fresh.code_files f JOIN fresh.code_contents c ON c.id = f.content_id;
		INSERT INTO ast_symbols
			SELECT f.worktree_root, f.rel_path, s.symbol_index, s.name, s.kind, s.receiver, s.signature, s.start_line, s.end_line, s.top_level
			FROM fresh.code_files f JOIN fresh.code_symbols s USING (content_id);
		INSERT INTO ast_chunks
			SELECT NULL, f.worktree_root, f.rel_path, k.chunk_index, k.symbol_name, k.symbol_kind, k.start_line, k.end_line,
				k.content, k.content_sha256, k.embedding_model, k.embedding_dim, k.embedding
			FROM fresh.code_files f JOIN fresh.code_chunks k USING (content_id);
		INSERT INTO codeindex_syncs SELECT * FROM fresh.codeindex_syncs;
		INSERT INTO codeindex_remote_files SELECT * FROM fresh.codeindex_remote_files;
		INSERT INTO codeindex_remote_trees SELECT * FROM fresh.codeindex_remote_trees;
		DETACH DATABASE fresh;`, fresh); err != nil {
		t.Fatal(err)
	}
	return old
}

// writeOldIndex leaves the state an earlier kode wrote for repo: the schema
// without the later migrations, every file uploaded under the hash of its
// bytes, and the key file's chunk, here and on the server, as it is on disk.
func writeOldIndex(t *testing.T, fake *strictCodeServer, repo, srvURL, repoKey, keyFile, keyText string) {
	t.Helper()
	old := newRemoteFixture(t, repo, srvURL, remoteFixtureOptions{repoKey: repoKey})
	old.settle(t)
	if err := errors.Join(old.idx.Close(), old.db.Close()); err != nil {
		t.Fatal(err)
	}
	oldDB := toOldTables(t, old.ws.StateDBPath, 4)
	ctx := context.Background()
	db, err := oldDB.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE ast_chunks SET content = ? WHERE rel_path = ?;`, keyText, keyFile); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE codeindex_remote_files SET sha256 =
		(SELECT m.sha256 FROM merkle_files m WHERE m.rel_path = codeindex_remote_files.rel_path);`); err != nil {
		t.Fatal(err)
	}
	fake.set(func(f *strictCodeServer) {
		for _, tree := range f.trees {
			for rel, file := range tree {
				raw, err := os.ReadFile(filepath.Join(repo, rel))
				if err != nil {
					t.Error(err)
				}
				sum := sha256.Sum256(raw)
				file.SHA256 = hex.EncodeToString(sum[:])
				if rel == keyFile {
					file.Chunks[0].Content = keyText
				}
				tree[rel] = file
			}
		}
	})
	if err := oldDB.Close(); err != nil {
		t.Fatal(err)
	}
}

// serverText is all the chunk text the server holds.
func (f *strictCodeServer) serverText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, tree := range f.trees {
		for _, file := range tree {
			for _, c := range file.Chunks {
				b.WriteString(c.Content + "\n")
			}
		}
	}
	return b.String()
}

func storedChunkText(t *testing.T, lazy *sqlite.LazyDB) string {
	t.Helper()
	db, err := lazy.DB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var text string
	if err := db.QueryRowContext(context.Background(), `SELECT group_concat(content, char(10)) FROM code_chunks;`).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

// An index written by an earlier kode holds private keys whole, on this machine
// and on kode server, and cannot find names that start with an underscore.
func TestUpgradedIndexDropsStoredKeysAndFindsIdentifiers(t *testing.T) {
	t.Parallel()
	const repoKey = "kode-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	block, body := fakeKey("RSA PRIVATE KEY", "", 5, true)
	writeTree(t, repo, map[string]string{
		"values.yaml": "tls: |\n" + block,
		"under.py":    "def other():\n    return _QUUX_LIMIT\n",
	})
	writeOldIndex(t, fake, repo, srv.URL, repoKey, "values.yaml", "tls: |\n"+block)
	before := len(fake.syncsSince(0))
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{repoKey: repoKey})
	fx.settle(t)

	var uploaded []string
	sent := ""
	for _, req := range fake.syncsSince(before) {
		for _, up := range req.Upserts {
			uploaded = append(uploaded, up.RelPath)
			for _, c := range up.Chunks {
				sent += c.Content + "\n"
			}
		}
	}
	slices.Sort(uploaded)
	if want := []string{"under.py", "values.yaml"}; !slices.Equal(uploaded, want) {
		t.Errorf("uploaded again: %q, want %q", uploaded, want)
	}
	stored := storedChunkText(t, fx.db)
	for _, line := range body {
		if strings.Contains(stored, line) || strings.Contains(sent, line) {
			t.Fatalf("key line %.8s is still stored or was uploaded", line)
		}
	}
	local, _ := newTestIndexer(t, codeindex.NewStore(fx.db), repo, codeindex.IndexerOptions{})
	if got := hitPaths(t, local, "_QUUX_LIMIT"); !slices.Contains(got, "under.py") {
		t.Errorf("search after the upgrade: hits %q", got)
	}
}

// The server compares file hashes, which redaction does not change, so a failed
// request during the upload after an upgrade must not leave the old text there.
func TestUpgradeReplacesServerTextAfterAFailedUpload(t *testing.T) {
	t.Parallel()
	const repoKey = "kode-cccccccccccccccccccccccccccccccc"
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	block, body := fakeKey("RSA PRIVATE KEY", "", 5, true)
	writeWorkers(t, repo, 61) // more than a search uploads itself
	writeTree(t, repo, map[string]string{"values.yaml": "tls: |\n" + block})
	writeOldIndex(t, fake, repo, srv.URL, repoKey, "values.yaml", "tls: |\n"+block)
	if !strings.Contains(fake.serverText(), body[0]) {
		t.Fatal("control: the server does not hold the old key")
	}
	fake.set(func(f *strictCodeServer) { f.syncFailures = 1 })
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{repoKey: repoKey})
	fx.settle(t)
	fx.settle(t)

	held := fake.serverText()
	for _, line := range body {
		if strings.Contains(held, line) {
			t.Fatalf("the server still holds key line %.8s", line)
		}
	}
}

// A chunk cut by an earlier kode can hold a secret's value without its name,
// so every file is cut again, not only the ones that mention a key.
func TestUpgradedIndexCutsEveryFileAgain(t *testing.T) {
	t.Parallel()
	const repoKey = "kode-dddddddddddddddddddddddddddddddd"
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{"deploy.yaml": "- name: DB_PASSWORD\n  value: zebra-pass\n"})
	writeOldIndex(t, fake, repo, srv.URL, repoKey, "deploy.yaml", "  value: zebra-pass")
	if !strings.Contains(fake.serverText(), "zebra-pass") {
		t.Fatal("control: the server does not hold the old chunk")
	}
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{repoKey: repoKey})
	fx.settle(t)

	if held := fake.serverText(); strings.Contains(held, "zebra-pass") {
		t.Errorf("the server still holds %q", held)
	}
}
