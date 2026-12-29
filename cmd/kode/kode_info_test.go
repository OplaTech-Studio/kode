package main

import (
	"strings"
	"sync"
	"testing"
)

// The model answers a question about kode from what the commands of the session show.
func TestTheModelSeesWhatKodeShowsOfItself(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	saw := map[string]string{}
	asked := ""
	r := newSwarmRig(t, "classic", func(_, last string) (calls, text string) {
		mu.Lock()
		defer mu.Unlock()
		if _, show, ok := strings.Cut(last, "kode, show "); ok {
			asked = show
			return toolCallJSON(0, "kode_info", map[string]any{"show": show}), ""
		}
		saw[asked] = last
		return "", "answered " + asked
	})
	send, out, end := r.open("")
	want := map[string]string{
		"status": "terminal: ", "usage": "input tokens", "context": "\n  tools ", "commands": "/swarm", "guide": "MEMORY\n- Facts",
		"memory": "memory sync: local only", "weather": "show is one of status",
	}
	for show := range want {
		send("kode, show " + show + "\r")
		waitForPlain(t, out, "answered "+show)
	}
	end()
	for show, text := range want {
		if got := saw[show]; !strings.Contains(got, text) {
			t.Errorf("%s: no %q in\n%s", show, text, got)
		}
	}
	if shown := plainOutput(out.String()); !strings.Contains(shown, "Kode(status)") {
		t.Errorf("the call does not say what was looked at:\n%s", shown)
	}
}
