package remotesync_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

// searchFacts is POST /memory/search of memory-zone: every fact that is current,
// with the score that alike has for its object.
func (s *fakeKodeServer) searchFacts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProjectID   string `json:"project_id"`
		Query       string `json:"query"`
		CurrentOnly bool   `json:"current_only"`
		NumResults  int    `json:"num_results"`
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	if s.hang.Load() {
		<-r.Context().Done()
		return
	}
	time.Sleep(time.Duration(s.embeds.Load()))
	if err != nil || !req.CurrentOnly || req.NumResults != 10 || r.Header.Get("Authorization") != "Bearer "+s.apiKey {
		http.Error(w, `{"detail":"bad request"}`, http.StatusUnprocessableEntity)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, req.Query)
	type edge struct {
		fakeEdge
		Score *float64 `json:"score"`
		Sure  *bool    `json:"sure,omitempty"`
	}
	var out []edge
	for _, f := range s.factsByProj[req.ProjectID] {
		if f.InvalidAt == nil {
			e := edge{fakeEdge: f}
			if score, ok := s.alike[f.Target]; ok {
				e.Score = &score
			}
			if s.sure != "" {
				sure := s.sure == f.Target
				e.Sure = &sure
			}
			out = append(out, e)
		}
	}
	answer := map[string]any{"status": "success", "raw_edges": out}
	if s.bestFirst != nil {
		answer["best_first"] = true
		slices.SortFunc(out, func(a, b edge) int { return slices.Index(s.bestFirst, a.Target) - slices.Index(s.bestFirst, b.Target) })
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (f *syncFixture) means(t *testing.T, query string) []string {
	t.Helper()
	facts, _, err := f.syncer.SearchFacts(t.Context(), query, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, fact := range facts {
		out = append(out, fact.Object)
	}
	return out
}

func TestOnlyFactsThatStandOutAnswerAQuestion(t *testing.T) {
	t.Parallel()
	// Scores of a real multilingual model for twelve facts and one question each.
	related := map[string]float64{"Adyen": 0.51, "months": 0.38, "sessions": 0.35, "five": 0.30, "checksum": 0.29, "Chrome": 0.28, "libvips": 0.27}
	unrelated := map[string]float64{"Adyen": 0.33, "months": 0.41, "sessions": 0.39, "five": 0.37, "checksum": 0.33, "Chrome": 0.32, "libvips": 0.30}
	for name, tc := range map[string]struct {
		alike map[string]float64
		want  []string
	}{
		"one is about it":              {related, []string{"Adyen"}},
		"none is about it":             {unrelated, nil},
		"few facts, and one is":        {map[string]float64{"Adyen": 0.52, "months": 0.31}, []string{"Adyen"}},
		"few facts, and none is":       {map[string]float64{"Adyen": 0.38, "months": 0.31}, nil},
		"all are about it":             {map[string]float64{"Adyen": 0.66, "months": 0.64, "sessions": 0.63, "five": 0.62, "checksum": 0.61, "Chrome": 0.60, "libvips": 0.59}, []string{"Adyen", "months", "sessions"}},
		"the server tells no likeness": {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, url := newShopServer(t)
			server.alike = tc.alike
			fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
			for object := range related {
				if _, scored := tc.alike[object]; scored || tc.alike == nil {
					server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{UUID: "edge-" + object, Name: "IS", Source: "it", Target: object, Fact: "it is " + object})
				}
			}
			// Nothing is mirrored yet, as at the first message on a new machine.
			if got := fx.means(t, "khách hàng thanh toán bằng gì"); !slices.Equal(got, tc.want) {
				t.Errorf("found %v, want %v", got, tc.want)
			}
		})
	}
}

// A question and a fact in two languages are less alike than what stands out, and the
// first message of a conversation gets the nearest all the same.
func TestTheNearestFactsAnswerAQuestionInAnotherLanguage(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	server.alike = map[string]float64{"14 days": 0.31, "Leipzig": 0.24, "port 8443": 0.22, "Redis": 0.21}
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	for object := range server.alike {
		server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{UUID: "edge-" + object, Name: "IS", Source: "it", Target: object, Fact: "it is " + object})
	}
	facts, _, err := fx.syncer.SearchFacts(t.Context(), "Khách được hoàn tiền trong bao lâu?", 3, false)
	if err != nil || len(facts) != 3 || facts[0].Object != "14 days" || facts[1].Object != "Leipzig" {
		t.Errorf("found %+v, %v", facts, err)
	}
	if got := fx.means(t, "Khách được hoàn tiền trong bao lâu?"); got != nil {
		t.Errorf("in the middle of a conversation: %v", got)
	}
}

// A server that knows words and meaning puts the best first, which its scores, for the
// meaning only, do not say. While it knows words only it has no scores.
func TestTheOrderOfAServerThatPutsTheBestFirstIsKept(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		alike       map[string]float64
		found, sure []string
	}{
		"words and meaning": {map[string]float64{"Redis": 0.40, "Leipzig": 0.62, "port 8443": 0.58, "14 days": 0.2}, []string{"Redis", "port 8443", "Leipzig"}, []string{"port 8443", "Leipzig"}},
		"words only":        {nil, []string{"Redis", "port 8443", "Leipzig"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, url := newShopServer(t)
			server.alike, server.bestFirst = tc.alike, []string{"Redis", "port 8443", "Leipzig", "14 days"}
			fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
			for _, object := range server.bestFirst {
				server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{UUID: "edge-" + object, Name: "IS", Source: "it", Target: object, Fact: "it is " + object})
			}
			facts, _, err := fx.syncer.SearchFacts(t.Context(), "fix_queue", 3, false)
			var found []string
			for _, f := range facts {
				found = append(found, f.Object)
			}
			if err != nil || !slices.Equal(found, tc.found) {
				t.Errorf("found %v, %v, want %v", found, err, tc.found)
			}
			if got := fx.means(t, "fix_queue"); !slices.Equal(got, tc.sure) {
				t.Errorf("surely about it: %v, want %v", got, tc.sure)
			}
		})
	}
}

// A server that judges knows better than the scores, also when it is sure of nothing.
func TestOnlyWhatTheServerIsSureOfAnswersUnasked(t *testing.T) {
	t.Parallel()
	for sure, want := range map[string][]string{"Redis": {"Redis"}, "none": nil} {
		t.Run(sure, func(t *testing.T) {
			t.Parallel()
			server, url := newShopServer(t)
			server.alike, server.bestFirst, server.sure = map[string]float64{"Redis": 0.40, "Leipzig": 0.70}, []string{"Redis", "Leipzig"}, sure
			fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
			for _, object := range server.bestFirst {
				server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{UUID: "edge-" + object, Name: "IS", Source: "it", Target: object, Fact: "it is " + object})
			}
			facts, judged, err := fx.syncer.SearchFacts(t.Context(), "fix_queue", 3, true)
			if err != nil || !judged || len(facts) != len(want) || len(want) == 1 && facts[0].Object != want[0] {
				t.Errorf("found %+v, judged %v, %v; want %v", facts, judged, err, want)
			}
		})
	}
}

// What the server cannot know it does not judge: a fact that waits to be sent, and all of
// them when it has found none.
func TestTheServerJudgesOnlyWhatItHas(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	server.alike, server.bestFirst, server.sure = map[string]float64{"Redis": 0.40}, []string{"Redis"}, "none"
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	judges := func(want bool) {
		t.Helper()
		if facts, judged, err := fx.syncer.SearchFacts(t.Context(), "fix_queue", 3, true); err != nil || judged != want || len(facts) != 0 {
			t.Errorf("found %+v, judged %v, %v; want %v", facts, judged, err, want)
		}
	}
	judges(false)
	server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{UUID: "edge-Redis", Name: "IS", Source: "it", Target: "Redis", Fact: "it is Redis"})
	judges(true)
	fx.save(t, memory.FactInput{Subject: "ledger", Relation: "rounds", Object: "half even"})
	judges(false)
	fx.sync(t)
	judges(true)
	fx.save(t, memory.FactInput{Subject: "ledger", Relation: "is", Object: refusedWord}) // the server will not take it
	fx.sync(t)
	judges(false)
}

func TestAFactThatEndedHereIsNotFoundOnTheServer(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	server.alike = map[string]float64{"Stripe": 0.8, "Fargate": 0.7}
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	stripe := fx.save(t, memory.FactInput{Subject: "checkout", Relation: "uses", Object: "Stripe"})
	fx.save(t, memory.FactInput{Subject: "api", Relation: "runs_on", Object: "Fargate", Detail: "my own words"})
	fx.sync(t)
	if _, err := fx.graph.Invalidate(t.Context(), stripe, "moved"); err != nil {
		t.Fatal(err)
	}
	facts, _, err := fx.syncer.SearchFacts(t.Context(), "payments, key sk-abcdefghijklmnopqrstuv", 3, true)
	if err != nil || len(facts) != 1 || facts[0].Object != "Fargate" || facts[0].Detail != "my own words" || facts[0].Origin != memory.OriginLocal {
		t.Errorf("found %+v, %v", facts, err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.asked) != 1 || strings.Contains(server.asked[0], "sk-abc") {
		t.Errorf("the server was asked %q", server.asked)
	}
}

// A backup from before is shorter than what was read of the server.
func TestARestoredBackupIsReadAnew(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	fx := newSyncFixture(t, url, shopOrigin, 2*time.Second)
	project := remotesync.ProjectIDForKey(shopKey)
	server.putServerFact(project, fakeEdge{UUID: "edge-1", Name: "IS", Source: "api", Target: "old"})
	fx.save(t, memory.FactInput{Subject: "api", Relation: "runs_on", Object: "Fargate"})
	fx.sync(t)
	fx.sync(t)

	server.mu.Lock()
	clear(server.factsByProj)
	clear(server.feedByProj)
	clear(server.nextSeqByProj)
	server.mu.Unlock()
	server.putServerFact(project, fakeEdge{UUID: "edge-2", Name: "IS", Source: "api", Target: "restored"})
	if err := fx.syncer.Sync(t.Context()); err == nil {
		t.Fatal("nothing was noticed")
	}
	fx.sync(t)
	if got := fx.recalls(t, "api"); !slices.Equal(got, []string{"Fargate", "restored"}) {
		t.Errorf("recalls %v", got)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.factsByProj[project]) != 2 {
		t.Errorf("the server did not get the fact of this machine again: %v", server.factsByProj[project])
	}
}

// The server embeds the question before it can answer, which takes longer than a sync
// may. One that fails is asked again after a while, not never.
func TestAQuestionHasTimeAndIsAskedAgain(t *testing.T) {
	t.Parallel()
	server, url := newShopServer(t)
	server.alike = map[string]float64{"Stripe": 0.8}
	server.putServerFact(remotesync.ProjectIDForKey(shopKey), fakeEdge{UUID: "edge-1", Name: "USES", Source: "checkout", Target: "Stripe", Fact: "checkout uses Stripe"})
	server.embeds.Store(int64(600 * time.Millisecond))
	fx := newSyncFixture(t, url, shopOrigin, 200*time.Millisecond)
	if got := fx.means(t, "payments"); !slices.Equal(got, []string{"Stripe"}) {
		t.Errorf("a slow answer: %v", got)
	}
}
