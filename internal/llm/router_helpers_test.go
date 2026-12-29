package llm_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

type balanceReadingClient struct {
	fakeClient
	left string
	err  error
}

func (c *balanceReadingClient) Balance(context.Context) (string, error) { return c.left, c.err }

func TestCacheHitRatioReportsTheCachedShareOfInput(t *testing.T) {
	t.Parallel()

	if got := (llm.UsageSummary{}).CacheHitRatio(); got != 0 {
		t.Errorf("CacheHitRatio without input = %v, want 0", got)
	}
	summary := llm.UsageSummary{InputTokens: 200, CachedInputTokens: 50}
	if got := summary.CacheHitRatio(); got != 25 {
		t.Errorf("CacheHitRatio = %v, want 25", got)
	}
}

func TestIsTierTellsTierModelsFromTheMainOne(t *testing.T) {
	t.Parallel()

	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{name: "d"}}, config.ModelsConfig{
		Main:   config.ModelSpec{Model: "main"},
		Strong: config.ModelSpec{Model: "strong"},
		Fast:   config.ModelSpec{Model: "fast"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		spec config.ModelSpec
		want bool
	}{
		{config.ModelSpec{Model: "strong"}, true},
		{config.ModelSpec{Model: "fast"}, true},
		{config.ModelSpec{Model: "main"}, false},
		{config.ModelSpec{Model: "other"}, false},
	} {
		if got := r.IsTier(tc.spec); got != tc.want {
			t.Errorf("IsTier(%q) = %v, want %v", tc.spec.Model, got, tc.want)
		}
	}
}

// A request waiting on the old model must learn when the user picks another.
func TestSwitchedClosesWhenTheUserChoosesAnotherModel(t *testing.T) {
	t.Parallel()

	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{name: "d"}}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "main"},
	})
	if err != nil {
		t.Fatal(err)
	}
	before := r.Switched()
	select {
	case <-before:
		t.Fatal("Switched was closed before any choice")
	default:
	}
	if _, _, err := r.SelectMain("another", ""); err != nil {
		t.Fatalf("SelectMain: %v", err)
	}
	select {
	case <-before:
	case <-time.After(time.Second):
		t.Fatal("Switched stayed open after SelectMain")
	}
	after := r.Switched()
	select {
	case <-after:
		t.Error("the new Switched was closed at once")
	default:
	}
}

func TestBalanceOnlyAnswersFromAProviderThatTells(t *testing.T) {
	t.Parallel()

	reading := &balanceReadingClient{left: "$3.50"}
	r, err := llm.NewRouter(map[string]llm.Client{
		"default": &fakeClient{name: "plain"},
		"metered": reading,
	}, config.ModelsConfig{Main: config.ModelSpec{Provider: "default", Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := r.Balance(t.Context()); got != "" || err != nil {
		t.Errorf("Balance of a provider that does not tell = %q, %v; want empty, nil", got, err)
	}
	if err := r.Reconfigure(map[string]llm.Client{"metered": reading}, config.ModelsConfig{Main: config.ModelSpec{Provider: "metered", Model: "m"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Balance(t.Context()); got != "$3.50" || err != nil {
		t.Errorf("Balance = %q, %v; want $3.50", got, err)
	}
	reading.err = errors.New("balance unavailable")
	if _, err := r.Balance(t.Context()); err == nil {
		t.Error("Balance hid the provider error")
	}
}

type failedAnswerClient struct{}

func (failedAnswerClient) StreamChat(ctx context.Context, _ llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	if err := llm.CountFailedAnswer(ctx, llm.TokenUsage{InputTokens: 12, OutputTokens: 3}); err != nil {
		return llm.ChatResponse{}, err
	}
	return llm.ChatResponse{}, errors.New("cut off upstream")
}

func (failedAnswerClient) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

// Tokens a provider reports for an answer that then failed still count toward
// the session caps.
func TestCountFailedAnswerRecordsUsageForTheNextCapCheck(t *testing.T) {
	t.Parallel()

	r, err := llm.NewRouter(map[string]llm.Client{"default": failedAnswerClient{}}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "m", Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	client, _, err := r.Main()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.StreamChat(t.Context(), llm.ChatRequest{}, nil); err == nil {
		t.Fatal("StreamChat of a failed answer returned no error")
	}
	summary := r.Summary()
	if summary.InputTokens != 12 || summary.OutputTokens != 3 || summary.Turns != 1 {
		t.Errorf("summary = %+v, want the failed answer's 12 input and 3 output tokens", summary)
	}
	if err := llm.CountFailedAnswer(context.Background(), llm.TokenUsage{InputTokens: 99}); err != nil {
		t.Errorf("CountFailedAnswer outside a metered turn = %v, want nil", err)
	}
}

func TestValidToolArgumentsAcceptsOnlyCompleteJSONObjects(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]bool{
		`{"path":"a.go"}`: true,
		"  {\"n\":1}\n":   true,
		`{"path":"a.go"`:  false,
		`["a"]`:           false,
		`{"a":}`:          false,
		``:                false,
	} {
		if got := llm.ValidToolArguments(raw); got != want {
			t.Errorf("ValidToolArguments(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestRetryNoticeAndQuotaWaitTravelInContext(t *testing.T) {
	t.Parallel()

	var noContext context.Context
	if llm.RetryNoticeFromContext(noContext) != nil {
		t.Error("RetryNoticeFromContext(nil) returned a function")
	}
	plain := t.Context()
	if llm.WithRetryNotice(plain, nil) != plain {
		t.Error("WithRetryNotice(nil) replaced the context")
	}
	if llm.RetryNoticeFromContext(plain) != nil {
		t.Error("a plain context carried a retry notice")
	}
	noticed := false
	ctx := llm.WithRetryNotice(plain, func(next llm.Retry) {
		noticed = next.Attempt == 1 && next.Most == 3
	})
	fn := llm.RetryNoticeFromContext(ctx)
	if fn == nil {
		t.Fatal("RetryNoticeFromContext lost the observer")
	}
	fn(llm.Retry{Attempt: 1, Most: 3, Delay: time.Second, Err: errors.New("again")})
	if !noticed {
		t.Error("the observer was not called with the retry numbers")
	}
	if llm.WaitsForQuota(plain) {
		t.Error("a plain context waited for quota")
	}
	if !llm.WaitsForQuota(llm.WithQuotaWait(plain, func() bool { return true })) {
		t.Error("WithQuotaWait(true) was not reported")
	}
	if llm.WaitsForQuota(llm.WithQuotaWait(plain, func() bool { return false })) {
		t.Error("WithQuotaWait(false) was reported as true")
	}
}

func TestImageMediaTypeRejectsNonImages(t *testing.T) {
	t.Parallel()

	if got := llm.ImageMediaType([]byte("just some text")); got != "" {
		t.Errorf("ImageMediaType(text) = %q, want empty", got)
	}
}
