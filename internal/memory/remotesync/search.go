package remotesync

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

const (
	// searchedFacts is how many facts are compared with each other for a question. With
	// 20, more of those that stand out were wrong and hardly more were right.
	searchedFacts = 10
	// standsOut is how much more alike than the middle one of them a fact has to
	// be. A search by meaning always finds something, and how alike unrelated texts
	// are differs from one embedding model to the next, so the others are the
	// measure; with fewer than comparable of them, enoughAlike is. When most of them
	// are about the question none stands out, so surelyAlike is enough for any.
	standsOut   = 0.10
	comparable  = 6
	enoughAlike = 0.45
	surelyAlike = 0.55

	searchTimeout = 10 * time.Second
	searchPause   = time.Minute
)

// moment is a time that several goroutines read and set.
type moment struct{ at atomic.Pointer[time.Time] }

func (m *moment) set(t time.Time) { m.at.Store(&t) }

func (m *moment) until() time.Time {
	if t := m.at.Load(); t != nil {
		return *t
	}
	return time.Time{}
}

type scoredFact struct {
	wireEdgeDTO
	Score *float64 `json:"score"`
	Sure  *bool    `json:"sure"` // nil from a server that does not judge
}

// foundFacts is the answer to a search. An older server does not say that its order
// is the best one: there the scores tell more.
type foundFacts struct {
	Facts     []scoredFact `json:"raw_edges"`
	BestFirst bool         `json:"best_first"`
}

// searchFacts asks for the current facts nearest in meaning (POST /memory/search).
func (c *Client) searchFacts(ctx context.Context, projectID, query string) (foundFacts, error) {
	var wire foundFacts
	patient := *c
	patient.timeout = max(c.timeout, searchTimeout) // the server embeds the question first
	err := patient.DoJSON(ctx, http.MethodPost, "/memory/search", map[string]any{
		"project_id": projectID, "query": query, "num_results": searchedFacts, "current_only": true,
	}, &wire)
	return wire, err
}

// SearchFacts returns up to limit current facts that mean what query asks for,
// the best first, also in another language and in other words. It asks nobody
// about trust. sure leaves those that the server is sure of, or where it does not judge
// those that stand out by their scores. judged reports that the server has said so of all
// facts there are: this machine has none that it does not know.
// After a failure it leaves the server alone for searchPause, or until a sync works
// again: whoever searches waits for it.
func (s *Syncer) SearchFacts(ctx context.Context, query string, limit int, sure bool) (facts []memory.FactRecord, judged bool, err error) {
	query = memory.ScrubSecrets(strings.TrimSpace(query))
	if !s.Enabled() || query == "" || s.now().Before(s.noSearch.until()) {
		return nil, false, nil
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return nil, false, err
	}
	if _, err := s.trust(ctx, key, false); err != nil {
		return nil, false, err
	}
	answer, err := s.client.searchFacts(ctx, ProjectIDForKey(key), query)
	if err != nil {
		s.noSearch.set(s.now().Add(searchPause))
		return nil, false, err
	}
	found := answer.Facts
	if !answer.BestFirst {
		found = nearest(found)
	}
	if sure {
		if judged = answer.judged(); judged {
			found = slices.DeleteFunc(found, func(f scoredFact) bool { return f.Sure == nil || !*f.Sure })
			unsent, err := s.store.UnsentFacts(ctx, key, 1)
			if err != nil {
				return nil, false, err
			}
			judged = len(unsent) == 0
		} else {
			found = outstanding(found)
		}
	}
	ids := make([]string, len(found))
	for i, f := range found {
		ids[i] = f.UUID
	}
	known, err := s.store.FactsByID(ctx, ids)
	if err != nil {
		return nil, false, err
	}
	var out []memory.FactRecord
	for _, f := range found {
		fact, here := known[f.UUID]
		if !here {
			sf, ok := f.toServerFact()
			if !ok {
				continue
			}
			fact = memory.FactRecord{
				ID: sf.UUID, Subject: sf.Source, Relation: sf.Relation, Object: sf.Target,
				Detail: sf.Fact, Origin: memory.OriginServer, ValidFrom: sf.ValidAt,
			}
		}
		// One that ended here is on its way to the server.
		if fact.InvalidatedAt == nil && len(out) < limit {
			out = append(out, fact)
		}
	}
	return out, judged, nil
}

// judged reports whether the server says of its facts which are sure.
func (a foundFacts) judged() bool {
	return a.BestFirst && len(a.Facts) > 0 && !slices.ContainsFunc(a.Facts, func(f scoredFact) bool { return f.Sure == nil })
}

// nearest are the facts with a score, the best first. The server leaves out what has
// nothing to do with the question. A question in one language and a fact in another are
// 0.2 to 0.45 alike where they belong together, less than what outstanding wants.
func nearest(found []scoredFact) []scoredFact {
	found = slices.DeleteFunc(found, func(f scoredFact) bool { return f.Score == nil })
	slices.SortStableFunc(found, func(a, b scoredFact) int { return cmp.Compare(*b.Score, *a.Score) })
	return found
}

// outstanding keeps of the facts found those that are clearly about the question, in
// their order.
func outstanding(found []scoredFact) []scoredFact {
	least := enoughAlike
	if near := nearest(slices.Clone(found)); len(near) >= comparable {
		least = min(*near[len(near)/2].Score+standsOut, surelyAlike)
	}
	return slices.DeleteFunc(found, func(f scoredFact) bool { return f.Score == nil || *f.Score < least })
}
