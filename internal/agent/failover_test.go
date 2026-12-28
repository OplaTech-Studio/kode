package agent_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// downClient answers for every model but those that are down, and keeps the
// models it was asked for.
type downClient struct {
	llm.Client
	down   []string
	asked  []string
	tokens int // of input, reported for each answer
}

func (c *downClient) StreamChat(_ context.Context, req llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	c.asked = append(c.asked, req.Model)
	if slices.Contains(c.down, req.Model) {
		return llm.ChatResponse{}, llm.NewAPIError(&httpclient.StatusError{StatusCode: 503}, req.Model)
	}
	return llm.ChatResponse{
		Message:  llm.Message{Role: llm.RoleAssistant, Content: "answer from " + req.Model},
		HasUsage: true, Usage: llm.TokenUsage{InputTokens: c.tokens},
	}, nil
}

func failoverLoop(t *testing.T, client *downClient, models config.ModelsConfig, opts agent.LoopOptions) (*agent.Loop, *llm.Router) {
	t.Helper()
	models.Main.Model, models.Main.Fallbacks = "main", []string{"small"}
	models.Main.ContextWindow, models.Main.Pricing = 100_000, config.ModelPricing{InputPer1M: 5}
	models.Choices = []config.ModelSpec{
		{Model: "small", ContextWindow: 3000, Pricing: config.ModelPricing{InputPer1M: 1}},
		{Model: "main", ContextWindow: 100_000},
	}
	router, err := llm.NewRouter(map[string]llm.Client{"default": client}, models)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := agent.NewSession(agent.SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	opts.Session, opts.Router = sess, router
	return agent.NewLoop(opts), router
}

func TestLoopContinuesWithTheFallback(t *testing.T) {
	t.Parallel()

	client := &downClient{down: []string{"main"}, tokens: 100}
	loop, router := failoverLoop(t, client, config.ModelsConfig{}, agent.LoopOptions{})
	for range 2 {
		out, err := loop.RunTurn(context.Background(), "hello", agent.TurnHooks{})
		if err != nil || out.FinalMessage.Content != "answer from small" || out.ContextWindow != 3000 {
			t.Fatalf("%+v, %v", out, err)
		}
	}
	if want := []string{"main", "small", "small"}; !slices.Equal(client.asked, want) {
		t.Errorf("asked %v, want %v: the fallback stays", client.asked, want)
	}
	if got := router.Summary().TotalCostUSD; math.Abs(got-0.0002) > 1e-9 {
		t.Errorf("cost $%v, want the fallback's $0.0001 a request", got)
	}
}

// A history that fits the main model is compacted for a fallback that holds
// less, and the compaction itself, which the main model would do, goes to the
// fallback too.
func TestFailoverCompactsForTheSmallerModel(t *testing.T) {
	t.Parallel()

	client := &downClient{tokens: 2900}
	loop, _ := failoverLoop(t, client, config.ModelsConfig{}, agent.LoopOptions{})
	for range 3 {
		if _, err := loop.RunTurn(context.Background(), strings.Repeat("word ", 1500), agent.TurnHooks{}); err != nil {
			t.Fatal(err)
		}
	}
	client.asked, client.down = nil, []string{"main"}
	var actions []agent.BudgetAction
	counted := 0
	out, err := loop.RunTurn(context.Background(), "go on", agent.TurnHooks{
		OnBudgetAction: func(a agent.BudgetAction) { actions = append(actions, a) }, OnUsage: func(llm.TokenUsage, float64) { counted++ },
	})
	if err != nil || out.FinalMessage.Content != "answer from small" {
		t.Fatalf("%+v, %v", out, err)
	}
	if want := []string{"main", "small", "small"}; !slices.Equal(client.asked, want) || len(actions) == 0 {
		t.Errorf("asked %v with budget actions %+v, want %v with a compaction", client.asked, actions, want)
	}
	if counted != 2 {
		t.Errorf("the usage of %d requests was reported, want that of the compaction and of the answer", counted)
	}
}

// /compact goes through the same change of models, once.
func TestASummaryIsMadeByTheFallback(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ down, asked []string }{
		"main answers": {nil, []string{"main"}},
		"main is down": {[]string{"main"}, []string{"main", "small"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := &downClient{down: tc.down}
			_, router := failoverLoop(t, client, config.ModelsConfig{}, agent.LoopOptions{})
			history := []llm.Message{{Role: llm.RoleUser, Content: "fix the bug"}, {Role: llm.RoleAssistant, Content: "fixed"}}
			if _, _, err := agent.NewBudgetTracker().ForceCompact(t.Context(), history, agent.Compaction{Provider: router}); err != nil || !slices.Equal(client.asked, tc.asked) {
				t.Errorf("asked %v, error %v; want %v", client.asked, err, tc.asked)
			}
		})
	}
}

func TestFailoverNeverAnswersAnImageItCannotSee(t *testing.T) {
	t.Parallel()

	client := &downClient{down: []string{"main"}}
	loop, _ := failoverLoop(t, client, config.ModelsConfig{Main: config.ModelSpec{Vision: true}}, agent.LoopOptions{})
	_, err := loop.RunTurnWithImages(context.Background(), "[Image #1] what is this?", []llm.Image{testPNG}, agent.TurnHooks{})
	if _, isAPI := errors.AsType[*llm.APIError](err); !isAPI || !slices.Equal(client.asked, []string{"main"}) {
		t.Errorf("asked %v, error %v; want the error of the model with vision", client.asked, err)
	}
}

func TestFailoverEnds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		down   []string
		models config.ModelsConfig
		opts   agent.LoopOptions
		asked  []string
	}{
		{"every model is down", []string{"main", "small"}, config.ModelsConfig{}, agent.LoopOptions{}, []string{"main", "small"}},
		{"an agent bound to the main model", []string{"main"}, config.ModelsConfig{}, agent.LoopOptions{ModelChoice: "main"}, []string{"main"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &downClient{down: tc.down}
			loop, _ := failoverLoop(t, client, tc.models, tc.opts)
			_, err := loop.RunTurn(context.Background(), "hello", agent.TurnHooks{})
			if _, isAPI := errors.AsType[*llm.APIError](err); !isAPI || !slices.Equal(client.asked, tc.asked) {
				t.Errorf("asked %v, error %v; want %v and the provider's error", client.asked, err, tc.asked)
			}
		})
	}
}

// A strong model that sees no pictures leaves a plan about one to the main model, and a
// picture that a model cannot see keeps no other one from taking over.
func TestAPlanAboutAPictureIsMadeByAModelThatSeesIt(t *testing.T) {
	t.Parallel()
	for _, sees := range []bool{true, false} {
		client := &downClient{}
		loop, _ := failoverLoop(t, client, config.ModelsConfig{
			Main:   config.ModelSpec{Vision: true},
			Strong: config.ModelSpec{Model: "wise", ContextWindow: 100_000, Vision: sees},
		}, agent.LoopOptions{Planning: func() bool { return true }})
		want := []string{"main"}
		if sees {
			want = []string{"wise"}
		}
		if _, err := loop.RunTurnWithImages(t.Context(), "what is this?", []llm.Image{testPNG}, agent.TurnHooks{}); err != nil || !slices.Equal(client.asked, want) {
			t.Errorf("the strong model sees pictures: %v; asked %v, %v", sees, client.asked, err)
		}
	}
}

func TestTheTiersOfALoop(t *testing.T) {
	t.Parallel()

	tiers := config.ModelsConfig{
		Strong: config.ModelSpec{Model: "wise", ContextWindow: 100_000},
		Fast:   config.ModelSpec{Model: "quick", ContextWindow: 100_000},
	}
	small := tiers
	small.Strong.ContextWindow = 10
	planning := agent.LoopOptions{Planning: func() bool { return true }}
	for _, tc := range []struct {
		name   string
		down   []string
		models config.ModelsConfig
		opts   agent.LoopOptions
		asked  []string
	}{
		{"the main agent", nil, tiers, agent.LoopOptions{Planning: func() bool { return false }}, []string{"main"}},
		{"a plan", nil, tiers, planning, []string{"wise"}},
		{"a plan without a strong model", nil, config.ModelsConfig{}, planning, []string{"main"}},
		{"a plan about more than the strong model holds", nil, small, planning, []string{"main"}},
		{"a strong agent", nil, tiers, agent.LoopOptions{ModelChoice: "strong"}, []string{"wise"}},
		{"a strong agent without a strong model", nil, config.ModelsConfig{}, agent.LoopOptions{ModelChoice: "strong"}, []string{"main"}},
		{"the strong model is down", []string{"wise"}, tiers, planning, []string{"wise", "main"}},
		{"the fast model is down", []string{"quick"}, tiers, agent.LoopOptions{UseFastModel: true}, []string{"quick", "main"}},
		{"the fast and the main model are down", []string{"quick", "main"}, tiers, agent.LoopOptions{UseFastModel: true}, []string{"quick", "main", "small"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &downClient{down: tc.down}
			loop, _ := failoverLoop(t, client, tc.models, tc.opts)
			if _, err := loop.RunTurn(context.Background(), "hello", agent.TurnHooks{}); err != nil || !slices.Equal(client.asked, tc.asked) {
				t.Errorf("asked %v, error %v; want %v", client.asked, err, tc.asked)
			}
		})
	}
}
