package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestTheComputerStaysAwakeWhileAgentsWork(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "pids")
	argv := []string{"/bin/sh", "-c", `echo $$ >> "$0"; exec sleep 600`, log}
	// began returns the processes that were started so far, running those that are
	// still there.
	began := func() (all, running []int) {
		raw, _ := os.ReadFile(log)
		for line := range strings.FieldsSeq(string(raw)) {
			pid, err := strconv.Atoi(line)
			if err != nil {
				continue
			}
			if all = append(all, pid); syscall.Kill(pid, 0) == nil {
				running = append(running, pid)
			}
		}
		return all, running
	}
	until := func(what string, ok func(all, running int) bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			all, running := began()
			if ok(len(all), len(running)) {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("not %s: %d processes, %d of them run", what, len(all), len(running))
			}
		}
	}
	var working atomic.Bool
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		stayAwake(ctx, argv, 5*time.Millisecond, working.Load)
	}()
	time.Sleep(50 * time.Millisecond)
	if all, _ := began(); len(all) != 0 {
		t.Fatal("it is held awake although nothing works")
	}
	working.Store(true)
	until("held awake", func(_, running int) bool { return running == 1 })
	time.Sleep(100 * time.Millisecond)
	until("held by one process", func(all, running int) bool { return all == 1 && running == 1 })
	working.Store(false)
	until("released after the work", func(_, running int) bool { return running == 0 })
	working.Store(true)
	until("held again", func(all, running int) bool { return all == 2 && running == 1 })
	cancel()
	<-done
	until("released at the end", func(_, running int) bool { return running == 0 })
}
