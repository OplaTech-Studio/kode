//go:build integration

package main

import (
	"strings"
	"testing"
	"time"
)

// A question that the user asks while the model waits for a command is answered at once: the
// wait ends, and no other one begins before there is an answer.
func TestIntegrationNobodyWaitsWhileTheUserHasNoAnswer(t *testing.T) {
	t.Parallel()
	wait := func() string {
		return toolCallJSON(0, "bash_output", map[string]any{"id": "bg_1", "filter": "never", "wait_seconds": 60})
	}
	refused := make(chan string, 1)
	r := newSwarmRig(t, "fullscreen", func(who, last string) (calls, text string) {
		switch {
		case who != "lead":
			return "", ""
		case strings.HasSuffix(last, "deploy it"):
			return toolCallJSON(0, "bash", map[string]any{"command": "sleep 45", "run_in_background": true}), ""
		case strings.Contains(last, "started background process"), strings.HasSuffix(last, "what is seven?"):
			return wait(), "" // it says nothing to the user first
		case strings.Contains(last, "has no answer yet"):
			select {
			case refused <- last:
			default:
			}
			return "", "seven is a number"
		}
		return "", ""
	})
	send, out, end := openSession(t, cliOptions{CWD: r.dir, HomeDir: r.home, PermissionMode: "auto"})
	send("deploy it\r")
	waitForPlain(t, out, "started bg_1")
	time.Sleep(time.Second) // it waits by now, and if not, the question comes even earlier
	began := time.Now()
	send("what is seven?\r")
	waitForPlain(t, out, "seven is a number")
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("the user waited %s for an answer", took)
	}
	select {
	case <-refused:
	default:
		t.Error("the model was not told why its wait ended")
	}
	end()
}
