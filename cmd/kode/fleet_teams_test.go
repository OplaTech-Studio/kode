package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/fleet"
)

func TestASessionIsAtWorkWhileItsTeamIs(t *testing.T) {
	t.Parallel()
	r := newFleetRig(t, "")
	model := &teamModel{asked: map[string][]modelRequest{}}
	members := make(chan struct{}) // they get no answer before it is closed
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		raw, _ := io.ReadAll(q.Body)
		q.Body = io.NopCloser(bytes.NewReader(raw))
		if bytes.Contains(raw, []byte("custom_agent_instructions")) {
			select {
			case <-members:
			case <-q.Context().Done():
				return
			}
		}
		model.ServeHTTP(w, q)
	}))
	t.Cleanup(srv.Close)
	writePricedProviderConfig(t, r.home, srv.URL)

	id := r.start("/swarm look at this")
	row := r.wait(id, "at work for its team", func(row fleet.Session) bool { return strings.Contains(row.Summary, "at work: team 2/2") })
	if row.State != fleet.Working || row.InTurn {
		t.Errorf("the session is %s, in a turn: %v", row.State, row.InTurn)
	}
	close(members)
	row = r.waitState(id, fleet.Completed)
	if model.wait(t, "lead", 3); strings.Contains(row.Summary, "at work") {
		t.Errorf("its team has nothing to do, and it says %q", row.Summary)
	}
}

func TestARunThatIsBlockedNeedsTheUser(t *testing.T) {
	t.Parallel()
	tw := newTeamworkForTest(t)
	tw.app.teamworkRef.Store(tw)
	b := &bgSession{repl: &repl{app: tw.app}}
	done := fleet.Report{State: fleet.Completed, Summary: "it runs"}
	if got := b.beside(done); got != done {
		t.Errorf("without a run: %+v", got)
	}
	tw.run = &teamworkRun{id: "tw-1", passed: " 1/3"}
	if got := b.beside(done); got.State != fleet.Working || got.Summary != "at work: teamwork 1/3" {
		t.Errorf("while a run works: %+v", got)
	}
	tw.run, tw.blocked = nil, "milestone M1 has 1 problem left"
	if got := b.beside(done); got.State != fleet.NeedsInput || got.Waiting != fleet.WaitLimit || !strings.Contains(got.Summary, "1 problem left") {
		t.Errorf("with a blocked run: %+v", got)
	}
	if failed := (fleet.Report{State: fleet.Failed}); b.beside(failed) != failed {
		t.Error("a failed turn is hidden")
	}
}
