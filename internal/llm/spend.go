package llm

import (
	"context"
	"errors"
	"fmt"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// ErrSpendCap is why a request was not sent: the spend cap is reached, or can
// no longer be checked.
var ErrSpendCap = errors.New("stopped by the spend cap")

// SetSpendCap stops chat requests once the usage recorded so far costs usd or
// more. It fails when a model kode is set up to use has no price to count.
func (r *Router) SetSpendCap(usd float64) error {
	r.mu.Lock()
	r.spendCap = usd
	r.mu.Unlock()
	for _, role := range []func() (Client, config.ModelSpec, error){r.Main, r.Fast, r.Compact} {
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

// cappedLocked is client, checking the spend cap when one is set.
func (r *Router) cappedLocked(client Client, spec config.ModelSpec) (Client, config.ModelSpec, error) {
	if r.spendCap <= 0 {
		return client, spec, nil
	}
	if !(spec.Pricing.InputPer1M > 0 && spec.Pricing.OutputPer1M > 0) { // NaN too
		return nil, config.ModelSpec{}, fmt.Errorf("%w: %s has no input and output pricing in ~/.kode/config.yaml, so its cost cannot be counted", ErrSpendCap, spec.Model)
	}
	return &cappedClient{Client: client, router: r}, spec, nil
}

// cappedClient checks the cap before each request. The cost of a request is
// known only after it, so the last one, and any that run beside it, may go
// over.
type cappedClient struct {
	Client
	router *Router
}

func (c *cappedClient) StreamChat(ctx context.Context, req ChatRequest, onEvent func(StreamEvent) error) (ChatResponse, error) {
	r := c.router
	r.mu.RLock()
	spent, limit, unmetered := r.summary.TotalCostUSD, r.spendCap, r.unmetered
	r.mu.RUnlock()
	switch {
	case unmetered:
		return ChatResponse{}, fmt.Errorf("%w: the provider reports no token usage, so the cost cannot be counted", ErrSpendCap)
	case spent >= limit:
		return ChatResponse{}, fmt.Errorf("%w: $%.4f spent of $%g", ErrSpendCap, spent, limit)
	}
	resp, err := c.Client.StreamChat(ctx, req, onEvent)
	counted := resp.HasUsage && resp.Usage.InputTokens > 0 && resp.Usage.OutputTokens > 0
	if err == nil && !counted && resp.Usage.ReportedCostUSD <= 0 {
		r.mu.Lock()
		r.unmetered = true
		r.mu.Unlock()
	}
	return resp, err
}
