package remotesync_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

func TestAFactTheServerFailsAtIsSentAgainAtTheNextStart(t *testing.T) {
	t.Parallel()
	fake, plain := newFakeKodeServer(t, "mz-fake-key")
	var states sync.Map // job id -> state; others are not started yet
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, asked := strings.CutPrefix(r.URL.Path, "/memory/jobs/")
		if !asked {
			plain.Config.Handler.ServeHTTP(w, r)
			return
		}
		state, known := states.Load(id)
		if !known {
			state = "pending"
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","job":{"id":%q,"state":%q,"error":"quota used up"}}`, id, state)
	}))
	t.Cleanup(srv.Close)
	fx := newSyncFixture(t, srv.URL, "https://github.com/org/repo.git", 5*time.Second)
	ctx := t.Context()
	if err := fx.syncer.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{"Bad", "Good"} {
		if _, err := fx.graph.UpsertFact(ctx, memory.FactInput{Subject: subject, Relation: "is", Object: "fact"}); err != nil {
			t.Fatal(err)
		}
	}
	// check syncs and compares what the server has been sent and where it stands.
	check := func(when string, sent, taken, failed int) []ingestedJob {
		t.Helper()
		if err := fx.syncer.Sync(ctx); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		st, err := fx.graph.Stats(ctx)
		if err != nil {
			t.Fatal(err)
		}
		jobs := fake.ingestedMessages()
		if len(jobs) != sent || st.OutboxPending != 0 || st.OutboxTaken != taken || st.OutboxFailed != failed {
			t.Fatalf("%s: sent %d, stats %+v; want %d sent, %d taken, %d failed", when, len(jobs), st, sent, taken, failed)
		}
		if got, want := st.ServerFailure(), "1 fact failed at the server: quota used up"; failed > 0 && got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
		return jobs
	}

	jobs := check("sent", 2, 2, 0)
	check("not started yet", 2, 2, 0)
	states.Store(jobs[0].JobID, "failed")
	states.Store(jobs[1].JobID, "done")
	check("one failed", 2, 1, 1)
	check("the same session leaves it", 2, 1, 1)

	fx.syncer = fx.newSyncer(t, srv.URL, 5*time.Second)
	jobs = check("the next start", 3, 1, 1)
	if last := jobs[2]; last.Message != jobs[0].Message || last.JobID == jobs[0].JobID {
		t.Errorf("sent again: %+v, want the message of %+v as a new job", last, jobs[0])
	}
	states.Store(jobs[2].JobID, "done")
	check("worked through", 3, 0, 0)
}
