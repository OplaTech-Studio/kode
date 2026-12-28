package codeindex_test

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
)

// storeLocked keeps an uploaded file, without its vectors while the embedder fails.
func (f *strictCodeServer) storeLocked(tree map[string]fakeFile, up fakeFile) {
	if up.noVectors = f.noVectors > 0; up.noVectors {
		f.noVectors--
	}
	for _, c := range up.Chunks {
		sum := sha256.Sum256([]byte(c.Content))
		if sha := hex.EncodeToString(sum[:]); !up.noVectors && !f.embedded[sha] {
			f.embedded[sha] = true
			f.embedCalls++
		}
	}
	tree[up.RelPath] = up
}

func waitingForVectors(tree map[string]fakeFile) int {
	n := 0
	for _, file := range tree {
		if file.noVectors {
			n++
		}
	}
	return n
}

// holds reports whether the server needs nothing more for a file at sha.
func (f fakeFile) holds(sha string) bool { return f.SHA256 == sha && !f.noVectors }

func TestFilesWithoutVectorsAreSentAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		failures int
		reaches  bool
	}{
		{"the embedder comes back", 4, true},
		{"the embedder stays away", 1000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake, srv := newStrictCodeServer(t)
			fake.set(func(f *strictCodeServer) { f.noVectors = tc.failures })
			repo := filepath.Join(t.TempDir(), "repo")
			writeWorkers(t, repo, 3)
			fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
			fx.settle(t) // one search: the rest is up to the background

			if got := len(remoteHits(fx.search(t, "Worker001"))) > 0; got != tc.reaches {
				t.Fatalf("the server answers searches: %v, want %v", got, tc.reaches)
			}
			fx.waitIdle(t)
			fx.mu.Lock()
			defer fx.mu.Unlock()
			if len(fx.logged) != 1 || !strings.Contains(fx.logged[0].Error(), "no embeddings for some") {
				t.Fatalf("logged %v, want the missing embeddings once", fx.logged)
			}
		})
	}
}

func TestResumeRemoteSendsWhatChangedWithoutASearch(t *testing.T) {
	t.Parallel()
	fake, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeWorkers(t, repo, 3)

	first := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
	first.idx.ResumeRemote(t.Context())
	first.waitIdle(t)
	if syncs, _ := fake.counts(); syncs != 0 {
		t.Fatalf("a checkout that never went to the server was sent there without a search: %d requests", syncs)
	}
	first.settle(t)
	if err := first.idx.Close(); err != nil {
		t.Fatal(err)
	}

	before, _ := fake.counts()
	writeTree(t, repo, map[string]string{"pkg/w001.go": "package pkg\n\nfunc WrittenLater() {}\n"})
	next := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{})
	next.idx.ResumeRemote(t.Context())
	next.waitIdle(t)
	sent := fake.syncsSince(before)
	if len(sent) != 1 || len(sent[0].Upserts) != 1 || sent[0].Upserts[0].RelPath != "pkg/w001.go" {
		t.Fatalf("the next session sent %+v, want the one file that changed", sent)
	}
}
