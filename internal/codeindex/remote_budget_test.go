package codeindex_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A change that cannot be prepared within a search's budget must still reach
// the server, or every later search spends the budget again and fails.
func TestSearchThatRunsOutOfTimeStartsTheBackgroundUpload(t *testing.T) {
	t.Parallel()
	_, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	writeWorkers(t, repo, 10)
	var slow atomic.Bool
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{
		timeout: 500 * time.Millisecond,
		scrub: func(s string) string {
			if slow.Load() {
				time.Sleep(60 * time.Millisecond)
			}
			return s
		},
	})
	fx.settle(t)

	for i := range 10 {
		writeTree(t, repo, map[string]string{fmt.Sprintf("pkg/w%03d.go", i): fmt.Sprintf("package pkg\n\nfunc Changed%03d() {}\n", i)})
	}
	slow.Store(true)
	if resp := fx.search(t, "Changed001"); len(remoteHits(resp)) != 0 {
		t.Fatalf("control: the first search must run out of time, got %q", resp.Warning)
	}
	fx.waitIdle(t)

	resp := fx.search(t, "Changed001")
	if len(remoteHits(resp)) == 0 {
		t.Errorf("the change never reached the server: %q", resp.Warning)
	}
}

// A search sends only a small change itself, so it stops preparing one as soon
// as it is known to be too large.
func TestSearchDoesNotScrubAChangeItWillNotSend(t *testing.T) {
	t.Parallel()
	_, srv := newStrictCodeServer(t)
	repo := filepath.Join(t.TempDir(), "repo")
	write := func(word string) {
		for i := range 20 {
			writeTree(t, repo, map[string]string{fmt.Sprintf("f%02d.txt", i): strings.Repeat(word+" line of ordinary text\n", 4000)})
		}
	}
	write("first")
	var scrubbed atomic.Int64
	var hold atomic.Pointer[chan struct{}]
	fx := newRemoteFixture(t, repo, srv.URL, remoteFixtureOptions{
		scrub: func(s string) string {
			scrubbed.Add(int64(len(s)))
			return s
		},
		// The background upload asks this first, so holding it here leaves
		// the search's own work as the only scrubbing.
		ensureProject: func(context.Context) error {
			if gate := hold.Load(); gate != nil {
				<-*gate
			}
			return nil
		},
	})
	fx.settle(t)

	write("again")
	scrubbed.Store(0)
	gate := make(chan struct{})
	hold.Store(&gate)
	fx.search(t, "ordinary")
	got := scrubbed.Load()
	close(gate)
	fx.waitIdle(t)

	// 256 KiB and the one file that takes the change over it.
	if limit := int64(256<<10 + 110<<10); got > limit {
		t.Errorf("the search scrubbed %d bytes of a change it left to the background, want at most %d", got, limit)
	}
}
