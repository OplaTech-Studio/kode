package llm_test

import (
	"context"
	"math"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

type fakeClient struct {
	name string
}

func (f *fakeClient) StreamChat(_ context.Context, _ llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.Message{Content: f.name}}, nil
}

func (f *fakeClient) Embed(_ context.Context, _ string, _ []string) ([][]float32, error) {
	return nil, nil
}

func TestRouterRoleFallbackAndRuntimeModelSwitch(t *testing.T) {
	t.Parallel()

	clients := map[string]llm.Client{
		"default": &fakeClient{name: "default"},
		"fastp":   &fakeClient{name: "fastp"},
	}
	modelsCfg := config.ModelsConfig{
		Main: config.ModelSpec{
			Provider:      "default",
			Model:         "qwen3-coder-plus",
			ContextWindow: 128000,
			Pricing: config.ModelPricing{
				InputPer1M:  2.0,
				CachedPer1M: 0.5,
				OutputPer1M: 8.0,
			},
		},
		Fast: config.ModelSpec{
			Provider: "fastp",
			Model:    "", // empty -> must fall back to Main
		},
		Compact: config.ModelSpec{
			Provider: "default",
			Model:    "", // empty -> must fall back to Main
		},
	}

	r, err := llm.NewRouter(clients, modelsCfg)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	_, mainSpec, err := r.Main()
	if err != nil {
		t.Fatalf("Main(): %v", err)
	}
	if mainSpec.Model != "qwen3-coder-plus" {
		t.Errorf("Main model = %q", mainSpec.Model)
	}

	_, fastSpec, err := r.Fast()
	if err != nil {
		t.Fatalf("Fast(): %v", err)
	}
	if fastSpec.Model != "qwen3-coder-plus" {
		t.Errorf("Fast fallback model = %q, want qwen3-coder-plus", fastSpec.Model)
	}

	_, compactSpec, err := r.Compact()
	if err != nil {
		t.Fatalf("Compact(): %v", err)
	}
	if compactSpec.Model != "qwen3-coder-plus" {
		t.Errorf("Compact fallback model = %q, want qwen3-coder-plus", compactSpec.Model)
	}

	// Record usage on priced main model: 100k input (60k cached, 40k uncached), 10k output.
	// Cost = (40k * 2.0 + 60k * 0.5 + 10k * 8.0) / 1_000_000 = (80k + 30k + 80k)/1e6 = $0.19
	r.RecordUsage(mainSpec, llm.TokenUsage{
		InputTokens:       100_000,
		CachedInputTokens: 60_000,
		OutputTokens:      10_000,
	})
	sum := r.Summary()
	if sum.Turns != 1 || sum.InputTokens != 100_000 || sum.CachedInputTokens != 60_000 || sum.OutputTokens != 10_000 {
		t.Errorf("unexpected summary counts: %+v", sum)
	}
	if !sum.HasCostUSD || math.Abs(sum.TotalCostUSD-0.19) > 1e-6 {
		t.Errorf("TotalCostUSD = %v (has=%v), want 0.19", sum.TotalCostUSD, sum.HasCostUSD)
	}

	// Runtime /model switch to a different model must clear configured pricing so /cost does not misreport.
	if _, listed, err := r.SelectMain("deepseek-v3", ""); err != nil || listed {
		t.Fatalf("SelectMain unlisted = (listed %v, %v)", listed, err)
	}
	_, switched, err := r.Main()
	if err != nil {
		t.Fatalf("Main after switch: %v", err)
	}
	if switched.Model != "deepseek-v3" {
		t.Errorf("switched model = %q, want deepseek-v3", switched.Model)
	}
	if switched.Pricing != (config.ModelPricing{}) {
		t.Errorf("expected pricing cleared after switching model, got %+v", switched.Pricing)
	}
}

func TestCachedTokensWithoutAPriceCostAsInput(t *testing.T) {
	t.Parallel()

	spec := config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 2, OutputPer1M: 8}}
	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}}, config.ModelsConfig{Main: spec})
	if err != nil {
		t.Fatal(err)
	}
	r.RecordUsage(spec, llm.TokenUsage{InputTokens: 100_000, CachedInputTokens: 90_000})
	if got := r.Summary().TotalCostUSD; math.Abs(got-0.2) > 1e-9 {
		t.Errorf("cost $%v, want $0.2", got)
	}
}

type usageEmbedClient struct {
	fakeClient
	usage llm.TokenUsage
}

func (u *usageEmbedClient) EmbedWithUsage(_ context.Context, _ string, inputs []string) ([][]float32, llm.TokenUsage, error) {
	out := make([][]float32, len(inputs))
	for i := range out {
		out[i] = []float32{1}
	}
	return out, u.usage, nil
}

func TestCostOfInputWrittenToTheCache(t *testing.T) {
	t.Parallel()
	usage := llm.TokenUsage{InputTokens: 100_000, CachedInputTokens: 60_000, CacheWriteTokens: 30_000}
	pricing := config.ModelPricing{InputPer1M: 3, CachedPer1M: 0.3, CacheWritePer1M: 3.75, OutputPer1M: 15}
	tiered := func(above int) config.ModelPricing {
		p := pricing
		p.LongPrompt = &config.LongPromptPricing{AboveTokens: above, ModelPricing: config.ModelPricing{InputPer1M: 6, CachedPer1M: 0.6, CacheWritePer1M: 7.5, OutputPer1M: 30}}
		return p
	}
	for _, tc := range []struct {
		name    string
		usage   llm.TokenUsage
		pricing config.ModelPricing
		want    float64
	}{
		// 10k at 3, 60k at 0.3, 30k at 3.75
		{"its own price", usage, pricing, 0.03 + 0.018 + 0.1125},
		{"without a price it is input", usage, config.ModelPricing{InputPer1M: 3, CachedPer1M: 0.3, OutputPer1M: 15}, 0.09 + 0.018 + 0.03},
		{"a prompt at the limit of the short ones", usage, tiered(100_000), 0.03 + 0.018 + 0.1125},
		{"a longer one costs more as a whole", usage, tiered(99_999), 2 * (0.03 + 0.018 + 0.1125)},
		{"no other price", usage, config.ModelPricing{CacheWritePer1M: 3.75}, 0.1125},
		{"never more than the input holds", llm.TokenUsage{InputTokens: 100_000, CachedInputTokens: 60_000, CacheWriteTokens: 70_000}, pricing, 0.018 + 0.15},
	} {
		r, err := llm.NewRouter(map[string]llm.Client{"default": nil}, config.ModelsConfig{Main: config.ModelSpec{Model: "m"}})
		if err != nil {
			t.Fatal(err)
		}
		r.RecordUsage(config.ModelSpec{Model: "m", Pricing: tc.pricing}, tc.usage)
		if sum := r.Summary(); !sum.HasCostUSD || math.Abs(sum.TotalCostUSD-tc.want) > 1e-9 || sum.InputTokens != 100_000 {
			t.Errorf("%s: $%v for %d tokens, want $%v", tc.name, sum.TotalCostUSD, sum.InputTokens, tc.want)
		}
	}
}

func TestRouterEmbedRecordsEmbeddingUsage(t *testing.T) {
	t.Parallel()

	client := &usageEmbedClient{usage: llm.TokenUsage{InputTokens: 2000}}
	r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main: config.ModelSpec{Provider: "default", Model: "m", ContextWindow: 1000},
		Embedding: config.ModelSpec{
			Provider: "default",
			Model:    "emb",
			Pricing:  config.ModelPricing{InputPer1M: 0.5},
		},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	model, vecs, configured, err := r.Embed(context.Background(), []string{"a", "b"})
	if err != nil || !configured || model != "emb" || len(vecs) != 2 {
		t.Fatalf("Embed = (%q, %d vectors, %v, %v), want emb with 2 vectors", model, len(vecs), configured, err)
	}
	sum := r.Summary()
	if sum.EmbeddingTokens != 2000 {
		t.Errorf("EmbeddingTokens = %d, want 2000", sum.EmbeddingTokens)
	}
	if !sum.HasCostUSD || math.Abs(sum.TotalCostUSD-0.001) > 1e-12 {
		t.Errorf("TotalCostUSD = %v (has=%v), want 0.001", sum.TotalCostUSD, sum.HasCostUSD)
	}
	if sum.Turns != 0 || sum.InputTokens != 0 || sum.LastPromptTokens != 0 {
		t.Errorf("chat counters changed by an embeddings call: %+v", sum)
	}
}

func TestSelectMainUsesTheChosenModelsOwnSpec(t *testing.T) {
	t.Parallel()

	gpt5 := config.ModelSpec{Provider: "default", Model: "gpt-5", ContextWindow: 400_000,
		Pricing: config.ModelPricing{InputPer1M: 1.25}, ReasoningEffort: "medium", Efforts: []string{"low", "medium", "high"}}
	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}, "other": &fakeClient{}}, config.ModelsConfig{
		Main:    config.ModelSpec{Provider: "default", Model: "small", ContextWindow: 32_000},
		Choices: []config.ModelSpec{gpt5, {Provider: "missing", Model: "ghost", ContextWindow: 1000}},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	spec, listed, err := r.SelectMain("GPT-5", "")
	if err != nil || !listed || spec.ContextWindow != 400_000 || spec.Pricing.InputPer1M != 1.25 || spec.ReasoningEffort != "medium" {
		t.Fatalf("SelectMain listed = (%+v, %v, %v), want gpt-5 with its own window, pricing and default level", spec, listed, err)
	}
	if spec, _, err = r.SelectMain("gpt-5", "high"); err != nil || spec.ReasoningEffort != "high" {
		t.Fatalf("SelectMain with a level = (%+v, %v)", spec, err)
	}
	if _, _, err := r.SelectMain("gpt-5", "extreme"); err == nil {
		t.Fatal("a level the model does not offer must be refused")
	}
	if _, _, err := r.SelectMain("ghost", ""); err == nil {
		t.Fatal("a choice on an unconfigured provider must be refused")
	}
	if _, main, _ := r.Main(); main.Model != "gpt-5" || main.ReasoningEffort != "high" {
		t.Fatalf("refused switches must leave the last good model, got %+v", main)
	}

	spec, listed, err = r.SelectMain("unlisted-model", "")
	if err != nil || listed || spec.ContextWindow != 400_000 || spec.Pricing != (config.ModelPricing{}) || spec.ReasoningEffort != "" || spec.Efforts != nil {
		t.Fatalf("SelectMain unlisted = (%+v, %v, %v), want the old window, no pricing and no levels", spec, listed, err)
	}
}

func TestRouterReconfigureSwapsClientsAndPreservesSummary(t *testing.T) {
	t.Parallel()

	oldClient := &fakeClient{name: "old"}
	r, err := llm.NewRouter(map[string]llm.Client{"default": oldClient}, config.ModelsConfig{
		Main: config.ModelSpec{Provider: "default", Model: "old-model", ContextWindow: 64000},
	})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	r.RecordUsage(config.ModelSpec{}, llm.TokenUsage{InputTokens: 1200, OutputTokens: 300})

	newClient := &fakeClient{name: "new"}
	if err := r.Reconfigure(map[string]llm.Client{"default": newClient}, config.ModelsConfig{
		Main: config.ModelSpec{Provider: "default", Model: "new-model", ContextWindow: 128000},
	}); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}

	gotClient, gotSpec, err := r.Main()
	if err != nil {
		t.Fatalf("Main: %v", err)
	}
	if resp, err := gotClient.StreamChat(context.Background(), llm.ChatRequest{}, nil); err != nil || resp.Message.Content != "new" {
		t.Fatalf("answer of client %q, %v; want new", resp.Message.Content, err)
	}
	if gotSpec.Model != "new-model" || gotSpec.ContextWindow != 128000 {
		t.Fatalf("spec = %+v", gotSpec)
	}
	sum := r.Summary()
	if sum.Turns != 1 || sum.InputTokens != 1200 || sum.OutputTokens != 300 {
		t.Fatalf("Reconfigure dropped usage summary: %+v", sum)
	}

	// Invalid reconfigure leaves existing router intact.
	if err := r.Reconfigure(map[string]llm.Client{"other": newClient}, config.ModelsConfig{
		Main: config.ModelSpec{Provider: "default", Model: "broken"},
	}); err == nil {
		t.Fatal("expected Reconfigure with missing provider to fail")
	}
	if _, spec, _ := r.Main(); spec.Model != "new-model" {
		t.Fatalf("failed Reconfigure mutated router: %+v", spec)
	}
}

type listingClient struct {
	fakeClient
	models []llm.ModelInfo
}

func (c *listingClient) ListModels(context.Context) ([]llm.ModelInfo, error) { return c.models, nil }

func TestRouterSetMainChoicesFastAndListModels(t *testing.T) {
	t.Parallel()

	lister := &listingClient{models: []llm.ModelInfo{{ID: "m2", ContextWindow: 64000}}}
	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}, "local": lister}, config.ModelsConfig{
		Main: config.ModelSpec{Provider: "default", Model: "m1", ContextWindow: 128000},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := config.ModelSpec{Provider: "local", Model: "m2", ContextWindow: 64000, ReasoningEffort: "low", Efforts: []string{"low", "high"}}
	if err := r.SetMain(spec); err != nil {
		t.Fatal(err)
	}
	if _, m, _ := r.Main(); m.Model != "m2" || m.ContextWindow != 64000 || m.Provider != "local" {
		t.Errorf("main = %+v", m)
	}
	for name, bad := range map[string]config.ModelSpec{
		"empty":         {Provider: "default"},
		"unknown level": {Provider: "local", Model: "m2", ReasoningEffort: "medium", Efforts: []string{"low"}},
		"no provider":   {Provider: "ghost", Model: "m3"},
	} {
		if err := r.SetMain(bad); err == nil {
			t.Errorf("SetMain(%s) succeeded", name)
		}
	}
	if _, m, _ := r.Main(); m.Model != "m2" {
		t.Errorf("a refused SetMain changed main to %+v", m)
	}

	choices := []config.ModelSpec{spec}
	r.SetChoices(choices)
	choices[0].Model = "mutated"
	if _, ok := r.ModelsSnapshot().FindChoice("m2"); !ok {
		t.Error("SetChoices kept the caller's slice")
	}
	r.SetTier(llm.TierFast, config.ModelSpec{Provider: "default", Model: "tiny", ContextWindow: 8000})
	if _, f, _ := r.Fast(); f.Model != "tiny" {
		t.Errorf("fast = %+v", f)
	}

	if got, err := r.ListModels(context.Background(), "local"); err != nil || len(got) != 1 || got[0].ID != "m2" {
		t.Errorf("ListModels(local) = %+v, %v", got, err)
	}
	if _, err := r.ListModels(context.Background(), ""); err == nil {
		t.Error("a client that cannot list models listed some")
	}
	if _, err := r.ListModels(context.Background(), "ghost"); err == nil {
		t.Error("an unknown provider listed models")
	}
}
