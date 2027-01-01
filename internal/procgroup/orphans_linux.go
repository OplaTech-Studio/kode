//go:build linux

package procgroup

import (
	"bytes"
	"errors"
	"math/rand/v2"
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
	live          = map[int]uint64{} // the commands that run, each with its mark
	subreaperOnce sync.Once
)

// nextMark makes the mark of the command that is started next, and has it inherit that. It tells
// the processes of one command from those of another once they have lost their parent. It is a
// limit on the time that a process with real-time priority may run without a pause, in
// microseconds, and so high that it limits nothing. The environment would be the plain place
// for it, but many a daemon starts with an empty one, or writes its title over it. No process
// gets rid of a limit: without rights of its own it can only lower it. 0 is no mark.
func nextMark() uint64 {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_RTTIME, &limit); err != nil || limit.Max < 1<<42 {
		return 0 // somebody means it
	}
	// A kode inside of a command goes on from the mark of that one: steps of a random size keep
	// the marks of both apart.
	mark := min(limit.Max, 1<<62) - 1 - uint64(rand.Uint32())
	if err := unix.Setrlimit(unix.RLIMIT_RTTIME, &unix.Rlimit{Cur: mark, Max: mark}); err != nil {
		return 0
	}
	return mark
}

// startTracked starts cmd and records it as a live child. The first call makes
// kode a child subreaper: a process that leaves its group (setsid, nohup plus
// a double fork) is then reparented to kode instead of init, where
// reapOrphans finds it.
func startTracked(cmd *exec.Cmd) error {
	subreaperOnce.Do(func() { _ = unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) })
	trackMu.Lock()
	defer trackMu.Unlock()
	mark := nextMark()
	if err := cmd.Start(); err != nil {
		return err
	}
	live[cmd.Process.Pid] = mark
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
// a running child belongs to that command and is left for its own sweep. So is
// one that made a session of its own, such as the daemon of a build tool, while
// the command whose mark it has runs. A direct child sharing kode's session (none
// in kode itself, but a test binary may start some) is left alone. It holds
// trackMu, so a child being started cannot be mistaken for an orphan.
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
			if !isLive && !inLiveSession && (c.ended || !ofLive(c.pid)) {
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

// ofLive reports whether pid was started by a command that still runs. One without a mark, or
// that kode may not look into, was not.
func ofLive(pid int) bool {
	var limit unix.Rlimit
	if err := unix.Prlimit(pid, unix.RLIMIT_RTTIME, nil, &limit); err != nil {
		return false
	}
	for _, mark := range live {
		if mark != 0 && mark == limit.Max {
			return true
		}
	}
	return false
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

type childProc struct {
	pid, sid int
	ended    bool // a zombie, which waits for somebody to ask how it ended
}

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
			out = append(out, childProc{pid: pid, sid: s, ended: string(f[0]) == "Z"})
		}
	}
	return out
}
