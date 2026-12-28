package memory

import (
	"context"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	// meaningLimit is how many facts a search takes from the memory server, whose
	// best ones are the ones that count.
	meaningLimit = 3
	// meaningWait is how long a search waits for them. A server that has a provider make
	// the embedding of the question took one second, and 1.5 for one in ten.
	meaningWait = 2500 * time.Millisecond
	// laterWait is that for a message in the middle of a conversation, which seldom gets
	// anything out of it.
	laterWait = 1500 * time.Millisecond
)

// byMeaning asks the memory server which facts mean what query asks for, in other
// words or another language, while the caller searches here. The func waits for
// the answer: none without a server, and none when it is late or away. sure leaves out
// those that are not clearly about it, and judged is what RemoteSync says about that.
func (t *memorySearchTool) byMeaning(ctx context.Context, query string, sure bool) func() (facts []FactRecord, judged bool) {
	rs := t.opts.remoteSync()
	if rs == nil || strings.TrimSpace(query) == "" {
		return func() ([]FactRecord, bool) { return nil, false }
	}
	wait := meaningWait
	if sure {
		wait = laterWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	type answer struct {
		facts  []FactRecord
		judged bool
	}
	found := make(chan answer, 1)
	go func() {
		defer crash.Recover()
		defer cancel()
		facts, judged, err := rs.SearchFacts(ctx, query, meaningLimit, sure)
		if err != nil {
			facts, judged = nil, false // the search here has its own result
		}
		found <- answer{facts, judged}
	}()
	return func() ([]FactRecord, bool) {
		a := <-found
		return a.facts, a.judged
	}
}

// mergeFacts joins lists in order up to limit, each fact once: one that a server
// has read out of a sentence says the same as the one it was made from.
func mergeFacts(limit int, lists ...[]FactRecord) []FactRecord {
	seen := map[string]bool{}
	var out []FactRecord
	for _, facts := range lists {
		for _, f := range facts {
			said := strings.ToLower(strings.NewReplacer("_", " ").Replace(f.Subject + "\x00" + f.Relation + "\x00" + f.Object))
			if len(out) == limit || seen[f.ID] || seen[said] {
				continue
			}
			seen[f.ID], seen[said] = true, true
			out = append(out, f)
		}
	}
	return out
}
