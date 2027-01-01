package openai

import (
	"cmp"
	"context"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// catalog is how one provider lists its models. A new provider is one of these and a sample of
// its list in testdata/lists.
type catalog struct {
	host string // it answers at this host, with or without "api." in front, and at those below it
	port string // or at this port of any host
	// lists are where it says the most, seen from its /models, the best first. That one itself is
	// the last, for a provider that has changed.
	lists []string
	// gather asks for the list where that takes more than one request.
	gather func(ctx context.Context, c *Client) ([]entry, error)
	// read notes what the entry of a model says. false leaves out what is no model to talk with.
	read func(m entry, info *llm.ModelInfo, asked asking) bool
}

// asking is what a list is read for.
type asking struct {
	protocol string // by which kode talks to the provider, as opencode names them
	now      time.Time
}

var catalogs = []catalog{
	{host: "openrouter.ai", read: readOpenRouter},
	{host: "api.nano-gpt.com", lists: []string{"?detailed=true"}, read: readNanoGPT},
	{host: "ai-gateway.vercel.sh", read: readVercel},
	{host: "opencode.ai", read: readZen},
	{host: "chutes.ai", read: readChutes},
	{host: "router.huggingface.co", read: readHuggingFace},
	{host: "api.cerebras.ai", lists: []string{"/public/v1/models"}, read: readCerebras},
	{host: "api.deepinfra.com", read: readDeepInfra},
	{host: "api.novita.ai", read: readNovita},
	{host: "integrate.api.nvidia.com", read: readNvidia},
	{host: "api.x.ai", read: readXAI},
	{host: "api.grok.com", read: readXAI},
	{host: "api.mistral.ai", read: readMistral},
	{host: "ollama.com", port: "11434", gather: gatherOllama, read: readOllama},
	{host: "", port: "1234", lists: []string{"/api/v1/models", "/api/v0/models"}, read: readLMStudio},
}

// catalogOf is the one for the provider at baseURL, or that of every other provider.
func catalogOf(baseURL string) catalog {
	if u, err := url.Parse(baseURL); err == nil {
		host := "." + strings.ToLower(u.Hostname())
		for _, c := range catalogs {
			if c.host != "" && strings.HasSuffix(host, "."+strings.TrimPrefix(c.host, "api.")) || c.port != "" && u.Port() == c.port {
				return c
			}
		}
	}
	return catalog{read: readCommon}
}

// addresses are where to ask for the list of a provider at baseURL, one after the other.
func (c catalog) addresses(baseURL string) []string {
	models := baseURL + "/models"
	var out []string
	if at, err := url.Parse(models); err == nil {
		for _, list := range c.lists {
			if ref, err := at.Parse(list); err == nil {
				out = append(out, ref.String())
			}
		}
	}
	return append(out, models)
}

// ended reports whether day, such as 2027-01-28, is over. Such a model answers no more.
func (a asking) ended(day string) bool { return day != "" && day < a.now.UTC().Format(time.DateOnly) }

// setEnd notes the day on which a model goes.
func (a asking) setEnd(info *llm.ModelInfo, day string) {
	if _, err := time.Parse(time.DateOnly, day[:min(len(day), len(time.DateOnly))]); err != nil {
		return
	}
	if info.Ends = day[:len(time.DateOnly)]; a.ended(info.Ends) {
		info.Unfit = "gone"
	}
}

// readCommon reads the names that are in common use, for a provider that kode does not know.
func readCommon(m entry, info *llm.ModelInfo, _ asking) bool {
	if kind := cmp.Or(m.text("type"), m.text("model_type")); slices.Contains(otherKinds, kind) {
		return false
	}
	if on, said := m.says("active"); said && !on {
		info.Unfit = "switched off"
	}
	info.ContextWindow = m.tokens("context_length", "context_window", "max_context_length", "max_model_len", "top_provider.context_length")
	info.MaxOutput = m.tokens("max_output_tokens", "max_completion_tokens", "top_provider.max_completion_tokens")
	setPrice(info, commonPrice(m.part("pricing")))
	info.Vision, info.VisionKnown = m.says("supports_image_in")
	setVision(info, slices.Concat(m.words("architecture", "input_modalities"), m.words("input_modalities")))
	setEfforts(info, slices.Concat(m.words("effort", "supported_levels"), m.words("reasoning_efforts")))
	params := m.words("supported_parameters")
	if len(info.Efforts) == 0 && slices.Contains(params, "reasoning_effort") {
		setEfforts(info, commonEfforts)
	}
	// That it is not among the parameters may only say that nobody has written it down.
	for _, where := range [][]string{{"supports_tools"}, {"capabilities", "tools"}, {"capabilities", "function_calling"}} {
		takes, said := m.says(where...)
		setTools(info, takes, said)
	}
	return true
}

// otherKinds are the models that nobody can talk with.
var otherKinds = []string{"image", "embedding", "embeddings", "moderation", "rerank", "audio", "transcribe", "video", "decision"}

// commonEfforts are the levels of a model of which only is known that it has some.
var commonEfforts = []string{"minimal", "low", "medium", "high"}

// commonPrice reads prices that come without their unit. What costs less than a thousandth of a
// dollar is meant for one token, and what costs a cent or more for a million of them. Between
// the two nobody can tell.
func commonPrice(p entry) *config.ModelPricing {
	first := func(names ...string) string {
		i := slices.IndexFunc(names, func(name string) bool { return p[name] != nil })
		return names[max(0, i)]
	}
	n := names{first("prompt", "input"), first("completion", "output"), first("input_cache_read", "cached_input", "cache_read"), first("input_cache_write", "cache_write")}
	in, okIn := p.number(n.in)
	out, okOut := p.number(n.out)
	switch {
	case !okIn || !okOut:
	case max(in, out) < 0.001:
		return p.price(perToken, n)
	case min(in, out) >= 0.01:
		price := p.price(perMillion, n)
		p.addCachePerThousand(price)
		return price
	}
	return nil
}

// readOpenRouter: prices are dollars for one token, as text.
// https://openrouter.ai/docs/api-reference/models/get-models
func readOpenRouter(m entry, info *llm.ModelInfo, asked asking) bool {
	if ways := m.words("endpoints"); len(ways) > 0 && !slices.Contains(ways, "/api/v1/chat/completions") {
		return false // it only works off batches
	}
	if !slices.Contains(m.words("architecture", "output_modalities"), "text") {
		return false
	}
	info.ContextWindow, info.MaxOutput = m.tokens("context_length"), m.tokens("top_provider.max_completion_tokens")
	setVision(info, m.words("architecture", "input_modalities"))
	setEfforts(info, m.words("reasoning", "supported_efforts"))
	setTools(info, slices.Contains(m.words("supported_parameters"), "tools"), true)
	asked.setEnd(info, m.text("expiration_date"))

	n := names{"prompt", "completion", "input_cache_read", "input_cache_write"}
	p := m.part("pricing")
	if _, known := p.number("request"); known { // and each request costs something
		return true
	}
	longer := p.parts("overrides")
	read := func(o entry) *config.ModelPricing { return o.price(perToken, n) }
	if slices.ContainsFunc(longer, func(o entry) bool { return o["utc_days"] != nil || o["utc_start"] != nil }) {
		setPrice(info, hourlyPrice(read(p), longer, read))
	} else {
		setPrice(info, longerPrices(read(p), longer, "min_prompt_tokens", -1, read))
	}
	return true
}

// longerPrices adds the prices for longer prompts to p. The field from says from how many tokens
// on each of them counts, and by how many that is off from "more than". When one cannot be read,
// the whole price is unknown.
func longerPrices(p *config.ModelPricing, parts []entry, from string, by int, read func(entry) *config.ModelPricing) *config.ModelPricing {
	if p == nil {
		return nil
	}
	var steps []config.LongPromptPricing
	for _, part := range parts {
		above, rates := part.tokens(from)+by, read(part)
		if rates == nil || above <= 0 {
			return nil
		}
		steps = append(steps, config.LongPromptPricing{AboveTokens: above, ModelPricing: *rates})
	}
	slices.SortFunc(steps, func(a, b config.LongPromptPricing) int { return cmp.Compare(b.AboveTokens, a.AboveTokens) })
	for _, step := range steps { // the longest first
		step.LongPrompt = p.LongPrompt
		p.LongPrompt = &step
	}
	return p
}

// readNanoGPT: prices are dollars for 1M tokens where the list says so, but for the cache, and
// those of longer prompts, which are for 1,000.
func readNanoGPT(m entry, info *llm.ModelInfo, asked asking) bool {
	info.ContextWindow, info.MaxOutput = m.tokens("context_length"), m.tokens("max_output_tokens")
	info.Vision, info.VisionKnown = m.says("capabilities", "vision")
	setEfforts(info, m.words("reasoning_efforts"))
	setTools(info, m.at("capabilities", "tool_calling") == true, m.at("capabilities", "tool_calling") != nil)
	if open, said := m.says("available"); said && !open {
		info.Unfit = "paused"
	}
	asked.setEnd(info, cmp.Or(m.text("retirement_date"), m.text("expiration_date")))
	if m.at("subscription", "included") == true {
		tag := "in your plan"
		if times, ok := m.number("subscription", "inputTokenMultiplier"); ok && times == 2 {
			tag += ", input counts twice"
		}
		info.Tags = append(info.Tags, tag)
	}
	setPrice(info, priceOfNanoGPT(m))
	return true
}

// addCachePerThousand adds the price of the cache where its name says that it is for 1,000 tokens.
func (e entry) addCachePerThousand(p *config.ModelPricing) {
	if cached, ok := e.rate(perThousand, "cacheReadInputPer1kTokens"); ok && p != nil && cached <= p.InputPer1M {
		p.CachedPer1M = cached
	}
}

func priceOfNanoGPT(m entry) *config.ModelPricing {
	p := m.part("pricing")
	if p.text("currency") != "USD" || p.text("unit") != "per_million_tokens" || p.text("note") != "" {
		return nil
	}
	if windows := m.parts("pricing_adjustments"); len(windows) > 0 { // what is listed is the price of this hour
		return scheduledPrice(m.part("effective_pricing"), windows)
	}
	base := p.price(perMillion, names{in: "prompt", out: "completion"})
	if base == nil {
		return nil
	}
	p.addCachePerThousand(base)
	base.CacheWritePer1M, _ = p.rate(perThousand, "cacheWriteInputPer1kTokens")
	for _, step := range []struct{ above, name string }{{"firstContextThresholdTokens", "AboveFirstThreshold"}, {"highContextThresholdTokens", "Above200k"}} {
		if p[step.above] != nil {
			n := names{"inputPer1kTokens" + step.name, "outputPer1kTokens" + step.name, "cacheReadInputPer1kTokens" + step.name, "cacheWriteInputPer1kTokens" + step.name}
			return longerPrices(base, []entry{p}, step.above, 0, func(p entry) *config.ModelPricing { return p.price(perThousand, n) })
		}
	}
	return base
}

// readVercel: prices are dollars for one token, as text. https://vercel.com/docs/ai-gateway/models-and-providers
func readVercel(m entry, info *llm.ModelInfo, asked asking) bool {
	if m.text("type") != "language" {
		return false
	}
	info.ContextWindow, info.MaxOutput = m.tokens("context_window"), m.tokens("max_tokens")
	setVision(info, m.words("modalities", "input"))
	for _, option := range m.parts("reasoning_options") {
		if option.text("type") == "effort" {
			setEfforts(info, option.words("values"))
		}
	}
	tags, params := m.words("tags"), m.words("supported_parameters")
	setTools(info, slices.Contains(tags, "tool-use") || slices.Contains(params, "tools"), len(tags)+len(params) > 0)
	if ms, ok := m.number("deprecated_at"); ok && ms > 0 {
		asked.setEnd(info, time.UnixMilli(int64(ms)).UTC().Format(time.DateOnly))
	}
	if m.text("zdr") == "all" {
		info.Tags = append(info.Tags, "zero retention")
	}
	setPrice(info, priceOfVercel(m.part("pricing")))
	return true
}

func priceOfVercel(p entry) *config.ModelPricing {
	if varies, _ := p.says("varies_by_provider"); varies { // and nobody knows yet who will answer
		return nil
	}
	rates := names{"input", "output", "input_cache_read", "input_cache_write"}
	read := func(o entry) *config.ModelPricing { return o.price(perToken, rates) }
	steps := map[float64]entry{}
	for _, rate := range []string{rates.in, rates.out, rates.cached, rates.written} {
		for _, tier := range p.parts(rate + "_tiers") {
			from, _ := tier.number("min")
			if steps[from] == nil {
				steps[from] = entry{"min": from}
			}
			steps[from][rate] = tier["cost"]
		}
	}
	delete(steps, 0) // the price of a short prompt, which stands beside the tiers
	return longerPrices(read(p), slices.Collect(maps.Values(steps)), "min", -1, read)
}

// readZen: prices are dollars for 1M tokens. https://opencode.ai/docs/zen
func readZen(m entry, info *llm.ModelInfo, asked asking) bool {
	if m.text("type") != "chat" {
		return false
	}
	info.ContextWindow, info.MaxOutput = m.tokens("limit.context"), m.tokens("limit.output")
	setVision(info, m.words("modalities", "input"))
	setEfforts(info, m.words("capabilities", "reasoning", "effort"))
	takes, said := m.says("capabilities", "tools", "supported")
	setTools(info, takes, said)
	if ways := m.part("api"); len(ways) > 0 && ways[asked.protocol] == nil {
		info.Unfit = "another protocol"
	}
	setPrice(info, priceOfZen(m.part("cost"), asked))
	return true
}

func priceOfZen(cost entry, asked asking) *config.ModelPricing {
	rates := names{"input.price", "output.price", "input.cache.read", "input.cache.write"}
	read := func(o entry) *config.ModelPricing { return o.price(perMillion, rates) }
	p := cost.part("text")
	if p.text("input", "unit") != "" { // and so not tokens
		return nil
	}
	ins, outs := p.parts("input", "overrides"), p.parts("output", "overrides")
	if len(ins) != len(outs) {
		return nil
	}
	var longer []entry
	for i, in := range ins {
		if len(in.part("when")) != 1 || in.at("when", "context", "gt") != outs[i].at("when", "context", "gt") {
			return nil
		}
		longer = append(longer, entry{"above": in.at("when", "context", "gt"), "input": map[string]any(in), "output": map[string]any(outs[i])})
	}
	times, sure := timesOfZen(cost.parts("multipliers"), asked)
	if !sure {
		return nil
	}
	return timesPrice(longerPrices(read(p), longer, "above", 0, read), times)
}

// timesOfZen is by how much the prices are multiplied today. sure is false when a condition is not
// understood.
func timesOfZen(multipliers []entry, asked asking) (times float64, sure bool) {
	times = 1
	today := asked.now.UTC().Format(time.DateOnly)
	for _, m := range multipliers {
		when := m.part("when")
		if when["batch"] != nil || when["service_tier"] != nil {
			continue // kode asks for neither
		}
		factor, ok := m.number("factor")
		if !ok {
			factor, ok = m.number("factor", "text")
		}
		from, to := when.text("date", "gte"), when.text("date", "lt")
		if !ok || len(when) != 1 || len(when.part("date")) != 1 || from+to == "" {
			return 1, false
		}
		if from != "" && today >= from || to != "" && today < to {
			times *= factor
		}
	}
	return times, true
}

// readChutes: prices are dollars for 1M tokens.
func readChutes(m entry, info *llm.ModelInfo, _ asking) bool {
	info.ContextWindow, info.MaxOutput = m.tokens("context_length", "max_model_len"), m.tokens("max_output_length")
	setVision(info, m.words("input_modalities"))
	features := m.words("supported_features")
	setTools(info, slices.Contains(features, "tools"), len(features) > 0)
	if sealed, _ := m.says("confidential_compute"); sealed {
		info.Tags = append(info.Tags, "confidential")
	}
	p := m.part("price")
	setPrice(info, p.price(perMillion, names{"input.usd", "output.usd", "input_cache_read.usd", ""}))
	return true
}

// readHuggingFace: a router over other providers, whose prices are dollars for 1M tokens. Who will
// answer is not known, so a model remembers as much as the least of them, and has a price only
// where all ask for the same.
func readHuggingFace(m entry, info *llm.ModelInfo, _ asking) bool {
	if out := m.words("architecture", "output_modalities"); len(out) > 0 && !slices.Contains(out, "text") {
		return false
	}
	setVision(info, m.words("architecture", "input_modalities"))
	setEfforts(info, m.words("reasoning", "supported_efforts"))
	all := m.parts("providers")
	able := slices.DeleteFunc(slices.Clone(all), func(p entry) bool { return p["supports_tools"] == false })
	setTools(info, len(able) > 0, len(all) > 0)
	var price *config.ModelPricing
	for i, p := range able {
		its := p.price(perMillion, names{"pricing.input", "pricing.output", "pricing.input_cache_read", "pricing.input_cache_write"})
		context, most := p.tokens("context_length"), p.tokens("max_completion_tokens")
		if i == 0 {
			info.ContextWindow, info.MaxOutput, price = context, most, its
			continue
		}
		info.ContextWindow, info.MaxOutput = min(info.ContextWindow, context), min(info.MaxOutput, most)
		if its == nil || price != nil && *its != *price {
			price = nil
		}
	}
	setPrice(info, price)
	return true
}

// readCerebras: prices are dollars for one token, as text.
// https://inference-docs.cerebras.ai/api-reference/models/public-list-models
func readCerebras(m entry, info *llm.ModelInfo, _ asking) bool {
	info.ContextWindow, info.MaxOutput = m.tokens("limits.max_context_length"), m.tokens("limits.max_completion_tokens")
	info.Vision, info.VisionKnown = m.says("capabilities", "vision")
	takes, said := m.says("capabilities", "tools")
	setTools(info, takes, said)
	if early, _ := m.says("preview"); early {
		info.Tags = append(info.Tags, "preview")
	}
	setPrice(info, m.part("pricing").price(perToken, names{in: "prompt", out: "completion"}))
	return true
}

// readDeepInfra: prices are dollars for 1M tokens.
func readDeepInfra(m entry, info *llm.ModelInfo, _ asking) bool {
	tags := m.words("metadata", "tags")
	if len(tags) > 0 && !slices.Contains(tags, "chat") {
		return false
	}
	info.ContextWindow = m.tokens("metadata.context_length")
	info.Vision, info.VisionKnown = slices.Contains(tags, "vision"), len(tags) > 0
	if slices.Contains(tags, "reasoning_effort") {
		setEfforts(info, commonEfforts)
	}
	setPrice(info, m.part("metadata", "pricing").price(perMillion, names{"input_tokens", "output_tokens", "cache_read_tokens", ""}))
	return true
}

// readNovita: prices are ten-thousandths of a dollar for 1M tokens, 3000 for $0.30.
func readNovita(m entry, info *llm.ModelInfo, _ asking) bool {
	if kind := m.text("model_type"); kind != "" && kind != "chat" {
		return false
	}
	info.ContextWindow, info.MaxOutput = m.tokens("context_size"), m.tokens("max_output_tokens")
	setVision(info, m.words("input_modalities"))
	features := m.words("features")
	setTools(info, slices.Contains(features, "function-calling"), len(features) > 0)
	if on, ok := m.number("status"); ok && on != 1 {
		info.Unfit = "switched off"
	}
	read := func(m entry) *config.ModelPricing {
		return m.part("pricing").price(perTenThousandth, names{"prompt.price_per_m", "completion.price_per_m", "input_cache_read.price_per_m", "input_cache_write.price_per_m"})
	}
	if tiered, _ := m.says("is_tiered_billing"); !tiered {
		setPrice(info, read(m))
		return true
	}
	// The price beside the tiers is none: it says 1 for everything.
	tiers := m.parts("tiered_billing_configs")
	slices.SortFunc(tiers, func(a, b entry) int { return cmp.Compare(a.tokens("min_tokens"), b.tokens("min_tokens")) })
	if len(tiers) > 0 {
		setPrice(info, longerPrices(read(tiers[0]), tiers[1:], "min_tokens", 0, read))
	}
	return true
}

// readNvidia gives names, and little else for a few.
func readNvidia(m entry, info *llm.ModelInfo, _ asking) bool {
	info.ContextWindow = m.tokens("context_window")
	if kind := m.text("model_type"); kind != "" {
		info.Vision, info.VisionKnown = kind == "vlm", true
	}
	takes, said := m.says("supports_tools")
	setTools(info, takes, said)
	return true
}

// readXAI: prices are US cents for 100M tokens, 12500 for $1.25 per 1M.
// https://docs.x.ai/developers/rest-api-reference/inference/models
func readXAI(m entry, info *llm.ModelInfo, _ asking) bool {
	if m["completion_text_token_price"] == nil {
		return false // it makes pictures or films
	}
	info.ContextWindow = m.tokens("context_length")
	if price, ok := m.number("prompt_image_token_price"); ok && price > 0 {
		info.Vision, info.VisionKnown = true, true
	}
	setEfforts(info, m.words("capabilities", "reasoning_effort"))
	const in, out, cached = "prompt_text_token_price", "completion_text_token_price", "cached_prompt_text_token_price"
	base := m.price(perTenThousandth, names{in, out, cached, ""})
	if from, ok := m.number("long_context_threshold"); ok && from > 0 {
		const long = "_long_context"
		base = longerPrices(base, []entry{m}, "long_context_threshold", -1, func(m entry) *config.ModelPricing {
			p := m.price(perTenThousandth, names{in + long, out + long, cached + long, ""})
			if p != nil && p.CachedPer1M == 0 {
				p.CachedPer1M, _ = m.rate(perTenThousandth, cached)
			}
			return p
		})
	}
	setPrice(info, base)
	return true
}

// readMistral gives no prices. https://docs.mistral.ai/api/endpoint/models
func readMistral(m entry, info *llm.ModelInfo, asked asking) bool {
	if talks, said := m.says("capabilities", "completion_chat"); said && !talks {
		return false
	}
	info.ContextWindow = m.tokens("max_context_length")
	info.Vision, info.VisionKnown = m.says("capabilities", "vision")
	setEfforts(info, m.words("reasoning_efforts"))
	takes, said := m.says("capabilities", "function_calling")
	setTools(info, takes, said)
	if old, _ := m.says("archived"); old {
		info.Unfit = "archived"
	}
	asked.setEnd(info, m.text("deprecation"))
	return true
}
