package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/fleet"
)

// awayJudge is the second model of the sessions of a rig. It gives no yes and no no to the first
// questions, then its quota is used up for an hour, and once it is back it says yes.
type awayJudge struct {
	first int32
	asked atomic.Int32
	back  atomic.Bool
}

// judgedBy gives the rig a model that plays the agent, and a second one.
func (r *fleetRig) judgedBy(first int32, extra string, play func(last string) (calls, text string)) *awayJudge {
	r.t.Helper()
	j := &awayJudge{first: first}
	model := &teamModel{asked: map[string][]modelRequest{}, play: func(_, last string) (calls, text string) {
		if strings.HasPrefix(last, "What the user typed") {
			if j.back.Load() {
				return "", `{"allow": true, "reason": "asked for"}`
			}
			return "", "hm"
		}
		return play(last)
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return
		}
		if bytes.Contains(body, []byte("You decide in place of the user")) {
			if j.asked.Add(1) > j.first && !j.back.Load() {
				w.Header().Set("Retry-After", "3600")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"the quota is used up"}}`)
				return
			}
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		model.ServeHTTP(w, req)
	}))
	r.t.Cleanup(srv.Close)
	writePricedProviderConfig(r.t, r.home, srv.URL)
	appendConfig(r.t, r.home, extra)
	return j
}

func inAuto(d *dispatch) { d.opts.PermissionMode = "auto" }

func online(command string) string {
	return toolCallJSON(0, "bash", map[string]any{"command": command, "network": true})
}

// A session that waits for the second model works as little as one that waits for its user, and may do
// so all night. Of those that may work at the same time it is none.
func TestASessionThatWaitsForTheSecondModelLetsOthersWork(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.judgedBy(2, "agents:\n  max_running: 1\npermissions:\n  auto_wait: 50ms\n", func(last string) (calls, text string) {
		switch {
		case strings.HasSuffix(last, "send both"):
			return online("echo one"), ""
		case strings.Contains(last, "nobody answered"):
			return online("echo two"), "" // nobody is there, so the user is not even asked
		}
		return "", "over: " + last
	})
	id := r.start("send both", inAuto)
	waits := func(row fleet.Session) bool {
		return row.InTurn && row.Waiting == fleet.WaitProvider && strings.HasPrefix(row.Summary, "asks again at ") && strings.HasSuffix(row.Summary, "the quota is used up (HTTP 429)")
	}
	r.wait(id, "at its second question", waits)
	r.waitState(r.start("look around", inAuto), fleet.Completed)
	if row := r.row(id); !waits(row) {
		t.Errorf("the first one is at %+v", row)
	}
}

// Who was away for one question is asked the next once they have written, also from another device.
func TestWhoWritesFromElsewhereIsAskedAgain(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	r.judgedBy(100, "permissions:\n  auto_wait: 1s\n", func(last string) (calls, text string) {
		if strings.HasSuffix(last, "send it") {
			return online("echo one"), ""
		}
		return "", "over: " + last
	})
	id := r.start("send it", inAuto)
	if row := r.waitState(id, fleet.Completed); !strings.Contains(row.Result, "nobody answered") {
		t.Fatalf("it ends with %q", row.Result)
	}
	r.send(id, "please send it")
	if row := r.waitState(id, fleet.NeedsInput); row.Waiting != fleet.WaitPermission {
		t.Errorf("it waits for %+v", row)
	}
}
