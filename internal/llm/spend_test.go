package llm_test

import (
	"context"
	"errors"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// answeringClient answers every request and counts them.
type answeringClient struct {
	fakeClient
	hasUsage bool
	requests int
}

func (c *answeringClient) StreamChat(context.Context, llm.ChatRequest, func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.requests++
	return llm.ChatResponse{HasUsage: c.hasUsage}, nil
}

func TestSpendCapStopsEveryChatRole(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	client := &answeringClient{hasUsage: true}
	r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main:    config.ModelSpec{Model: "main", Pricing: priced},
		Fast:    config.ModelSpec{Model: "fast", Pricing: priced},
		Choices: []config.ModelSpec{{Model: "pick", Pricing: priced}, {Model: "free"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetSpendCap(0.5); err != nil {
		t.Fatal(err)
	}
	roles := map[string]func() (llm.Client, config.ModelSpec, error){
		"main": r.Main, "fast": r.Fast, "compact": r.Compact,
		"choice": func() (llm.Client, config.ModelSpec, error) { return r.Choice("pick") },
	}
	ask := func(role func() (llm.Client, config.ModelSpec, error)) error {
		c, spec, err := role()
		if err != nil {
			return err
		}
		_, err = c.StreamChat(context.Background(), llm.ChatRequest{Model: spec.Model}, nil)
		return err
	}
	for name, role := range roles {
		if err := ask(role); err != nil {
			t.Errorf("%s under the cap: %v", name, err)
		}
	}
	r.RecordUsage(config.ModelSpec{Pricing: priced}, llm.TokenUsage{InputTokens: 500_000}) // $0.50
	sent := client.requests
	for name, role := range roles {
		if err := ask(role); !errors.Is(err, llm.ErrSpendCap) {
			t.Errorf("%s at the cap: %v", name, err)
		}
	}
	if client.requests != sent {
		t.Errorf("%d requests were sent at the cap", client.requests-sent)
	}
	if _, _, err := r.Choice("free"); !errors.Is(err, llm.ErrSpendCap) {
		t.Errorf("a model without pricing under a cap: %v", err)
	}
}

func TestSpendCapNeedsPricesAndUsage(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	client := &answeringClient{}
	for name, models := range map[string]config.ModelsConfig{
		"main":          {Main: config.ModelSpec{Model: "m"}},
		"only an input": {Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 1}}},
		"fast":          {Main: config.ModelSpec{Model: "m", Pricing: priced}, Fast: config.ModelSpec{Model: "f"}},
		"compact":       {Main: config.ModelSpec{Model: "m", Pricing: priced}, Compact: config.ModelSpec{Model: "c"}},
	} {
		r, err := llm.NewRouter(map[string]llm.Client{"default": client}, models)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.SetSpendCap(1); !errors.Is(err, llm.ErrSpendCap) {
			t.Errorf("%s without a price: %v", name, err)
		}
	}

	r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: "m", Pricing: priced}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetSpendCap(1); err != nil {
		t.Fatal(err)
	}
	c, _, err := r.Main()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.StreamChat(context.Background(), llm.ChatRequest{}, nil); err != nil {
		t.Errorf("the first answer without usage: %v", err)
	}
	if _, err := c.StreamChat(context.Background(), llm.ChatRequest{}, nil); !errors.Is(err, llm.ErrSpendCap) {
		t.Errorf("a request after an answer without usage: %v", err)
	}
}
