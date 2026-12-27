package agent

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// subagentInputShare is how many times the input tokens of one turn all
// sub-agents of that turn may send together. Each has the cap of a turn for
// itself, so without this a turn could spend it once for every sub-agent.
const subagentInputShare = 3

// turnSpend counts the input tokens a turn sends against its cap and, in a
// sub-agent, against the cap it shares.
type turnSpend struct {
	sent, limit int
	shared      *subagentSpend // nil in the main agent
	repeated    repeatedSteps
	alone       loneSteps
}

// subagentSpend is what the sub-agents of one turn of the main agent sent.
type subagentSpend struct {
	sent  atomic.Int64
	limit int64
}

type subagentSpendKey struct{}

// startSpend opens the account of a turn. The main agent opens the one its
// sub-agents share too, and passes it to them in the context.
func (l *Loop) startSpend(ctx context.Context) (context.Context, *turnSpend) {
	spend := &turnSpend{limit: l.maxTurnInput}
	if l.isSubagent {
		spend.shared = sharedSpend(ctx)
		return ctx, spend
	}
	return context.WithValue(ctx, subagentSpendKey{}, &subagentSpend{limit: subagentInputShare * int64(l.maxTurnInput)}), spend
}

func sharedSpend(ctx context.Context) *subagentSpend {
	shared, _ := ctx.Value(subagentSpendKey{}).(*subagentSpend)
	return shared
}

// add counts the input of one request. A step sends the whole conversation
// again, nearly all of it from the provider's cache, so tokens from there count
// only for the part of the price that they cost.
func (s *turnSpend) add(usage llm.TokenUsage, price config.ModelPricing) {
	in := max(0, usage.InputTokens)
	cached := min(max(0, usage.CachedInputTokens), in)
	in += int(float64(cached)*cachedShare(price)) - cached
	s.sent += in
	if s.shared != nil {
		s.shared.sent.Add(int64(in))
	}
}

// cachedShare is the price of a cached token as a share of that of a new one.
func cachedShare(price config.ModelPricing) float64 {
	if price.InputPer1M <= 0 || price.CachedPer1M <= 0 {
		return 0.1 // what most providers ask
	}
	return min(1, price.CachedPer1M/price.InputPer1M)
}

// stopNote says why the turn may send no more, or "".
func (s *turnSpend) stopNote() string {
	if s.sent >= s.limit {
		return fmt.Sprintf("[stopped: this turn sent %d input tokens (cached ones count by their price), over the cap of %d]", s.sent, s.limit)
	}
	return s.shared.stopNote()
}

func (s *subagentSpend) stopNote() string {
	if s == nil || s.sent.Load() < s.limit {
		return ""
	}
	return fmt.Sprintf("[stopped: the sub-agents of this turn sent %d input tokens together, over their cap of %d]", s.sent.Load(), s.limit)
}
