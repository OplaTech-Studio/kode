package codeindex_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

func TestConcurrentSyncOnSameWorktreeDoesNotDeleteLiveFile(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	repo := filepath.Join(base, "repo")
	writeTree(t, repo, map[string]string{
		"target.go": "package demo\n\nfunc TargetV1() {}\n",
		"other.go":  "package demo\n\nfunc OtherV1() {}\n",
	})

	dbA := sqlite.NewLazy(dbPath, codeindex.Migrations())
	dbB := sqlite.NewLazy(dbPath, codeindex.Migrations())
	t.Cleanup(func() { _ = dbA.Close(); _ = dbB.Close() })

	parsedOther := make(chan struct{})
	releaseA := make(chan struct{})
	var gateOnce sync.Once
	idxA, ws := newTestIndexer(t, codeindex.NewStore(dbA), repo, codeindex.IndexerOptions{
		OnFileParsed: func(rel string) {
			if rel == "other.go" {
				gateOnce.Do(func() {
					close(parsedOther)
					<-releaseA
				})
			}
		},
	})
	idxB, _ := newTestIndexer(t, codeindex.NewStore(dbB), repo, codeindex.IndexerOptions{})

	if _, err := idxB.Sync(ctx); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	// Simulate mid-rebase: target.go momentarily absent while other.go changed.
	if err := os.Remove(filepath.Join(repo, "target.go")); err != nil {
		t.Fatal(err)
	}
	writeTree(t, repo, map[string]string{
		"other.go": "package demo\n\nfunc OtherV2() {}\n",
	})

	errA := make(chan error, 1)
	go func() {
		_, err := idxA.Sync(ctx)
		errA <- err
	}()
	<-parsedOther

	// Rebase finishes: target.go is back on disk as V2, and session B syncs.
	writeTree(t, repo, map[string]string{
		"target.go": "package demo\n\nfunc TargetV2() {}\n",
	})
	errB := make(chan error, 1)
	go func() {
		_, err := idxB.Sync(ctx)
		errB <- err
	}()

	select {
	case err := <-errB:
		close(releaseA)
		if err != nil {
			t.Fatalf("session B sync: %v", err)
		}
	case <-time.After(150 * time.Millisecond):
		close(releaseA)
		if err := <-errB; err != nil {
			t.Fatalf("session B sync: %v", err)
		}
	}
	if err := <-errA; err != nil {
		t.Fatalf("session A sync: %v", err)
	}

	got := indexedPaths(t, codeindex.NewStore(dbB), ws.WorktreeRoot)
	if !slices.Contains(got, "target.go") {
		t.Fatalf("live target.go was wiped from code_files by overlapping sync; indexed=%q", got)
	}
}

func TestConcurrentSyncOnSameWorktreeDoesNotOverwriteNewerVersion(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	dbPath := filepath.Join(base, "state.db")
	repo := filepath.Join(base, "repo")
	writeTree(t, repo, map[string]string{
		"auth.go": "package auth\n\nfunc AuthVersionOne() {}\n",
	})

	dbA := sqlite.NewLazy(dbPath, codeindex.Migrations())
	dbB := sqlite.NewLazy(dbPath, codeindex.Migrations())
	t.Cleanup(func() { _ = dbA.Close(); _ = dbB.Close() })

	parsedAuth := make(chan struct{})
	releaseA := make(chan struct{})
	var gateOnce sync.Once
	idxA, ws := newTestIndexer(t, codeindex.NewStore(dbA), repo, codeindex.IndexerOptions{
		OnFileParsed: func(rel string) {
			if rel == "auth.go" {
				gateOnce.Do(func() {
					close(parsedAuth)
					<-releaseA
				})
			}
		},
	})
	idxB, _ := newTestIndexer(t, codeindex.NewStore(dbB), repo, codeindex.IndexerOptions{})

	errA := make(chan error, 1)
	go func() {
		_, err := idxA.Sync(ctx)
		errA <- err
	}()
	<-parsedAuth

	// File updates to V2 while session A is still mid-sync, and session B syncs.
	v2 := "package auth\n\nfunc AuthVersionTwo() {}\n"
	writeTree(t, repo, map[string]string{"auth.go": v2})
	errB := make(chan error, 1)
	go func() {
		_, err := idxB.Sync(ctx)
		errB <- err
	}()

	select {
	case err := <-errB:
		close(releaseA)
		if err != nil {
			t.Fatalf("session B sync: %v", err)
		}
	case <-time.After(150 * time.Millisecond):
		close(releaseA)
		if err := <-errB; err != nil {
			t.Fatalf("session B sync: %v", err)
		}
	}
	if err := <-errA; err != nil {
		t.Fatalf("session A sync: %v", err)
	}

	// Check what code_files holds right after both syncs (without running another Sync).
	hashes, err := codeindex.NewStore(dbB).FileHashes(ctx, ws.WorktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256([]byte(v2))
	if got, want := hashes["auth.go"], hex.EncodeToString(wantSum[:]); got != want {
		t.Fatalf("overlapping sync overwrote newer auth.go: hash=%s, want %s", got, want)
	}
}
