package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// starts counts the processes that wrote a line when they began.
func starts(t *testing.T, log string) int {
	t.Helper()
	raw, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "\n")
}

func TestTheComputerStaysAwakeWhileAgentsWork(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log, alive := filepath.Join(dir, "log"), filepath.Join(dir, "alive")
	argv := []string{"/bin/sh", "-c", `echo began >> "$0"; touch "$1"; trap 'rm "$1"; exit' TERM; while :; do sleep 0.05; done`, log, alive}
	instance := &app{}
	instance.Config.Agent.KeepAwake = true
	var working atomic.Bool
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		instance.stayAwake(ctx, argv, 5*time.Millisecond, working.Load)
	}()
	held := func() bool { _, err := os.Stat(alive); return err == nil }
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not %s", what)
			}
		}
	}
	time.Sleep(50 * time.Millisecond)
	if starts(t, log) != 0 {
		t.Fatal("it is held awake although nothing works")
	}
	working.Store(true)
	until("held awake", held)
	time.Sleep(100 * time.Millisecond)
	if n := starts(t, log); n != 1 {
		t.Errorf("%d processes for one piece of work", n)
	}
	working.Store(false)
	until("released after the work", func() bool { return !held() })
	working.Store(true)
	until("held again", held)
	cancel()
	<-done
	until("released at the end", func() bool { return !held() })
}

func TestTheUserCanLetTheComputerSleep(t *testing.T) {
	t.Parallel()
	(&app{}).stayAwake(t.Context(), []string{"/bin/false"}, time.Millisecond, func() bool {
		t.Error("asked although keep_awake is off")
		return false
	})
}
