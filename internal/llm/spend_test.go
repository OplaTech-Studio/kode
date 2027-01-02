package llm_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// answeringClient answers every request and counts them.
type answeringClient struct {
	fakeClient
	usage    *llm.TokenUsage
	finish   string
	text     string
	requests int
}

func (c *answeringClient) StreamChat(context.Context, llm.ChatRequest, func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.requests++
	if c.usage == nil {
		return llm.ChatResponse{}, nil
	}
	return llm.ChatResponse{HasUsage: true, Usage: *c.usage, FinishReason: c.finish, Message: llm.Message{Content: c.text}}, nil
}

func TestSpendCapStopsEveryChatRole(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	client := &answeringClient{usage: &llm.TokenUsage{InputTokens: 10, OutputTokens: 1}}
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

// A goal has a limit of its own, and the lower one of the two holds.
func TestAGoalHasItsOwnSpendCap(t *testing.T) {
	t.Parallel()
	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	r, err := llm.NewRouter(map[string]llm.Client{"default": &answeringClient{usage: &llm.TokenUsage{}}}, config.ModelsConfig{Main: config.ModelSpec{Model: "main", Pricing: priced}})
	if err != nil {
		t.Fatal(err)
	}
	r.RecordUsage(config.ModelSpec{Pricing: priced}, llm.TokenUsage{InputTokens: 500_000}) // $0.50
	for _, tc := range []struct {
		session, goal float64
		stops         bool
	}{{0, 0.4, true}, {0.4, 2, true}, {2, 0.4, true}, {2, 0.6, false}, {0, 0, false}} {
		if err := r.SetSpendCap(tc.session); err != nil {
			t.Fatal(err)
		}
		if err := r.SetGoalCap(tc.goal); err != nil {
			t.Fatal(err)
		}
		c, spec, err := r.Main()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); errors.Is(err, llm.ErrSpendCap) != tc.stops {
			t.Errorf("%+v: %v", tc, err)
		}
		// The limit of a goal begins at what the session had cost, so its sum tells nobody anything.
		if tc.stops && strings.Contains(err.Error(), "$") != (tc.session > 0 && tc.session < 0.5) {
			t.Errorf("%+v: it says %v", tc, err)
		}
	}
}

func TestSpendCapNeedsPricesAndUsage(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	for name, models := range map[string]config.ModelsConfig{
		"main":          {Main: config.ModelSpec{Model: "m"}},
		"only an input": {Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 1}}},
		"fast":          {Main: config.ModelSpec{Model: "m", Pricing: priced}, Fast: config.ModelSpec{Model: "f"}},
		"strong":        {Main: config.ModelSpec{Model: "m", Pricing: priced}, Strong: config.ModelSpec{Model: "s"}},
		"compact":       {Main: config.ModelSpec{Model: "m", Pricing: priced}, Compact: config.ModelSpec{Model: "c"}},
		"not a number":  {Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: math.NaN(), OutputPer1M: 1}}},
	} {
		r, err := llm.NewRouter(map[string]llm.Client{"default": &answeringClient{}}, models)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.SetSpendCap(1); !errors.Is(err, llm.ErrSpendCap) {
			t.Errorf("%s without a price: %v", name, err)
		}
	}

	for _, tc := range []struct {
		usage        *llm.TokenUsage
		finish, text string
		counted      bool
	}{
		{nil, "stop", "hi", false},
		{&llm.TokenUsage{}, "stop", "", false},
		{&llm.TokenUsage{}, "content_filter", "", false},
		{&llm.TokenUsage{InputTokens: 10}, "stop", "hi", false},
		{&llm.TokenUsage{InputTokens: 10}, "stop", "", true},
		{&llm.TokenUsage{InputTokens: 10}, "content_filter", "hi", true},
		{&llm.TokenUsage{HasReportedCost: true}, "stop", "hi", false},
		{&llm.TokenUsage{HasReportedCost: true, ReportedCostUSD: 0.1}, "stop", "hi", true},
		{&llm.TokenUsage{InputTokens: 10, OutputTokens: 1}, "stop", "hi", true},
	} {
		r, err := llm.NewRouter(map[string]llm.Client{"default": &answeringClient{usage: tc.usage, finish: tc.finish, text: tc.text}}, config.ModelsConfig{Main: config.ModelSpec{Model: "m", Pricing: priced}})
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
			t.Errorf("the first answer with usage %+v: %v", tc.usage, err)
		}
		if _, err := c.StreamChat(context.Background(), llm.ChatRequest{}, nil); errors.Is(err, llm.ErrSpendCap) == tc.counted {
			t.Errorf("a request after a %s answer with usage %+v: %v", tc.finish, tc.usage, err)
		}
	}
}

// A gateway reports no cost for what is billed to a key of the user's own.
func TestAPriceBeatsAReportedCostOfNothing(t *testing.T) {
	t.Parallel()

	priced := config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}}
	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}}, config.ModelsConfig{Main: priced})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		spec     config.ModelSpec
		reported float64
		total    float64
	}{
		{config.ModelSpec{Model: "free"}, 0, 0},
		{priced, 0, 2},
		{priced, 0.5, 2.5},
	} {
		r.RecordUsage(step.spec, llm.TokenUsage{InputTokens: 1_000_000, OutputTokens: 100_000, HasReportedCost: true, ReportedCostUSD: step.reported})
		if got := r.Summary(); math.Abs(got.TotalCostUSD-step.total) > 1e-9 || !got.HasCostUSD {
			t.Errorf("after %s with a reported cost of $%v: %+v, want $%v", step.spec.Model, step.reported, got, step.total)
		}
	}
}

func TestTokenCapsCountTheWholeSession(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		input, output, answered int
		want                    string
	}{
		"no cap":        {0, 0, 5, ""},
		"input tokens":  {1035, 0, 4, "stopped by the spend cap: 1040 input tokens of 1035"},
		"output tokens": {0, 53, 3, "stopped by the spend cap: 53 output tokens of 53"},
		"used up":       {1000, 0, 0, "stopped by the spend cap: 1000 input tokens of 1000"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := &answeringClient{usage: &llm.TokenUsage{InputTokens: 10, OutputTokens: 1}}
			r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{Main: config.ModelSpec{Model: "main"}})
			if err != nil {
				t.Fatal(err)
			}
			r.CountFrom(llm.UsageSummary{Turns: 7, InputTokens: 1000, OutputTokens: 50})
			r.SetTokenCaps(tc.input, tc.output)
			for range 5 {
				var c llm.Client
				var spec config.ModelSpec
				if c, spec, err = r.Main(); err != nil {
					t.Fatal(err)
				}
				if _, err = c.StreamChat(t.Context(), llm.ChatRequest{Model: "main"}, nil); err != nil {
					break
				}
				r.RecordUsage(spec, *client.usage)
			}
			if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, llm.ErrSpendCap) || err.Error() != tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if client.requests != tc.answered {
				t.Errorf("%d requests went out, want %d", client.requests, tc.answered)
			}
		})
	}
}

// The footer of a turn shows no cost when the model has no price, although the
// session has had one before.
func TestATurnWithoutAPriceHasNoCost(t *testing.T) {
	t.Parallel()
	priced := config.ModelSpec{Model: "priced", Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}}
	r, err := llm.NewRouter(map[string]llm.Client{"default": &answeringClient{}}, config.ModelsConfig{Main: priced})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		spec config.ModelSpec
		cost bool
	}{{priced, true}, {config.ModelSpec{Model: "free"}, false}, {priced, true}} {
		before := r.Summary()
		r.RecordUsage(tc.spec, llm.TokenUsage{InputTokens: 50_000})
		if turn := r.Summary().Since(before); turn.HasCostUSD != tc.cost || turn.InputTokens != 50_000 {
			t.Errorf("%s: %+v", tc.spec.Model, turn)
		}
	}
}

// slowClient sends an answer of 100 tokens in two pieces, with took between them.
type slowClient struct {
	llm.Client
	took time.Duration
}

func (c slowClient) StreamChat(_ context.Context, _ llm.ChatRequest, onEvent func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	time.Sleep(20 * time.Millisecond) // until the first piece the model does not write
	_ = onEvent(llm.StreamEvent{ReasoningDelta: "well"})
	time.Sleep(c.took)
	_ = onEvent(llm.StreamEvent{TextDelta: "yes"})
	return llm.ChatResponse{Usage: llm.TokenUsage{InputTokens: 10, OutputTokens: 100}, HasUsage: true}, nil
}

func TestHowFastTheModelWrites(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		took     time.Duration
		min, max float64
	}{
		"streamed":          {400 * time.Millisecond, 50, 260},
		"sent in one piece": {0, 0, 0}, // by a gateway that holds it back
	} {
		r, err := llm.NewRouter(map[string]llm.Client{"default": slowClient{took: tc.took}}, config.ModelsConfig{Main: config.ModelSpec{Model: "m"}})
		if err != nil {
			t.Fatal(err)
		}
		c, _, err := r.Main()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: "m"}, nil); err != nil {
			t.Fatal(err)
		}
		if got := r.Summary().TokensPerSecond(); got < tc.min || got > tc.max {
			t.Errorf("%s: %.0f tokens a second", name, got)
		}
	}
}

func TestGoalCapNeedsPrices(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	for name, models := range map[string]config.ModelsConfig{
		"main":          {Main: config.ModelSpec{Model: "m"}},
		"only an input": {Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 1}}},
		"fast":          {Main: config.ModelSpec{Model: "m", Pricing: priced}, Fast: config.ModelSpec{Model: "f"}},
		"strong":        {Main: config.ModelSpec{Model: "m", Pricing: priced}, Strong: config.ModelSpec{Model: "s"}},
		"compact":       {Main: config.ModelSpec{Model: "m", Pricing: priced}, Compact: config.ModelSpec{Model: "c"}},
		"fallback":      {Main: config.ModelSpec{Model: "m", Pricing: priced, Fallbacks: []string{"b"}}, Choices: []config.ModelSpec{{Model: "b"}}},
		"not a number":  {Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: math.NaN(), OutputPer1M: 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := &answeringClient{usage: &llm.TokenUsage{InputTokens: 10, OutputTokens: 1}, finish: "stop", text: "ok"}
			r, err := llm.NewRouter(map[string]llm.Client{"default": client}, models)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.SetGoalCap(1); !errors.Is(err, llm.ErrSpendCap) {
				t.Fatalf("SetGoalCap without a price: %v, want ErrSpendCap", err)
			}
			// A rejected goal cap must not stick and block ordinary uncapped requests.
			c, spec, err := r.Main()
			if err != nil {
				t.Fatalf("Main after rejected SetGoalCap: %v", err)
			}
			if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); err != nil {
				t.Fatalf("StreamChat after rejected SetGoalCap: %v", err)
			}
		})
	}
}

func TestGoalCapBlocksUnpricedSwitchAndFallback(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	client := &answeringClient{usage: &llm.TokenUsage{InputTokens: 1000, OutputTokens: 100}, finish: "stop", text: "ok"}
	r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "main", Pricing: priced},
		Choices: []config.ModelSpec{
			{Model: "main", Pricing: priced},
			{Model: "free"},
			{Model: "backup", Pricing: priced},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetGoalCap(1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.SelectMain("unlisted", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Main(); !errors.Is(err, llm.ErrSpendCap) {
		t.Fatalf("unlisted model under a goal cap: %v, want ErrSpendCap", err)
	}
	if client.requests != 0 {
		t.Fatalf("%d requests sent to unlisted model", client.requests)
	}
	if _, _, err := r.SelectMain("main", ""); err != nil {
		t.Fatal(err)
	}
	r.SetFallbacks([]string{"free", "backup"})
	_, mainSpec, err := r.Main()
	if err != nil {
		t.Fatal(err)
	}
	if !r.FailOver(mainSpec, llm.ErrSilent, false) {
		t.Fatal("FailOver did not pick the priced backup behind an unpriced one")
	}
	if _, spec, err := r.Main(); err != nil || spec.Model != "backup" {
		t.Fatalf("after FailOver: %s, %v; want backup", spec.Model, err)
	}
	if _, _, err := r.SelectMain("main", ""); err != nil {
		t.Fatal(err)
	}
	r.SetFallbacks([]string{"free"})
	if r.FailOver(mainSpec, llm.ErrSilent, false) {
		t.Error("FailOver switched to an unpriced backup under a goal cap")
	}
}

func TestGoalCapAllowsReportedCost(t *testing.T) {
	t.Parallel()

	gw := &answeringClient{usage: &llm.TokenUsage{InputTokens: 100, OutputTokens: 10, HasReportedCost: true, ReportedCostUSD: 0.30}, finish: "stop", text: "ok"}
	other := &answeringClient{usage: &llm.TokenUsage{InputTokens: 100, OutputTokens: 10}, finish: "stop", text: "ok"}
	r, err := llm.NewRouter(map[string]llm.Client{"gw": gw, "other": other}, config.ModelsConfig{
		Main:    config.ModelSpec{Provider: "gw", Model: "auto"},
		Choices: []config.ModelSpec{{Provider: "other", Model: "unpriced-other"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetGoalCap(0.5); !errors.Is(err, llm.ErrSpendCap) {
		t.Fatalf("before any reported cost: %v, want ErrSpendCap", err)
	}
	ask := func() (llm.Client, config.ModelSpec) {
		t.Helper()
		c, spec, err := r.Main()
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.RecordUsage(spec, resp.Usage)
		return c, spec
	}
	ask()
	if err := r.SetGoalCap(0.55); err != nil {
		t.Fatalf("SetGoalCap on cost-reporting provider: %v", err)
	}
	if _, _, err := r.Choice("unpriced-other"); !errors.Is(err, llm.ErrSpendCap) {
		t.Fatalf("unpriced model on another provider: %v, want ErrSpendCap", err)
	}
	c, spec := ask()
	if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); !errors.Is(err, llm.ErrSpendCap) {
		t.Fatalf("over goal cap with reported cost: %v, want ErrSpendCap", err)
	}
	if err := r.SetGoalCap(10); err != nil {
		t.Fatal(err)
	}
	gw.usage = &llm.TokenUsage{InputTokens: 100, OutputTokens: 10}
	if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); err != nil {
		t.Fatalf("first unbilled answer: %v", err)
	}
	if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); !errors.Is(err, llm.ErrSpendCap) {
		t.Fatalf("after cost reporting stopped: %v, want ErrSpendCap", err)
	}
}

func TestUncappedUnpricedTurnDoesNotBlockPricedGoal(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	client := &answeringClient{usage: &llm.TokenUsage{InputTokens: 100, OutputTokens: 10}, finish: "stop", text: "ok"}
	r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main:    config.ModelSpec{Model: "free"},
		Choices: []config.ModelSpec{{Model: "paid", Pricing: priced}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c, spec, err := r.Main()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.SelectMain("paid", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.SetGoalCap(1); err != nil {
		t.Fatalf("SetGoalCap after switching to priced model: %v", err)
	}
}

func TestUnmeteredClearsOnceUsageResumes(t *testing.T) {
	t.Parallel()

	priced := config.ModelPricing{InputPer1M: 1, OutputPer1M: 10}
	client := &answeringClient{finish: "stop", text: "ok"}
	r, err := llm.NewRouter(map[string]llm.Client{"default": client}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "m", Pricing: priced},
	})
	if err != nil {
		t.Fatal(err)
	}
	c, spec, err := r.Main()
	if err != nil {
		t.Fatal(err)
	}
	// First uncapped answer drops usage, then normal usage resumes.
	if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); err != nil {
		t.Fatal(err)
	}
	client.usage = &llm.TokenUsage{InputTokens: 100, OutputTokens: 10}
	if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.SetSpendCap(5); err != nil {
		t.Fatalf("SetSpendCap after usage resumed: %v", err)
	}
	if _, err := c.StreamChat(t.Context(), llm.ChatRequest{Model: spec.Model}, nil); err != nil {
		t.Fatalf("request after usage resumed: %v", err)
	}
}
