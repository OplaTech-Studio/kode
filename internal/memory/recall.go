package memory

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	// recallLimit is how many facts an automatic recall shows at most.
	recallLimit = 8
	// recallMaxBytes keeps an automatic recall near 1.5k tokens.
	recallMaxBytes = 6000
	// recallDetailBytes clips each fact's detail; memory_search shows it whole.
	recallDetailBytes = 300
	// laterLimit and laterTerms are how many facts a recall in the middle of a
	// conversation shows, and how many words one has to share with the message.
	laterLimit   = 3
	laterTerms   = 2
	recallHeader = "Facts recalled automatically for this request; verify before relying on them."
)

// recall answers the memory_search the agent loop runs by itself on the
// first message of a session. It reads the local graph (server facts already
// mirrored there included) and what the memory server finds by meaning, never
// asks the user anything, keeps of the first the facts that share a word with the
// query, and scrubs credentials, because the model did not ask for this text. The
// first message of a project with only a few facts gets all of them.
func (t *memorySearchTool) recall(ctx context.Context, query string, rec *agent.MemoryRecall) (tools.CallOutput, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return tools.CallOutput{Content: "memory_search: empty recall query", IsError: true}, nil
	}
	if rec.Known != nil {
		if held, err := t.opts.Engine.Search(ctx, "", 1); err == nil && len(held) == 0 {
			return tools.CallOutput{Content: recallHeader + "\nnone", Summary: foundSummary(nil, nil)}, nil
		}
	}
	server, cancel := context.WithTimeout(ctx, meaningWait) // for all that is waited for
	defer cancel()
	alike := t.byMeaning(server, cmp.Or(rec.Question, query), rec.Known != nil)
	facts, err := t.opts.Engine.Search(ctx, query, maxToolSearchLimit)
	named, judged := alike()
	if err != nil {
		if ctx.Err() != nil {
			return tools.CallOutput{}, ctx.Err()
		}
		return formatToolFailure("memory_search", err), nil
	}
	if rec.Known == nil {
		few, empty := t.fewFacts(ctx, server)
		rec.Empty = empty
		facts = mergeFacts(recallLimit, named, relevantFacts(query, facts, recallLimit, 1), few)
	} else {
		here := relevantFacts(query, facts, len(facts), laterTerms)
		if judged {
			here = nil // two words in common say less than the server does, which has these facts too
		}
		facts = mergeFacts(len(named)+len(here), named, here)
		facts = slices.DeleteFunc(facts, func(f FactRecord) bool { return rec.Known(f.ID) })
		facts = facts[:min(len(facts), laterLimit)]
	}
	clipFacts(facts)
	var talks []PastTalk
	if rec.Known == nil {
		if talks, err = t.pastTalks(ctx, query); err != nil {
			return tools.CallOutput{}, err
		}
	}
	content := formatMemorySearchOutput(query, facts, "") + formatPastTalks(talks)
	for len(facts) > 1 && len(content) > recallMaxBytes {
		facts = facts[:len(facts)-1]
		content = formatMemorySearchOutput(query, facts, "") + formatPastTalks(talks)
	}
	rec.Facts = len(facts) + len(talks)
	tell(ctx, facts)
	return tools.CallOutput{
		Content: ScrubSecrets(recallHeader + "\n" + content),
		Summary: foundSummary(facts, talks),
	}, nil
}

// fewFacts returns all facts of a project that has no more than a recall shows, or
// none. A search by words misses what the question asks for in other words or in
// another language, and a server that knows better may be away; that costs more than
// some lines too many. On a machine that is new to the project they are on their way
// from the server, which is waited for until server ends. empty reports that there is
// none for sure.
func (t *memorySearchTool) fewFacts(ctx, server context.Context) (few []FactRecord, empty bool) {
	all, err := t.opts.Engine.Search(ctx, "", recallLimit+1)
	settled := true
	if rs := t.opts.remoteSync(); err == nil && len(all) == 0 && rs != nil {
		settled = rs.Settle(server)
		all, err = t.opts.Engine.Search(ctx, "", recallLimit+1)
	}
	if err != nil || len(all) > recallLimit {
		return nil, false
	}
	return all, len(all) == 0 && settled
}

// clipFacts makes facts ready for a model that did not ask for them. They are
// scrubbed before the clip, which can cut a credential below the length its
// pattern needs.
func clipFacts(facts []FactRecord) {
	for i, f := range facts {
		facts[i].Object = ScrubFactObject(f.Subject, f.Relation, f.Object)
		facts[i].Detail = ScrubSecrets(f.Detail)
		if len(facts[i].Detail) > recallDetailBytes {
			facts[i].Detail = textutil.TruncateUTF8(facts[i].Detail, recallDetailBytes) + "..."
		}
	}
}

// relevantFacts keeps, in search order, up to limit facts that share least terms
// with query. The graph search also returns facts two relations away from a
// loosely matching entity; those are fine when the model asks, but not worth
// injecting unasked.
// ponytail: word overlap, not a score; use bm25 or embeddings here if the
// cut-off lets too much through.
func relevantFacts(query string, facts []FactRecord, limit, least int) []FactRecord {
	terms := recallTerms(query)
	var out []FactRecord
	for _, f := range facts {
		if len(out) == limit {
			break
		}
		if sharedTerms(terms, recallTerms(f.Subject+" "+f.Relation+" "+f.Object+" "+f.Detail)) >= least {
			out = append(out, f)
		}
	}
	return out
}

// recallTerms splits s into lower-case words of at least 3 letters, also
// across '_', '-', '.' and camelCase humps.
func recallTerms(s string) []string {
	var out []string
	for field := range strings.FieldsFuncSeq(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(field) >= 3 {
			out = append(out, strings.ToLower(field))
		}
		runes := []rune(field)
		start := 0
		for i := 1; i <= len(runes); i++ {
			if i < len(runes) && (!unicode.IsLower(runes[i-1]) || !unicode.IsUpper(runes[i])) {
				continue
			}
			if start > 0 || i < len(runes) { // a camelCase part, not the whole field
				if i-start >= 3 {
					out = append(out, strings.ToLower(string(runes[start:i])))
				}
			}
			start = i
		}
	}
	return out
}

// sharedTerms counts the terms of a that equal one of b, or where one is a prefix
// of the other and at least 4 letters long ("test" and "tests").
func sharedTerms(a, b []string) int {
	n := 0
	for _, x := range a {
		if slices.ContainsFunc(b, func(y string) bool {
			return x == y || min(len(x), len(y)) >= 4 && (strings.HasPrefix(x, y) || strings.HasPrefix(y, x))
		}) {
			n++
		}
	}
	return n
}
