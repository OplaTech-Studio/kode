package codeindex_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// The secret-file, ignore and deny rules judge a file by its own name, so a
// link must not bring it in under another one.
func TestLinkedSecretIgnoredAndDeniedFilesStayOut(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeTree(t, repo, map[string]string{
		"main.go":        "package main\n",
		".gitignore":     "private.txt\n",
		".env":           "DB_HOST=zebra-secret-host\n",
		"private.txt":    "zebra-private-note\n",
		"vault/plan.txt": "zebra-vault-plan\n",
	})
	for link, target := range map[string]string{"sample.txt": ".env", "notes.txt": "private.txt", "copy.txt": "vault/plan.txt"} {
		if err := os.Symlink(target, filepath.Join(repo, link)); err != nil {
			t.Fatal(err)
		}
	}
	emb := &recordingEmbedder{}
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{embedder: emb, authorizer: denyAuthorizer(t, repo, "vault/")})
	fx.settle(t)
	waitForEmbeddings(t, fx.idx)

	if got, want := indexedPaths(t, codeindex.NewStore(fx.db), fx.ws.WorktreeRoot), []string{".gitignore", "main.go"}; !slices.Equal(got, want) {
		t.Errorf("indexed %q, want %q", got, want)
	}
	for _, req := range fake.syncsSince(0) {
		for _, up := range req.Upserts {
			for _, c := range up.Chunks {
				if strings.Contains(c.Content, "zebra-") {
					t.Errorf("uploaded to the server as %s: %q", up.RelPath, c.Content)
				}
			}
		}
	}
	emb.mu.Lock()
	defer emb.mu.Unlock()
	for _, in := range emb.inputs {
		if strings.Contains(in, "zebra-") {
			t.Errorf("sent to the embeddings endpoint: %q", in)
		}
	}
}
