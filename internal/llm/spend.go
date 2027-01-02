package llm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// ErrSpendCap is why a request was not sent: the spend cap is reached, or can
// no longer be checked.
var ErrSpendCap = errors.New("stopped by the spend cap")

// SetSpendCap stops chat requests once the usage recorded so far costs usd or
// more. It fails when a model kode is set up to use has no price to count and
// its provider does not report its cost itself, and the cap stays set then: who
// goes on all the same is still held to it by the models that can be counted.
func (r *Router) SetSpendCap(usd float64) error {
	r.mu.Lock()
	if !(usd > 0) {
		r.spendCap = 0
		r.mu.Unlock()
		return nil
	}
	r.spendCap = usd
	r.mu.Unlock()
	return r.checkPriced()
}

// SetGoalCap stops chat requests, beside SetSpendCap, once the usage recorded so far
// costs usd or more; 0 is no cap. It fails when a model that may answer has no
// price to count and its provider does not report its cost itself, leaving the
// previous cap untouched.
func (r *Router) SetGoalCap(usd float64) error {
	r.mu.Lock()
	if !(usd > 0) {
		r.goalCap = 0
		r.mu.Unlock()
		return nil
	}
	prev := r.goalCap
	r.goalCap = usd
	r.mu.Unlock()
	if err := r.checkPriced(); err != nil {
		r.mu.Lock()
		r.goalCap = prev
		r.mu.Unlock()
		return err
	}
	return nil
}

func (r *Router) checkPriced() error {
	for _, role := range []func() (Client, config.ModelSpec, error){r.Main, r.Strong, r.Fast, r.Compact} {
		if _, _, err := role(); err != nil {
			return err
		}
	}
	for _, name := range r.ModelsSnapshot().Main.Fallbacks {
		if _, _, err := r.Choice(name); err != nil {
			return err
		}
	}
	return nil
}

func hasPricing(p config.ModelPricing) bool {
	return p.InputPer1M > 0 && p.OutputPer1M > 0 // NaN too
}

func (r *Router) cappedLocked() bool { return r.spendCap > 0 || r.goalCap > 0 }

func (r *Router) canCountLocked(spec config.ModelSpec) bool {
	return hasPricing(spec.Pricing) || r.reportsCost[providerOrDefault(spec.Provider)]
}

func (r *Router) canMeterLocked(spec config.ModelSpec) error {
	if !r.canCountLocked(spec) {
		return fmt.Errorf("%w: %s has no input and output pricing in ~/.kode/config.yaml, so its cost cannot be counted", ErrSpendCap, spec.Model)
	}
	if why := r.unmetered[providerOrDefault(spec.Provider)]; why != "" {
		return fmt.Errorf("%w: %s", ErrSpendCap, why)
	}
	return nil
}

// SetTokenCaps stops chat requests once the usage recorded so far has that many
// input or output tokens; 0 is no cap.
func (r *Router) SetTokenCaps(input, output int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inputCap, r.outputCap = input, output
}

// CountFrom has the usage go on from what earlier processes of the session used,
// so that the caps are those of the session.
func (r *Router) CountFrom(used UsageSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.summary = used
}

// Part is what some requests of a session were for, other than the turns of its conversation. The
// Summary has them too.
type Part struct {
	What string
	Used UsageSummary
}

type partKey struct{}

// ForPart has what is asked with ctx counted as what too. Who works for somebody else, as the
// sub-agent of a member, is a part of that.
func ForPart(ctx context.Context, what string) context.Context {
	if ctx.Value(partKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, partKey{}, what)
}

// Parts are those parts, the most expensive first.
func (r *Router) Parts() []Part {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Part, 0, len(r.parts))
	for what, used := range r.parts {
		out = append(out, Part{what, used})
	}
	slices.SortFunc(out, func(a, b Part) int {
		return cmp.Or(cmp.Compare(b.Used.TotalCostUSD, a.Used.TotalCostUSD), cmp.Compare(b.Used.InputTokens, a.Used.InputTokens), cmp.Compare(a.What, b.What))
	})
	return out
}

// But is the Summary without what was counted as what.
func (r *Router) But(what string) UsageSummary {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.summary.Since(r.parts[what])
}

func (r *Router) countPart(ctx context.Context, spec config.ModelSpec, usage TokenUsage) {
	what, ok := ctx.Value(partKey{}).(string)
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.parts == nil {
		r.parts = map[string]UsageSummary{}
	}
	used := r.parts[what]
	used.add(spec, usage)
	r.parts[what] = used
}

// meteredLocked is client, counting its failed answers and checking the spend cap
// when one is set.
func (r *Router) meteredLocked(client Client, spec config.ModelSpec) (Client, config.ModelSpec, error) {
	if r.cappedLocked() {
		if err := r.canMeterLocked(spec); err != nil {
			return nil, config.ModelSpec{}, err
		}
	}
	return &meteredClient{Client: client, router: r, spec: spec}, spec, nil
}

// meteredClient checks the cap before each request. The cost of a request is
// known only after it, so the last one, and any that run beside it, may go
// over. The caller records the usage of an answer, and this client that of the
// tries that failed before it, which their provider counted all the same.
type meteredClient struct {
	Client
	router *Router
	spec   config.ModelSpec
}

type failedUsageKey struct{}

// CountFailedAnswer records what an answer has cost that then failed. An error is why
// there may be no other try.
func CountFailedAnswer(ctx context.Context, usage TokenUsage) error {
	if count, ok := ctx.Value(failedUsageKey{}).(func(TokenUsage) error); ok {
		return count(usage)
	}
	return nil
}

// checkCap returns an error when no request may be sent any more.
func (r *Router) checkCap(spec config.ModelSpec) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	switch in, out := r.summary.InputTokens, r.summary.OutputTokens; {
	case r.inputCap > 0 && in >= r.inputCap:
		return fmt.Errorf("%w: %d input tokens of %d", ErrSpendCap, in, r.inputCap)
	case r.outputCap > 0 && out >= r.outputCap:
		return fmt.Errorf("%w: %d output tokens of %d", ErrSpendCap, out, r.outputCap)
	}
	if !r.cappedLocked() {
		return nil
	}
	if err := r.canMeterLocked(spec); err != nil {
		return err
	}
	switch spent, limit := r.summary.TotalCostUSD, r.spendCap; {
	case limit > 0 && spent >= limit:
		return fmt.Errorf("%w: $%.4f spent of $%s", ErrSpendCap, spent, strconv.FormatFloat(limit, 'f', -1, 64))
	case r.goalCap > 0 && spent >= r.goalCap: // which counts what the session had cost before the goal, too
		return fmt.Errorf("%w: the goal has cost as much as it may", ErrSpendCap)
	}
	return nil
}

func (r *Router) noteMetering(spec config.ModelSpec, priced, reported, hasTokens bool) {
	prov := providerOrDefault(spec.Provider)
	r.mu.Lock()
	defer r.mu.Unlock()
	if reported {
		if r.reportsCost == nil {
			r.reportsCost = map[string]bool{}
		}
		r.reportsCost[prov] = true
		delete(r.unmetered, prov)
		return
	}
	switch {
	case !priced && r.cappedLocked():
		delete(r.reportsCost, prov)
		if r.unmetered == nil {
			r.unmetered = map[string]string{}
		}
		r.unmetered[prov] = "the provider reports no cost, so the cost cannot be counted"
	case priced && !hasTokens:
		if r.unmetered == nil {
			r.unmetered = map[string]string{}
		}
		r.unmetered[prov] = "the provider reports no token usage, so the cost cannot be counted"
	case priced && hasTokens:
		delete(r.unmetered, prov)
	}
}

// leastStream is how long an answer has to arrive for its speed to say something: some
// gateways hold it back and send it in one piece.
const leastStream = 300 * time.Millisecond

func (r *Router) countSpeed(ctx context.Context, tokens int, took time.Duration) {
	if tokens <= 0 || took < leastStream {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.summary.StreamedTokens += tokens
	r.summary.StreamTime += took
	what, _ := ctx.Value(partKey{}).(string)
	if used, ok := r.parts[what]; ok {
		used.StreamedTokens, used.StreamTime = used.StreamedTokens+tokens, used.StreamTime+took
		r.parts[what] = used
	}
}

// withInputOf is u with an estimate of what req has sent, when u is an estimate and nobody
// has named the input.
func (u TokenUsage) withInputOf(req ChatRequest) TokenUsage {
	if u.Estimated && u.InputTokens <= 0 {
		u.InputTokens = EstimateMessagesTokens(req.Messages) + EstimateToolsTokens(req.Tools)
	}
	return u
}

func (c *meteredClient) StreamChat(ctx context.Context, req ChatRequest, onEvent func(StreamEvent) error) (ChatResponse, error) {
	r := c.router
	if err := r.checkCap(c.spec); err != nil {
		return ChatResponse{}, err
	}
	ctx = context.WithValue(ctx, failedUsageKey{}, func(usage TokenUsage) error {
		usage = usage.withInputOf(req)
		r.countUsage(c.spec, usage)
		r.countPart(ctx, c.spec, usage)
		return r.checkCap(c.spec)
	})
	var began time.Time
	if notice := RetryNoticeFromContext(ctx); notice != nil || onEvent == nil {
		// An answer that nobody has seen any of may be asked for again once it broke off.
		ctx = WithRetryNotice(ctx, func(next Retry) {
			began = time.Time{}
			if notice != nil {
				notice(next)
			}
		})
	}
	resp, err := c.Client.StreamChat(ctx, req, func(ev StreamEvent) error {
		if began.IsZero() {
			began = time.Now()
		}
		if onEvent == nil {
			return nil
		}
		return onEvent(ev)
	})
	resp.Usage = resp.Usage.withInputOf(req)
	if resp.HasUsage {
		r.countPart(ctx, c.spec, resp.Usage)
	}
	if err == nil && !began.IsZero() && !resp.Usage.Estimated {
		r.countSpeed(ctx, resp.Usage.OutputTokens, time.Since(began))
	}
	// An answer that is empty or was withheld has no output to count.
	silent := resp.FinishReason == "content_filter" || resp.Message.Content == "" && resp.Message.ReasoningContent == "" && len(resp.Message.ToolCalls) == 0
	hasTokens := resp.HasUsage && resp.Usage.InputTokens > 0 && (resp.Usage.OutputTokens > 0 || silent)
	reported := resp.Usage.HasReportedCost && resp.Usage.ReportedCostUSD > 0
	if err == nil {
		r.noteMetering(c.spec, hasPricing(c.spec.Pricing), reported, hasTokens)
	}
	return resp, err
}
