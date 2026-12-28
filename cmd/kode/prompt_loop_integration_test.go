//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openChangedRepo opens a session in a git checkout with an uncommitted change.
func openChangedRepo(t *testing.T, srv *loopServer, tui string, interrupt <-chan os.Signal) (send func(string), out *lockedTestBuf, end func()) {
	t.Helper()
	base := t.TempDir()
	homeDir, repoDir := filepath.Join(base, "home"), filepath.Join(base, "repo")
	initWorktreeTestRepo(t, repoDir)
	put(t, repoDir, "README.md", "base\nmore\n", 0o644)
	writeTestProviderConfig(t, homeDir, srv.URL)
	appendConfig(t, homeDir, "ui:\n  tui: "+tui+"\n")
	return openSession(t, cliOptions{CWD: repoDir, HomeDir: homeDir, InterruptCh: interrupt})
}

// diffKeys are the keys of the two viewers of /diff: one that shows it reads
// keys, with what it then shows, and the one that closes it.
var diffKeys = map[string]struct{ ready, shows, quit string }{
	"classic":    {ready: "\x1b[B", shows: "> 2. Done", quit: "2"},
	"fullscreen": {ready: "]", shows: "no comments on this revision", quit: "q"},
}

func TestIntegrationLoopOfDiffStopsWithCtrlCInTheViewer(t *testing.T) {
	t.Parallel()
	for tui, keys := range diffKeys {
		t.Run(tui, func(t *testing.T) {
			t.Parallel()
			send, out, end := openChangedRepo(t, newLoopServer(t, 0), tui, nil)
			send("/loop 1s x5 /diff\r")
			waitForOutput(t, out, "README.md · +1 -0")
			pressUntil(t, send, out, keys.ready, keys.shows)
			closed := len(out.String())
			send(keys.quit)
			waitForOutput(t, out, "loop 1/5, next ")
			for deadline := time.Now().Add(30 * time.Second); !strings.Contains(out.String()[closed:], "README.md · +1 -0"); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("closing the viewer ended the loop:\n%s", out.String()[closed:])
				}
			}
			pressUntil(t, send, out, keys.ready, keys.shows)
			send("\x03")
			waitForOutput(t, out, "loop stopped after 2 of 5 runs")
			end()
		})
	}
}

// Outside a loop, Ctrl+C only closes the viewer.
func TestIntegrationCtrlCInTheViewerKeepsTheComments(t *testing.T) {
	t.Parallel()
	for tui, comment := range map[string][]string{
		"classic":    {"1", "1\r", "why this?\r"},
		"fullscreen": {"c", "why this?\r"},
	} {
		t.Run(tui, func(t *testing.T) {
			t.Parallel()
			keys, srv := diffKeys[tui], newLoopServer(t, 0)
			send, out, end := openChangedRepo(t, srv, tui, nil)
			send("/diff\r")
			waitForOutput(t, out, "README.md · +1 -0")
			pressUntil(t, send, out, keys.ready, keys.shows)
			for _, key := range comment {
				send(key)
			}
			waitForOutput(t, out, "comment saved")
			if tui == "classic" { // the dialog opens again
				pressUntil(t, send, out, keys.ready, "> 2. Send 1 comment to kode")
			}
			send("\x03")
			waitForOutput(t, out, "1 comment for kode with your next message")
			send("go on\r")
			waitForOutput(t, out, "answer 1")
			end()
			if len(srv.bodies) != 1 || !strings.Contains(srv.bodies[0], "why this?") || strings.Contains(out.String(), "interrupted") {
				t.Errorf("the model was sent %q, output:\n%s", srv.bodies, out.String())
			}
		})
	}
}

func TestIntegrationLoopOfReviewStops(t *testing.T) {
	bin := t.TempDir()
	started := filepath.Join(bin, "started")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, tc := range map[string]struct{ gh, reason string }{
		"gh fails":         {"echo 'no such pull request' >&2\nexit 1\n", "no such pull request"},
		"ctrl+c during gh": {": > '" + started + "'\nexec sleep 60\n", "interrupted"},
	} {
		t.Run(name, func(t *testing.T) {
			put(t, bin, "gh", "#!/bin/sh\n"+tc.gh, 0o755)
			srv, interrupt := newLoopServer(t, 0), make(chan os.Signal, 1)
			send, out, end := openChangedRepo(t, srv, "classic", interrupt)
			send("/loop 1m x5 /review 47\r")
			if tc.reason == "interrupted" {
				for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					if _, err := os.Stat(started); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("gh did not start:\n%s", out.String())
					}
				}
				interrupt <- os.Interrupt
			}
			waitForOutput(t, out, tc.reason)
			waitForOutput(t, out, "loop stopped after 1 of 5 runs")
			end()
			if got := srv.requests(); len(got) != 0 {
				t.Errorf("the model was sent %q", got)
			}
		})
	}
}
