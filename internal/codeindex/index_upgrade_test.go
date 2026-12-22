package codeindex_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// writeOldIndex leaves the state an earlier kode wrote for repo: the schema
// without the later migrations, every file uploaded, and the key file's chunk
// as it is on disk.
func writeOldIndex(t *testing.T, repo, srvURL, repoKey, keyFile, keyText string) {
	t.Helper()
	old := newRemoteFixture(t, repo, srvURL, remoteFixtureOptions{repoKey: repoKey, migrations: codeindex.Migrations()[:4]})
	old.settle(t)
	if err := old.idx.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := old.db.DB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE ast_chunks SET content = ? WHERE rel_path = ?;`, keyText, keyFile); err != nil {
		t.Fatal(err)
	}
	if err := old.db.Close(); err != nil {
		t.Fatal(err)
	}
}

func storedChunkText(t *testing.T, lazy *sqlite.LazyDB) string {
	t.Helper()
	db, err := lazy.DB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var text string
	if err := db.QueryRowContext(context.Background(), `SELECT group_concat(content, char(10)) FROM
		(SELECT content FROM ast_chunks UNION ALL SELECT content FROM ast_chunks_fts);`).Scan(&text); err != nil {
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
	writeOldIndex(t, repo, srv.URL, repoKey, "values.yaml", "tls: |\n"+block)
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
