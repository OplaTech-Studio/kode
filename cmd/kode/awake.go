package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
)

// awakeCheck is how often kode looks whether agents are still at work; a
// computer waits for minutes before it sleeps.
const awakeCheck = 15 * time.Second

// awakeCommand is the program that keeps the computer awake as long as it runs,
// nil where there is none. It ends with this process, however that ends.
func awakeCommand(pid int) []string {
	id := strconv.Itoa(pid)
	for _, argv := range [][]string{
		{"caffeinate", "-i", "-w", id},
		{"systemd-inhibit", "--what=idle", "--who=kode", "--why=agents are at work", "tail", "--pid=" + id, "-f", "/dev/null"},
	} {
		if path, err := exec.LookPath(argv[0]); err == nil {
			return append([]string{path}, argv[1:]...)
		}
	}
	return nil
}

// agentsAtWork reports whether an agent works, in a turn or beside it. A command
// that goes on alone, such as a development server, is no reason to stay awake.
func (a *app) agentsAtWork() bool {
	tasks, _ := a.atWork()
	return a.turnsRunning.Load() > 0 || len(tasks) > 0 || a.goesOn.Load() != nil || a.looksAgain.Load() != nil
}

// stayAwake keeps the computer from falling asleep while working says that there
// is work, with one process for all of it, until ctx ends. A lid that is closed
// is stronger.
func stayAwake(ctx context.Context, argv []string, every time.Duration, working func() bool) {
	defer crash.Recover()
	var held *procgroup.Background
	release := func() {
		if held != nil {
			held.Kill()
			held = nil
		}
	}
	defer release()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !working() {
			release()
			continue
		}
		if held != nil && held.State().Running {
			continue
		}
		var err error
		held, err = procgroup.StartBackground(ctx, procgroup.Spec{Path: argv[0], Args: argv[1:], Env: config.MinimalChildEnv()}, procgroup.BackgroundOptions{MaxOutputBytes: 1 << 10})
		if err != nil {
			return // the work goes on without it
		}
	}
}

// startStayingAwake is stayAwake for this session, beside it. Its tools are there.
func (a *app) startStayingAwake(ctx context.Context) {
	if argv := awakeCommand(os.Getpid()); a.Config.Agent.KeepAwake && argv != nil {
		// Who goes on from the phone has left the computer, also while the session waits for them.
		go stayAwake(ctx, argv, awakeCheck, func() bool { return a.agentsAtWork() || a.remoteOn.Load() })
	}
}
