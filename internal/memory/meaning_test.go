package memory_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// The facts are in English and the question is in Vietnamese: only the server
// knows that they are about the same.
func TestAFactIsFoundByItsMeaning(t *testing.T) {
	t.Parallel()
	const question = "khách hàng thanh toán bằng gì"
	adyen := memory.FactRecord{ID: "srv-1", Subject: "checkout", Relation: "USES", Object: "Adyen", Detail: "checkout uses Adyen", Origin: memory.OriginServer}

	for name, tc := range map[string]struct {
		remote *fakeRemote
		found  int
	}{
		"the server finds it":        {remote: &fakeRemote{alike: []memory.FactRecord{adyen}}, found: 1},
		"the server has a fault":     {remote: &fakeRemote{searchErr: errors.New("HTTP 500")}},
		"the server does not answer": {remote: &fakeRemote{silent: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMemoryToolsFixture(t, nil, tc.remote)
			began := time.Now()
			out, n := recallSearch(t, f, question)
			if n != tc.found || strings.Contains(out.Content, "Adyen") != (tc.found > 0) {
				t.Errorf("recalled %d facts:\n%s", n, out.Content)
			}
			if took := time.Since(began); took > 10*time.Second {
				t.Errorf("the first message waited %v for the server", took)
			}
			raw, _ := json.Marshal(map[string]string{"query": question})
			if got, err := f.search.Execute(t.Context(), raw); err != nil || strings.Contains(got.Content, "Adyen") != (tc.found > 0) {
				t.Errorf("memory_search: %v\n%s", err, got.Content)
			}
		})
	}
}

// What a server has read out of kode's own sentence is that fact once more.
func TestAFactIsShownOnce(t *testing.T) {
	t.Parallel()
	twin := memory.FactRecord{ID: "srv-1", Subject: "Checkout", Relation: "USES_PROVIDER", Object: "Adyen", Origin: memory.OriginServer}
	f := newMemoryToolsFixture(t, nil, &fakeRemote{alike: []memory.FactRecord{twin}})
	upsertFact(t, f.graph, memory.FactInput{Subject: "checkout", Relation: "uses provider", Object: "Adyen", Detail: "since October"})
	if out, n := recallSearch(t, f, "checkout provider"); n != 1 {
		t.Errorf("recalled %d facts:\n%s", n, out.Content)
	}
}
