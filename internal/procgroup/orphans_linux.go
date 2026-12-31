//go:build linux

package procgroup

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// maxReapRounds bounds the sweep: each round kills one generation of orphans,
// whose own children are reparented to kode in turn.
const maxReapRounds = 8

var (
	trackMu       sync.Mutex
	live          = map[int]struct{}{}
	subreaperOnce sync.Once
)

// startTracked starts cmd and records it as a live child. The first call makes
// kode a child subreaper: a process that leaves its group (setsid, nohup plus
// a double fork) is then reparented to kode instead of init, where
// reapOrphans finds it.
func startTracked(cmd *exec.Cmd) error {
	subreaperOnce.Do(func() { _ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) })
	trackMu.Lock()
	defer trackMu.Unlock()
	if err := cmd.Start(); err != nil {
		return err
	}
	live[cmd.Process.Pid] = struct{}{}
	return nil
}

func untrack(pid int) {
	trackMu.Lock()
	delete(live, pid)
	trackMu.Unlock()
}

// reapOrphans SIGKILLs and reaps every child of kode that kode did not start:
// descendants of finished commands that outlived their process group. Every
// procgroup child leads its own session, so an orphan still in the session of
// a running child belongs to that command and is left for its own sweep, and
// a direct child sharing kode's session (none in kode itself, but a test
// binary may start some) is left alone. It holds trackMu, so a child being
// started cannot be mistaken for an orphan.
func reapOrphans() {
	trackMu.Lock()
	defer trackMu.Unlock()
	self := os.Getpid()
	selfSID, err := unix.Getsid(0)
	if err != nil {
		return
	}
	for range maxReapRounds {
		var orphans []int
		for _, c := range childrenOf(self, selfSID) {
			_, isLive := live[c.pid]
			_, inLiveSession := live[c.sid]
			if !isLive && !inLiveSession {
				orphans = append(orphans, c.pid)
			}
		}
		if len(orphans) == 0 {
			return
		}
		for _, pid := range orphans {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		for _, pid := range orphans {
			waitKilled(pid)
		}
	}
}

// reapSession has nothing to do: the jobs of a shell that has ended are orphans of kode.
func reapSession(int) { /* see reapOrphans */ }

// waitKilled reaps pid, polling so a process stuck in the kernel cannot hang kode.
func waitKilled(pid int) {
	deadline := time.Now().Add(time.Second)
	for {
		var ws syscall.WaitStatus
		got, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if got == pid || (err != nil && !errors.Is(err, syscall.EINTR)) || time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type childProc struct{ pid, sid int }

// childrenOf lists processes whose parent is ppid and whose session is not sid,
// from /proc/<pid>/stat.
func childrenOf(ppid, sid int) []childProc {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []childProc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// "pid (comm) state ppid pgrp session ..."; comm may hold spaces and parens.
		end := bytes.LastIndexByte(raw, ')')
		if end < 0 {
			continue
		}
		f := bytes.Fields(raw[end+1:])
		if len(f) < 4 {
			continue
		}
		p, _ := strconv.Atoi(string(f[1]))
		s, _ := strconv.Atoi(string(f[3]))
		if p == ppid && s != sid {
			out = append(out, childProc{pid: pid, sid: s})
		}
	}
	return out
}
