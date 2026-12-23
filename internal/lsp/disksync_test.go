package lsp_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/lsp"
)

// brokenPipe fails every write once broken is set, while reads stay open: the
// server process died but a child it started still holds its stdout.
type brokenPipe struct {
	io.ReadWriteCloser
	broken *atomic.Bool
}

func (b brokenPipe) Write(p []byte) (int, error) {
	if b.broken.Load() {
		return 0, errors.New("write |1: broken pipe")
	}
	return b.ReadWriteCloser.Write(p)
}

// A server that can no longer be written to must be replaced like a crashed one.
func TestServerThatCannotBeWrittenToIsRestarted(t *testing.T) {
	t.Parallel()
	var broken atomic.Bool
	var spawns atomic.Int32
	env := newLSPTestEnv(t, lspEnvOptions{
		callWait: 300 * time.Millisecond, diagWait: 100 * time.Millisecond,
		starter: func(ctx context.Context, _ lsp.ServerSpec, _ string, _ []string) (io.ReadWriteCloser, error) {
			_, tr := startFakeServerWith(t, ctx, fakeOpts{})
			if spawns.Add(1) == 1 {
				return brokenPipe{tr, &broken}, nil
			}
			return tr, nil
		},
	})
	ctx := context.Background()
	env.writeFile(t, "main.go", "package main\n\nfunc f() {}\n")
	query := func() error {
		_, err := env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDefinition, Path: "main.go", Line: 3, Column: 6})
		return err
	}
	if err := query(); err != nil {
		t.Fatalf("query on a healthy server: %v", err)
	}
	broken.Store(true)
	var errs []string
	for range 6 {
		err := query()
		if err == nil {
			return
		}
		errs = append(errs, err.Error())
	}
	t.Fatalf("6 queries after the write side broke, %d server start(s), status %+v\nerrors:\n%s", spawns.Load(), env.mgr.Status()[0], strings.Join(errs, "\n"))
}

// When a file the server has open changes on disk (bash, git checkout), the
// server must learn about it before it answers for another file that uses it.
func TestOpenFileChangedOnDiskIsResentBeforeOtherQueries(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{diagWait: time.Second})
	ctx := context.Background()
	_ = env.postEdit(t, ctx, "a.go", "package main\n\nfunc Helper(x int) {}\n")
	changed := "package main\n\nfunc Helper(x string) {}\n"
	env.writeFile(t, "a.go", changed)
	env.writeFile(t, "b.go", "package main\n\nfunc main() { Helper(1) }\n")
	if _, err := env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: "b.go"}); err != nil {
		t.Fatal(err)
	}
	if text, ver := env.server(0).snapshotDoc(env.uri("a.go")); text != changed {
		t.Fatalf("after the query for b.go the server still has a.go version %d:\n%s\ndisk has:\n%s\nserver events: %v", ver, text, changed, env.server(0).eventsCopy())
	}
}

// Files the server never had open count too: it read them itself.
func TestServerIsToldWhichFilesChangedOnDisk(t *testing.T) {
	t.Parallel()
	env := newLSPTestEnv(t, lspEnvOptions{diagWait: time.Second})
	ctx := context.Background()
	query := func(rel string) {
		t.Helper()
		if _, err := env.mgr.Query(ctx, lsp.QueryRequest{Action: lsp.QueryDiagnostics, Path: rel}); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{"main.go", "changed.go", "deleted.go", "open.go", "go.mod", "notes.txt"} {
		env.writeFile(t, rel, "package main\n")
	}
	query("open.go")
	query("main.go")
	if got := diskEvents(env); len(got) != 0 {
		t.Fatalf("nothing changed since the server started, yet it was told %v", got)
	}

	env.writeFile(t, "changed.go", "package main // changed\n")
	env.writeFile(t, "go.mod", "module changed\n")
	env.writeFile(t, "notes.txt", "changed\n")
	env.writeFile(t, "sub/new.go", "package sub\n")
	for _, rel := range []string{"deleted.go", "open.go"} {
		if err := os.Remove(filepath.Join(env.ws.WorktreeRoot, rel)); err != nil {
			t.Fatal(err)
		}
	}
	query("main.go")
	want := []string{"disk changed.go 2", "disk deleted.go 3", "disk go.mod 2", "disk new.go 1", "disk open.go 3"}
	if got := diskEvents(env); !slices.Equal(got, want) {
		t.Errorf("the server was told %v, want %v", got, want)
	}
	if !env.server(0).hasEvent("didClose") || env.mgr.Status()[0].OpenDocuments != 1 {
		t.Errorf("a deleted file is still open on the server: %+v", env.mgr.Status()[0])
	}
	// main.go did not change, but what is true of it may have.
	if _, ver := env.server(0).snapshotDoc(env.uri("main.go")); ver != 2 {
		t.Errorf("main.go has version %d, want 2 so that its diagnostics are published again", ver)
	}
	query("main.go")
	if got := diskEvents(env); len(got) != len(want) {
		t.Errorf("the same changes were sent twice: %v", got)
	}
}

func diskEvents(env *lspTestEnv) []string {
	events := slices.DeleteFunc(env.server(0).eventsCopy(), func(e string) bool { return !strings.HasPrefix(e, "disk ") })
	slices.Sort(events)
	return events
}
