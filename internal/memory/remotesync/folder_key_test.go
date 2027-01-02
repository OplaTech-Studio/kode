package remotesync_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
	"github.com/OplaTech-Studio/kode/internal/memory/sqlitegraph"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

// newFolderFixture creates a syncFixture backed by NewWorkspaceKeyResolver,
// matching how kode wires real workspaces (including folders without git).
func newFolderFixture(t *testing.T, dir, homeDir, serverURL string) *syncFixture {
	t.Helper()
	ws, err := config.ResolveWorkspace(dir, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	f := &syncFixture{
		repoDir:   dir,
		ws:        ws,
		keys:      remotesync.NewWorkspaceKeyResolver(ws),
		confirmer: &fakeConfirmer{canAns: true, approve: true},
	}
	f.lazyDB = sqlite.NewLazy(ws.StateDBPath, append(slices.Clone(codeindex.Migrations()), memory.Migrations()...))
	t.Cleanup(func() { _ = f.lazyDB.Close() })
	f.graph = sqlitegraph.New(sqlitegraph.Options{DB: f.lazyDB, EnableOutbox: true, OutboxKey: f.keys.KeyOrEmpty})
	f.sessions, f.work = memory.NewSessionStore(f.lazyDB), memory.NewSharedWork(f.lazyDB)
	f.plans = artifact.NewStore(filepath.Join(ws.ProjectStateDir, "artifacts"))
	f.syncer, f.serverURL = f.newSyncer(t, serverURL, 2*time.Second), serverURL
	return f
}

func copyDirAll(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		srcPath := filepath.Join(src, e.Name())
		dstPath := filepath.Join(dst, e.Name())
		if e.IsDir() {
			copyDirAll(t, srcPath, dstPath)
			continue
		}
		in, err := os.Open(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			_ = in.Close()
			t.Fatal(err)
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = in.Close()
			_ = out.Close()
			t.Fatal(err)
		}
		_ = in.Close()
		_ = out.Close()
	}
}

func TestFolderWithoutGitOrCommitSyncsGraphUnderFolderNameAndSkipsCodeIndex(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		relDir    string
		initGit   bool
		wantTitle string
	}{
		{name: "plain folder", relDir: "notebooks", wantTitle: "notebooks"},
		{name: "git dir without commit or origin", relDir: "ml-notes", initGit: true, wantTitle: "ml-notes"},
		{name: "desktop folder", relDir: "Desktop", wantTitle: "Desktop"},
		{name: "home folder", relDir: "alice", wantTitle: "alice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkFolderSyncAndCodeSkip(t, tc.relDir, tc.initGit, tc.wantTitle)
		})
	}
}

func checkFolderSyncAndCodeSkip(t *testing.T, relDir string, initGit bool, wantTitle string) {
	t.Helper()
	server, url := newShopServer(t)
	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	folder := filepath.Join(base, relDir)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if initGit {
		writeRepoFile(t, filepath.Join(folder, ".git", "config"), "[core]\n\trepositoryformatversion = 0\n")
		writeRepoFile(t, filepath.Join(folder, ".git", "HEAD"), "ref: refs/heads/main\n")
	}

	fx := newFolderFixture(t, folder, homeDir, url)
	ctx := t.Context()

	key, err := fx.keys.Key(ctx)
	if err != nil || !remotesync.IsFolderKey(key) {
		t.Fatalf("Key = (%q, %v), want a folder:<id> key", key, err)
	}
	assertNoExtraFilesInFolder(t, folder)

	fx.save(t, memory.FactInput{Subject: "LinearAlgebra", Relation: "uses", Object: "SVD", Detail: "notes chapter 4"})
	fx.sync(t)
	assertFolderProjectOnServer(t, server, key, wantTitle, 1)
	assertFolderSearchAndWorkSwitch(t, server, fx)
	assertFolderSkipsCodeIndex(t, server, fx)
}

func assertNoExtraFilesInFolder(t *testing.T, folder string) {
	t.Helper()
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != ".git" {
			t.Fatalf("unexpected file %q created inside folder", e.Name())
		}
	}
}

func assertFolderProjectOnServer(t *testing.T, server *fakeKodeServer, key, wantTitle string, wantFacts int) {
	t.Helper()
	projectID := remotesync.ProjectIDForKey(key)
	server.mu.Lock()
	gotName := server.projects[projectID]
	gotFacts := len(server.factsByProj[projectID])
	server.mu.Unlock()
	if gotName != wantTitle {
		t.Errorf("server project name = %q, want %q", gotName, wantTitle)
	}
	if gotFacts != wantFacts {
		t.Errorf("server facts = %d, want %d", gotFacts, wantFacts)
	}
}

func assertFolderSearchAndWorkSwitch(t *testing.T, server *fakeKodeServer, fx *syncFixture) {
	t.Helper()
	ctx := t.Context()
	server.mu.Lock()
	server.alike = map[string]float64{"SVD": 0.9}
	server.mu.Unlock()
	found, _, err := fx.syncer.SearchFacts(ctx, "matrix decomposition", 5, false)
	if err != nil || len(found) != 1 || found[0].Object != "SVD" {
		t.Errorf("SearchFacts = (%+v, %v), want SVD fact", found, err)
	}

	if on, decided := fx.syncer.SharesWork(ctx); on || decided {
		t.Errorf("SharesWork initially = (%v, %v), want (false, false)", on, decided)
	}
	fx.talk(t, "sess-1", 0)
	if _, err := fx.plans.Write(artifact.KindPlan, "study plan", "1. review SVD\n"); err != nil {
		t.Fatal(err)
	}
	fx.sync(t)
	server.mu.Lock()
	putsBefore := len(server.puts)
	server.mu.Unlock()
	if putsBefore != 0 {
		t.Errorf("shared %d work items before user turned sharing on", putsBefore)
	}
	if err := fx.syncer.ShareWork(ctx, true); err != nil {
		t.Fatalf("ShareWork(true): %v", err)
	}
	fx.sync(t)
	server.mu.Lock()
	putsAfter := len(server.puts)
	server.mu.Unlock()
	if putsAfter != 2 {
		t.Errorf("shared work items after enabling = %d, want 2 (conversation + plan)", putsAfter)
	}
}

func assertFolderSkipsCodeIndex(t *testing.T, server *fakeKodeServer, fx *syncFixture) {
	t.Helper()
	ctx := t.Context()
	reqsBefore := server.httpRequests.Load()
	if _, err := fx.syncer.CodeRepoKey(ctx, true); !errors.Is(err, remotesync.ErrCodeIndexNeedsGit) {
		t.Errorf("CodeRepoKey = %v, want ErrCodeIndexNeedsGit", err)
	}
	if err := fx.syncer.EnsureCodeProject(ctx); !errors.Is(err, remotesync.ErrCodeIndexNeedsGit) {
		t.Errorf("EnsureCodeProject = %v, want ErrCodeIndexNeedsGit", err)
	}
	if fx.confirmer.codeSeen() != 0 {
		t.Errorf("CodeRepoKey asked about code upload %d times, want 0", fx.confirmer.codeSeen())
	}
	if server.httpRequests.Load() != reqsBefore {
		t.Errorf("CodeRepoKey/EnsureCodeProject sent server requests")
	}
}

func TestFolderMovesFactsToFirstCommitAndOrigin(t *testing.T) {
	t.Parallel()

	t.Run("first commit in running session", func(t *testing.T) {
		t.Parallel()
		server, url := newShopServer(t)
		base := t.TempDir()
		homeDir := filepath.Join(base, "kode-home")
		folder := filepath.Join(base, "notebooks")
		gitDir := filepath.Join(folder, ".git")
		writeRepoFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n")
		writeRepoFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")

		fx := newFolderFixture(t, folder, homeDir, url)
		ctx := t.Context()

		oldKey, err := fx.keys.Key(ctx)
		if err != nil || !remotesync.IsFolderKey(oldKey) {
			t.Fatalf("initial Key = (%q, %v), want folder key", oldKey, err)
		}
		fx.save(t, memory.FactInput{Subject: "Backprop", Relation: "uses", Object: "ChainRule"})
		fx.save(t, memory.FactInput{Subject: "Adam", Relation: "tracks", Object: "Moments"})
		fx.sync(t)

		// User makes the first commit in the same running session without changing .git/config.
		rootSHA := writeLooseGitCommit(t, gitDir, "", "first commit")
		writeRepoFile(t, filepath.Join(gitDir, "refs", "heads", "main"), rootSHA+"\n")
		newKey := "commit:" + rootSHA

		gotKey, err := fx.keys.Key(ctx)
		if err != nil || gotKey != newKey {
			t.Fatalf("Key after first commit = (%q, %v), want %q", gotKey, err, newKey)
		}

		// Background sync must not migrate silently without user confirmation.
		reqsBefore := server.httpRequests.Load()
		if err := fx.syncer.Sync(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
			t.Fatalf("Sync before confirming first commit = %v, want ErrRemoteRepoNotTrusted", err)
		}
		if server.httpRequests.Load() != reqsBefore {
			t.Fatal("Sync contacted the server before user confirmed the key change")
		}

		// User confirms the rename through the existing path: facts go along.
		fx.confirmer.set(true, false)
		fx.confirmer.renamed = true
		if err := fx.syncer.Connect(ctx); err != nil {
			t.Fatalf("Connect after first commit: %v", err)
		}
		asked := fx.confirmer.seen()
		if len(asked) != 1 || asked[0].PreviousKey != oldKey || asked[0].RemoteRepoKey != newKey || asked[0].ServerFacts != 2 {
			t.Fatalf("confirm prompt = %+v, want migration from %s to %s with 2 facts", asked, oldKey, newKey)
		}
		fx.sync(t)

		oldProj, newProj := remotesync.ProjectIDForKey(oldKey), remotesync.ProjectIDForKey(newKey)
		server.mu.Lock()
		oldCount, newCount := len(server.factsByProj[oldProj]), len(server.factsByProj[newProj])
		server.mu.Unlock()
		if newCount != 2 || oldCount != 2 {
			t.Errorf("server facts old=%d new=%d, want 2 in both", oldCount, newCount)
		}

		// Now that the folder has a git commit, code upload consent can be granted.
		fx.confirmer.mu.Lock()
		fx.confirmer.codeApprove = true
		fx.confirmer.mu.Unlock()
		if got, err := fx.syncer.CodeRepoKey(ctx, true); err != nil || got != newProj {
			t.Errorf("CodeRepoKey after first commit = (%q, %v), want %q", got, err, newProj)
		}
	})

	t.Run("origin added to git folder without commit", func(t *testing.T) {
		t.Parallel()
		server, url := newShopServer(t)
		base := t.TempDir()
		homeDir := filepath.Join(base, "kode-home")
		folder := filepath.Join(base, "study")
		writeRepoFile(t, filepath.Join(folder, ".git", "config"), "[core]\n\trepositoryformatversion = 0\n")

		fx := newFolderFixture(t, folder, homeDir, url)
		ctx := t.Context()

		oldKey, err := fx.keys.Key(ctx)
		if err != nil || !remotesync.IsFolderKey(oldKey) {
			t.Fatalf("initial Key = (%q, %v), want folder key", oldKey, err)
		}
		fx.save(t, memory.FactInput{Subject: "Attention", Relation: "scales_by", Object: "SqrtD"})
		fx.sync(t)

		writeGitOriginConfig(t, folder, "https://github.com/acme/study.git")
		const newKey = "github.com/acme/study"

		fx.confirmer.set(true, false)
		fx.confirmer.renamed = true
		if err := fx.syncer.Connect(ctx); err != nil {
			t.Fatalf("Connect after adding origin: %v", err)
		}
		fx.sync(t)

		server.mu.Lock()
		newCount := len(server.factsByProj[remotesync.ProjectIDForKey(newKey)])
		server.mu.Unlock()
		if newCount != 1 {
			t.Errorf("migrated facts under origin = %d, want 1", newCount)
		}
	})
}

func TestTwoSessionsInSameFolderShareOneFolderKey(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	folder := filepath.Join(base, "notes")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	ws, err := config.ResolveWorkspace(folder, homeDir)
	if err != nil {
		t.Fatal(err)
	}

	const sessions = 12
	start := make(chan struct{})
	results := make([]string, sessions)
	errs := make([]error, sessions)
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := remotesync.NewWorkspaceKeyResolver(ws)
			<-start
			results[i], errs[i] = r.Key(t.Context())
		}()
	}
	close(start)
	wg.Wait()

	want := results[0]
	if errs[0] != nil || !remotesync.IsFolderKey(want) {
		t.Fatalf("session 0 Key = (%q, %v), want folder key", want, errs[0])
	}
	for i := 1; i < sessions; i++ {
		if errs[i] != nil || results[i] != want {
			t.Fatalf("session %d Key = (%q, %v), want same key %q", i, results[i], errs[i], want)
		}
	}
	// A later session also reads the exact same key.
	if later, err := remotesync.NewWorkspaceKeyResolver(ws).Key(t.Context()); err != nil || later != want {
		t.Fatalf("later session Key = (%q, %v), want %q", later, err, want)
	}
}

func TestFolderMovedToAnotherPlaceGetsSeparateKey(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	dirA := filepath.Join(base, "one", "notebooks")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}

	fxA := newFolderFixture(t, dirA, homeDir, url)
	ctx := t.Context()
	keyA, err := fxA.keys.Key(ctx)
	if err != nil || !remotesync.IsFolderKey(keyA) {
		t.Fatalf("dirA Key = (%q, %v)", keyA, err)
	}
	fxA.save(t, memory.FactInput{Subject: "NoteA", Relation: "lives_in", Object: "PlaceOne"})
	fxA.sync(t)

	dirB := filepath.Join(base, "two", "notebooks")
	if err := os.MkdirAll(filepath.Dir(dirB), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dirA, dirB); err != nil {
		t.Fatal(err)
	}

	fxB := newFolderFixture(t, dirB, homeDir, url)
	keyB, err := fxB.keys.Key(ctx)
	if err != nil || !remotesync.IsFolderKey(keyB) || keyB == keyA {
		t.Fatalf("moved folder Key = (%q, %v), want fresh key != %q", keyB, err, keyA)
	}
	fxB.save(t, memory.FactInput{Subject: "NoteB", Relation: "lives_in", Object: "PlaceTwo"})
	fxB.sync(t)

	assertFolderProjectOnServer(t, server, keyA, "notebooks", 1)
	assertFolderProjectOnServer(t, server, keyB, "notebooks", 1)
}

func TestFolderCopiedWithStateCannotWriteIntoOriginalProject(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	dirA := filepath.Join(base, "orig", "notebooks")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}

	fxA := newFolderFixture(t, dirA, homeDir, url)
	ctx := t.Context()
	keyA, err := fxA.keys.Key(ctx)
	if err != nil || !remotesync.IsFolderKey(keyA) {
		t.Fatalf("dirA Key = (%q, %v)", keyA, err)
	}
	fxA.save(t, memory.FactInput{Subject: "Orig", Relation: "keeps", Object: "Secret"})
	fxA.sync(t)
	if err := fxA.lazyDB.Close(); err != nil {
		t.Fatal(err)
	}

	dirB := filepath.Join(base, "copy", "notebooks")
	copyDirAll(t, dirA, dirB)
	wsB, err := config.ResolveWorkspace(dirB, homeDir)
	if err != nil {
		t.Fatal(err)
	}
	copyDirAll(t, fxA.ws.ProjectStateDir, wsB.ProjectStateDir)

	fxB := newFolderFixture(t, dirB, homeDir, url)
	keyB, err := fxB.keys.Key(ctx)
	if err != nil || !remotesync.IsFolderKey(keyB) || keyB == keyA {
		t.Fatalf("copied folder Key = (%q, %v), want fresh key != %q", keyB, err, keyA)
	}

	reqsBefore := server.httpRequests.Load()
	if err := fxB.syncer.Sync(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("copied folder Sync = %v, want ErrRemoteRepoNotTrusted", err)
	}
	if server.httpRequests.Load() != reqsBefore {
		t.Fatal("copied folder contacted the server before user confirmation")
	}

	fxB.confirmer.set(true, false)
	fxB.confirmer.renamed = false
	if err := fxB.syncer.Connect(ctx); err != nil {
		t.Fatalf("copied folder Connect: %v", err)
	}
	fxB.save(t, memory.FactInput{Subject: "CopyOnly", Relation: "is", Object: "Separate"})
	fxB.sync(t)

	assertFolderProjectOnServer(t, server, keyA, "notebooks", 1)
	assertFolderProjectOnServer(t, server, keyB, "notebooks", 1)
}

func TestFolderReplacedAtSamePathGetsFreshKeyAndAsks(t *testing.T) {
	t.Parallel()
	_, url := newShopServer(t)
	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")
	dir := filepath.Join(base, "scratch")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	fx1 := newFolderFixture(t, dir, homeDir, url)
	ctx := t.Context()
	key1, err := fx1.keys.Key(ctx)
	if err != nil || !remotesync.IsFolderKey(key1) {
		t.Fatalf("first Key = (%q, %v)", key1, err)
	}
	fx1.sync(t)

	if err := os.Rename(dir, filepath.Join(base, "scratch-old")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	fx2 := newFolderFixture(t, dir, homeDir, url)
	key2, err := fx2.keys.Key(ctx)
	if err != nil || !remotesync.IsFolderKey(key2) || key2 == key1 {
		t.Fatalf("replaced Key = (%q, %v), want fresh key != %q", key2, err, key1)
	}
	if err := fx2.syncer.Sync(ctx); !errors.Is(err, remotesync.ErrRemoteRepoNotTrusted) {
		t.Fatalf("replaced directory Sync = %v, want ErrRemoteRepoNotTrusted", err)
	}
}

func TestTwoClonesOfOneGitRepoStillShareOneProject(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	base := t.TempDir()
	homeDir := filepath.Join(base, "kode-home")

	cloneA := filepath.Join(base, "clone-a")
	cloneB := filepath.Join(base, "clone-b")
	for _, dir := range []string{cloneA, cloneB} {
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeGitOriginConfig(t, dir, "https://github.com/Acme/SharedRepo.git")
	}

	fxA := newFolderFixture(t, cloneA, homeDir, url)
	fxB := newFolderFixture(t, cloneB, homeDir, url)
	ctx := t.Context()

	keyA, err := fxA.keys.Key(ctx)
	if err != nil || keyA != "github.com/acme/sharedrepo" {
		t.Fatalf("cloneA Key = (%q, %v)", keyA, err)
	}
	keyB, err := fxB.keys.Key(ctx)
	if err != nil || keyB != keyA {
		t.Fatalf("cloneB Key = (%q, %v), want %q", keyB, err, keyA)
	}

	fxA.save(t, memory.FactInput{Subject: "Shared", Relation: "uses", Object: "Postgres"})
	fxA.sync(t)
	fxB.sync(t)

	hits, err := fxB.graph.Search(ctx, "Postgres", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("cloneB facts = (%+v, %v), want cloneA's fact mirrored", hits, err)
	}
	server.mu.Lock()
	projName := server.projects[remotesync.ProjectIDForKey(keyA)]
	server.mu.Unlock()
	if projName != "github.com/acme/sharedrepo" {
		t.Errorf("git repo project name = %q, want %q", projName, "github.com/acme/sharedrepo")
	}
}
