package llm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// UsageSummary aggregates session-wide token consumption, cache efficiency, and cost.
type UsageSummary struct {
	Turns             int
	LastPromptTokens  int
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	EmbeddingTokens   int
	TotalCostUSD      float64
	HasCostUSD        bool
	// StreamedTokens are the output tokens of the answers whose arrival took
	// StreamTime, from the first piece to the end.
	StreamedTokens int
	StreamTime     time.Duration
}

// TokensPerSecond is how fast the models wrote, 0 when that is not known.
func (s UsageSummary) TokensPerSecond() float64 {
	if s.StreamTime <= 0 {
		return 0
	}
	return float64(s.StreamedTokens) / s.StreamTime.Seconds()
}

// Since is what was used after before was taken.
func (s UsageSummary) Since(before UsageSummary) UsageSummary {
	s.Turns -= before.Turns
	s.InputTokens -= before.InputTokens
	s.CachedInputTokens -= before.CachedInputTokens
	s.OutputTokens -= before.OutputTokens
	s.EmbeddingTokens -= before.EmbeddingTokens
	s.StreamedTokens -= before.StreamedTokens
	s.StreamTime -= before.StreamTime
	s.TotalCostUSD -= before.TotalCostUSD
	s.HasCostUSD = s.HasCostUSD && s.TotalCostUSD > 0 // the model of now may have no price
	return s
}

// CacheHitRatio returns the percentage (0..100) of input tokens served from prompt cache.
func (s UsageSummary) CacheHitRatio() float64 {
	if s.InputTokens <= 0 {
		return 0
	}
	return (float64(s.CachedInputTokens) / float64(s.InputTokens)) * 100.0
}

// Router resolves role-specific models (main, fast, compact, embedding) to their
// configured provider clients and tracks cumulative session usage.
type Router struct {
	clients map[string]Client

	mu      sync.RWMutex
	models  config.ModelsConfig
	summary UsageSummary
	parts   map[string]UsageSummary
	// spendCap is the most to spend in USD, 0 for no cap; unmetered names providers
	// whose answers could not be counted, and reportsCost those that report their own cost.
	spendCap float64
	goalCap  float64 // the same for a goal of the session, beside spendCap
	// inputCap and outputCap are SetTokenCaps; 0 is no cap.
	inputCap, outputCap int
	unmetered           map[string]string
	reportsCost         map[string]bool
	// failed are the main models FailOver replaced since the user last chose
	// one, which is first.
	failed map[string]bool
	first  config.ModelSpec
	// left is the last backup, which first took over from. Until it answers again there is
	// no second time: the two would ask in turns for ever.
	left string
	// comeBack is when first may be asked again, see ComeBack.
	comeBack time.Time
	// down says until when the main model does the work of a tier that could not
	// answer.
	down       map[string]time.Time
	onFailOver func(tier string, from, to config.ModelSpec, why error)
	switched   chan struct{} // see Switched
}

// NewRouter constructs a Router from named provider clients and model bindings.
func NewRouter(clients map[string]Client, models config.ModelsConfig) (*Router, error) {
	if len(clients) == 0 {
		return nil, errors.New("llm router requires at least one provider client")
	}
	r := &Router{
		clients:  maps.Clone(clients),
		models:   models,
		switched: make(chan struct{}),
	}
	if _, _, err := r.Main(); err != nil {
		return nil, err
	}
	return r, nil
}

// Main returns the primary coding/reasoning client and model specification.
func (r *Router) Main() (Client, config.ModelSpec, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.chatLocked(r.models.Main)
}

// Strong returns the client and model spec for plans, challenges and audits.
func (r *Router) Strong() (Client, config.ModelSpec, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.chatLocked(r.orMainLocked(r.models.Strong))
}

// Fast returns the fast/cheap sub-agent client and model spec.
func (r *Router) Fast() (Client, config.ModelSpec, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.chatLocked(r.orMainLocked(r.models.Fast))
}

// orMainLocked is the model of a tier, or the main one when it is not set or
// could not answer a short while ago.
func (r *Router) orMainLocked(tier config.ModelSpec) config.ModelSpec {
	if strings.TrimSpace(tier.Model) == "" || time.Now().Before(r.down[modelKey(tier)]) {
		return r.models.Main
	}
	return tier
}

// Compact returns the compaction client and model spec, defaulting to Main when unset.
func (r *Router) Compact() (Client, config.ModelSpec, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.chatLocked(r.orMainLocked(r.models.Compact))
}

// Choice resolves a model name listed in models.choices, or TierStrong, to its
// configured provider client and ModelSpec without mutating the active roles.
func (r *Router) Choice(modelName string) (Client, config.ModelSpec, error) {
	if modelName == TierStrong {
		return r.Strong()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	choice, ok := r.models.Named(modelName)
	if !ok {
		return nil, config.ModelSpec{}, fmt.Errorf("model %q is not listed in models.choices", modelName)
	}
	choice.Vision = false
	return r.chatLocked(choice)
}

// Embedding returns the optional embedding client and model spec.
// When no embedding model is configured, configured is false and err is nil.
func (r *Router) Embedding() (client Client, spec config.ModelSpec, configured bool, err error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	spec = r.models.Embedding
	if strings.TrimSpace(spec.Model) == "" {
		return nil, config.ModelSpec{}, false, nil
	}
	c, resolved, err := resolveFrom(r.clients, spec)
	if err != nil {
		return nil, config.ModelSpec{}, false, err
	}
	return c, resolved, true, nil
}

// Reconfigure atomically swaps provider clients and role model bindings (for
// first-run onboarding and /setup) while preserving cumulative session usage.
func (r *Router) Reconfigure(clients map[string]Client, models config.ModelsConfig) error {
	if len(clients) == 0 {
		return errors.New("llm router requires at least one provider client")
	}
	nextClients := maps.Clone(clients)
	if _, _, err := resolveFrom(nextClients, models.Main); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clients = nextClients
	r.models = models
	r.down, r.failed = nil, nil
	r.unmetered, r.reportsCost = nil, nil
	r.tellSwitchedLocked()
	return nil
}

// Embed embeds inputs with the embedding role and counts the tokens the provider
// reports in the session usage. With no inputs it only reports the model.
// When no embedding model is configured, configured is false and err is nil.
func (r *Router) Embed(ctx context.Context, inputs []string) (model string, vectors [][]float32, configured bool, err error) {
	client, spec, configured, err := r.Embedding()
	if !configured || err != nil {
		return "", nil, configured, err
	}
	if len(inputs) == 0 {
		return spec.Model, nil, true, nil
	}
	ue, ok := client.(UsageEmbedder)
	if !ok {
		vectors, err = client.Embed(ctx, spec.Model, inputs)
		return spec.Model, vectors, true, err
	}
	vectors, usage, err := ue.EmbedWithUsage(ctx, spec.Model, inputs)
	r.recordEmbeddingUsage(spec, usage)
	return spec.Model, vectors, true, err
}

// recordEmbeddingUsage adds embedding tokens and their cost. It leaves turns and
// prompt tokens alone, which describe the chat context.
func (r *Router) recordEmbeddingUsage(spec config.ModelSpec, usage TokenUsage) {
	in := max(0, usage.InputTokens)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.summary.EmbeddingTokens += in
	switch {
	case usage.costIsReported(spec.Pricing):
		r.summary.TotalCostUSD += usage.ReportedCostUSD
		r.summary.HasCostUSD = true
	case spec.Pricing.InputPer1M > 0:
		r.summary.TotalCostUSD += float64(in) * spec.Pricing.InputPer1M / 1_000_000.0
		r.summary.HasCostUSD = true
	}
}

// SelectMain switches the main model at runtime (for /model). A name listed
// in models.choices brings its own provider, context window, pricing and
// reasoning levels, and effort (empty for the choice's default) must be one of
// them. Any other name keeps the current provider and context window, clears
// pricing so /cost never misreports, and reports listed=false.
func (r *Router) SelectMain(modelName, effort string) (spec config.ModelSpec, listed bool, err error) {
	name := strings.TrimSpace(modelName)
	effort = strings.ToLower(strings.TrimSpace(effort))
	if name == "" {
		return config.ModelSpec{}, false, errors.New("model name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	next := r.models.Main
	if choice, ok := r.models.Named(name); ok {
		next, listed = choice, true
		if effort != "" {
			if !slices.Contains(choice.Efforts, effort) {
				if len(choice.Efforts) == 0 {
					return config.ModelSpec{}, true, fmt.Errorf("%s has no reasoning levels to choose", choice.Model)
				}
				return config.ModelSpec{}, true, fmt.Errorf("%s reasoning level must be one of: %s", choice.Model, strings.Join(choice.Efforts, ", "))
			}
			next.ReasoningEffort = effort
		}
	} else {
		if effort != "" && !slices.Contains(config.ReasoningEfforts, effort) {
			return config.ModelSpec{}, false, fmt.Errorf("reasoning level must be one of: %s", strings.Join(config.ReasoningEfforts, ", "))
		}
		if name != next.Model {
			next.Pricing = config.ModelPricing{}
			next.Efforts = nil
			// Unknown model: do not assume it can read images.
			next.Vision = false
		}
		next.Model = name
		next.ReasoningEffort = effort
	}
	if _, ok := r.clients[providerOrDefault(next.Provider)]; !ok {
		return config.ModelSpec{}, listed, fmt.Errorf("provider %q for %s is not configured", providerOrDefault(next.Provider), next.Model)
	}
	r.chooseMainLocked(next)
	return next, listed, nil
}

// chooseMainLocked makes the user's choice the main model. The fallbacks stay,
// and those that failed before may be tried again.
func (r *Router) chooseMainLocked(spec config.ModelSpec) {
	spec.Fallbacks = r.models.Main.Fallbacks
	r.models.Main = spec
	r.failed = nil
	r.tellSwitchedLocked()
}

// Switched is closed when the user next chooses a model, main or of a tier, so
// that a request that still waits for the one before can be asked of the new one.
func (r *Router) Switched() <-chan struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.switched
}

func (r *Router) tellSwitchedLocked() {
	close(r.switched)
	r.switched = make(chan struct{})
}

// SetMain switches the main model to spec, a model the caller already knows
// in full (a configured choice or models.main), so its own context window,
// pricing and reasoning levels apply. effort must be one of spec.Efforts.
func (r *Router) SetMain(spec config.ModelSpec) error {
	if strings.TrimSpace(spec.Model) == "" {
		return errors.New("model name must not be empty")
	}
	if e := spec.ReasoningEffort; e != "" && len(spec.Efforts) > 0 && !slices.Contains(spec.Efforts, e) {
		return fmt.Errorf("%s reasoning level must be one of: %s", spec.Model, strings.Join(spec.Efforts, ", "))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.clients[providerOrDefault(spec.Provider)]; !ok {
		return fmt.Errorf("provider %q for %s is not configured", providerOrDefault(spec.Provider), spec.Model)
	}
	r.chooseMainLocked(spec)
	return nil
}

// SetChoices replaces models.choices for this session (after /model added or
// removed one and saved the file).
func (r *Router) SetChoices(choices []config.ModelSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.models.Choices = slices.Clone(choices)
}

// SetTier switches the model of TierStrong or TierFast for this session.
func (r *Router) SetTier(tier string, spec config.ModelSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tier == TierStrong {
		r.models.Strong = spec
	} else {
		r.models.Fast = spec
	}
	delete(r.down, modelKey(spec))
	r.tellSwitchedLocked()
}

// ListModels asks provider for the models it serves. A provider whose client
// cannot list models reports an error.
func (r *Router) ListModels(ctx context.Context, provider string) ([]ModelInfo, error) {
	r.mu.RLock()
	c, ok := r.clients[providerOrDefault(provider)]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("provider %q is not registered", providerOrDefault(provider))
	}
	lister, ok := c.(ModelLister)
	if !ok {
		return nil, errors.New("this provider cannot list its models")
	}
	return lister.ListModels(ctx)
}

// Balance asks the provider of the main model how much money is left there. It
// is "" when that provider does not tell.
func (r *Router) Balance(ctx context.Context) (string, error) {
	r.mu.RLock()
	reader, ok := r.clients[providerOrDefault(r.models.Main.Provider)].(BalanceReader)
	r.mu.RUnlock()
	if !ok {
		return "", nil
	}
	return reader.Balance(ctx)
}

func providerOrDefault(p string) string {
	if p == "" {
		return "default"
	}
	return p
}

// ModelsSnapshot returns a copy of the currently active role model bindings.
func (r *Router) ModelsSnapshot() config.ModelsConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.models
}

// costIsReported reports whether to count the cost the provider names. A cost
// of 0 for a model the user has a price for only says that the provider does
// not bill it itself, as with a key of the user's own behind a gateway.
func (u TokenUsage) costIsReported(p config.ModelPricing) bool {
	return u.HasReportedCost && (u.ReportedCostUSD > 0 || p.InputPer1M <= 0 && p.OutputPer1M <= 0)
}

// CostUSD is what a request that used usage costs with spec: what the provider
// says, or else what the prices of the model make it, or 0 without either.
func CostUSD(spec config.ModelSpec, usage TokenUsage) float64 {
	if usage.costIsReported(spec.Pricing) {
		return usage.ReportedCostUSD
	}
	in := max(0, usage.InputTokens)
	cached := min(max(0, usage.CachedInputTokens), in)
	written := min(max(0, usage.CacheWriteTokens), in-cached)
	p := spec.Pricing.For(in, time.Now())
	return (float64(in-cached-written)*p.InputPer1M +
		float64(cached)*cmp.Or(p.CachedPer1M, p.InputPer1M) +
		float64(written)*cmp.Or(p.CacheWritePer1M, p.InputPer1M) +
		float64(max(0, usage.OutputTokens))*p.OutputPer1M) / 1_000_000.0
}

// RecordUsage updates cumulative session token and cost counters.
func (r *Router) RecordUsage(spec config.ModelSpec, usage TokenUsage) {
	r.mu.Lock()
	if r.left == modelKey(spec) { // it answers again
		r.left = ""
	}
	r.mu.Unlock()
	r.countUsage(spec, usage)
}

// countUsage is RecordUsage for an answer that did not come to its end.
func (r *Router) countUsage(spec config.ModelSpec, usage TokenUsage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.summary.add(spec, usage)
	if usage.HasReportedCost && usage.ReportedCostUSD > 0 {
		if r.reportsCost == nil {
			r.reportsCost = map[string]bool{}
		}
		r.reportsCost[providerOrDefault(spec.Provider)] = true
	}
}

// add counts an answer of a model.
func (s *UsageSummary) add(spec config.ModelSpec, usage TokenUsage) {
	in := max(0, usage.InputTokens)
	s.Turns++
	if in > 0 {
		s.LastPromptTokens = in
	}
	s.InputTokens += in
	s.CachedInputTokens += min(max(0, usage.CachedInputTokens), in)
	s.OutputTokens += max(0, usage.OutputTokens)

	p := spec.Pricing.For(in, time.Now())
	if usage.costIsReported(spec.Pricing) || p.InputPer1M > 0 || p.CachedPer1M > 0 || p.CacheWritePer1M > 0 || p.OutputPer1M > 0 {
		s.TotalCostUSD += CostUSD(spec, usage)
		s.HasCostUSD = true
	}
}

// Summary returns a snapshot of session token and cost totals.
func (r *Router) Summary() UsageSummary {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.summary
}

// chatLocked resolves a model for chat requests, which the spend cap covers.
func (r *Router) chatLocked(spec config.ModelSpec) (Client, config.ModelSpec, error) {
	client, spec, err := resolveFrom(r.clients, spec)
	if err != nil {
		return nil, config.ModelSpec{}, err
	}
	return r.meteredLocked(client, spec)
}

func resolveFrom(clients map[string]Client, spec config.ModelSpec) (Client, config.ModelSpec, error) {
	if strings.TrimSpace(spec.Model) == "" {
		return nil, config.ModelSpec{}, errors.New("model name is empty")
	}
	prov := spec.Provider
	if prov == "" {
		prov = "default"
		spec.Provider = prov
	}
	c, ok := clients[prov]
	if !ok {
		return nil, config.ModelSpec{}, fmt.Errorf("provider %q is not registered", prov)
	}
	return c, spec, nil
}
