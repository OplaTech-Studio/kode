package llm_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

func apiStatus(code int) error {
	return fmt.Errorf("ask: %w", llm.NewAPIError(&httpclient.StatusError{StatusCode: code}, "m"))
}

func failoverRouter(t *testing.T) *llm.Router {
	t.Helper()
	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}, "other": &fakeClient{}}, config.ModelsConfig{
		Main: config.ModelSpec{Model: "a", Fallbacks: []string{"a", "B", "c"}},
		Choices: []config.ModelSpec{
			{Provider: "default", Model: "a"},
			{Provider: "other", Model: "b", ContextWindow: 10, Vision: true},
			{Model: "c"}, {Model: "d"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mainModel(t *testing.T, r *llm.Router) config.ModelSpec {
	t.Helper()
	_, spec, err := r.Main()
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func TestFailOverOnlyForAnUnavailableProvider(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		err  error
		over bool
	}{
		{llm.ErrSilent, true}, {llm.ErrStreamIdleTimeout, true}, {apiStatus(429), true}, {apiStatus(500), true}, {apiStatus(503), true}, {apiStatus(529), true},
		{apiStatus(402), true}, {llm.NewAPIError(&httpclient.StatusError{StatusCode: 400, Body: `{"error":{"message":"Your credit balance is too low"}}`}, "m"), true},
		{llm.ErrGarbled, true}, {llm.ErrInvalidStreamContentType, true},
		{apiStatus(401), true}, {apiStatus(403), true}, {apiStatus(404), true}, {apiStatus(408), true}, {apiStatus(410), true}, {apiStatus(424), true}, {fmt.Errorf("%w: set X", llm.ErrNoAPIKey), true}, {apiStatus(400), false},
		{io.ErrUnexpectedEOF, false}, {llm.ErrSpendCap, false},
	} {
		r := failoverRouter(t)
		if got := r.FailOver(mainModel(t, r), tc.err, false); got != tc.over || (mainModel(t, r).Model == "b") != tc.over {
			t.Errorf("%v: failed over %v to %s", tc.err, got, mainModel(t, r).Model)
		}
	}
}

func TestFailOverWalksTheListOnce(t *testing.T) {
	t.Parallel()

	r := failoverRouter(t)
	var switches []string
	r.OnFailOver(func(_ string, from, to config.ModelSpec, _ error) {
		switches = append(switches, from.Model+">"+to.Model)
	})

	a := mainModel(t, r)
	if !r.HasFallback(a, false) || !r.FailOver(a, apiStatus(503), false) {
		t.Fatal("a has a fallback")
	}
	b := mainModel(t, r)
	if b.Provider != "other" || b.ContextWindow != 10 || !b.Vision {
		t.Errorf("the fallback lost its own settings: %+v", b)
	}
	if !r.FailOver(a, apiStatus(503), false) || mainModel(t, r).Model != "b" {
		t.Error("a second request that failed on a should go on with b")
	}
	if r.FailOver(config.ModelSpec{Model: "d"}, apiStatus(503), false) {
		t.Error("d was never the main model")
	}
	if !r.FailOver(b, apiStatus(429), false) || mainModel(t, r).Model != "c" {
		t.Errorf("want c, the last fallback; got %s", mainModel(t, r).Model)
	}
	if c := mainModel(t, r); r.HasFallback(c, false) || r.HasFallback(a, false) {
		t.Error("nobody takes over from the last one")
	}
	if r.FailOver(mainModel(t, r), apiStatus(429), false) || mainModel(t, r).Model != "a" {
		t.Errorf("with every model down the next request should start at a, not %s", mainModel(t, r).Model)
	}
	if got := fmt.Sprint(switches); got != "[a>b b>c]" {
		t.Errorf("switches %s", got)
	}

	// A model the user picks starts the list again.
	if _, _, err := r.SelectMain("d", ""); err != nil {
		t.Fatal(err)
	}
	if !r.FailOver(mainModel(t, r), apiStatus(503), false) || mainModel(t, r).Model != "a" {
		t.Errorf("after /model d: want a, got %s", mainModel(t, r).Model)
	}
}

// A key that was refused is not tried once more with another model of the same provider.
func TestFailOverAfterARefusedKeyGoesToAnotherProvider(t *testing.T) {
	t.Parallel()
	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}, "other": &fakeClient{}}, config.ModelsConfig{
		Main:    config.ModelSpec{Model: "a", Fallbacks: []string{"c", "b"}},
		Choices: []config.ModelSpec{{Provider: "default", Model: "a"}, {Provider: "default", Model: "c"}, {Provider: "other", Model: "b"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !r.FailOver(mainModel(t, r), apiStatus(401), false) || mainModel(t, r).Model != "b" || r.Chosen().Model != "a" {
		t.Errorf("want b, got %s in place of %s", mainModel(t, r).Model, r.Chosen().Model)
	}
	if _, _, err := r.SelectMain("a", ""); err != nil {
		t.Fatal(err)
	}
	r.SetFallbacks([]string{"c"})
	r.OnFailOver(func(_ string, from, to config.ModelSpec, _ error) { t.Errorf("%s > %s", from.Model, to.Model) })
	if r.FailOver(mainModel(t, r), apiStatus(401), false) || mainModel(t, r).Model != "a" {
		t.Errorf("only c is left, which has the same key, and %s takes over", mainModel(t, r).Model)
	}
}

func TestKeyRefusedOn400And403(t *testing.T) {
	t.Parallel()
	apiErr := func(code int, body string) error {
		return fmt.Errorf("ask: %w", llm.NewAPIError(&httpclient.StatusError{StatusCode: code, Body: body}, "a"))
	}
	newRouter := func() *llm.Router {
		r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}, "other": &fakeClient{}}, config.ModelsConfig{
			Main:    config.ModelSpec{Model: "a", Fallbacks: []string{"c", "b"}},
			Choices: []config.ModelSpec{{Provider: "default", Model: "a"}, {Provider: "default", Model: "c"}, {Provider: "other", Model: "b"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	const invalidKey400 = `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"reason":"API_KEY_INVALID"}]}}`
	for name, tc := range map[string]struct {
		err        error
		keyRefused bool
		over       bool
		wantModel  string
	}{
		"400 invalid key":       {apiErr(400, invalidKey400), true, true, "b"},
		"400 invalid grant":     {apiErr(400, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`), true, true, "b"},
		"400 ordinary bad req":  {apiErr(400, `{"error":{"message":"invalid schema"}}`), false, false, "a"},
		"403 expired token":     {apiErr(403, `{"message":"The security token included in the request is expired"}`), true, true, "b"},
		"403 invalid key body":  {apiErr(403, `{"error":{"message":"API key not valid","details":[{"reason":"API_KEY_INVALID"}]}}`), true, true, "b"},
		"403 per-model refusal": {apiErr(403, `{"error":{"message":"Project does not have access to this model"}}`), false, true, "c"},
		"403 bare status":       {apiStatus(403), false, true, "c"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := llm.KeyRefused(tc.err); got != tc.keyRefused {
				t.Errorf("KeyRefused = %v, want %v", got, tc.keyRefused)
			}
			r := newRouter()
			if got := r.FailOver(mainModel(t, r), tc.err, false); got != tc.over || mainModel(t, r).Model != tc.wantModel {
				t.Errorf("FailOver = %v -> %s, want %v -> %s", got, mainModel(t, r).Model, tc.over, tc.wantModel)
			}
		})
	}
}

// A fallback may be misconfigured without the user knowing: the next one takes over.
func TestFailOverPassesABrokenFallback(t *testing.T) {
	t.Parallel()

	for _, err := range []error{apiStatus(401), apiStatus(403), apiStatus(404), fmt.Errorf("%w: set X", llm.ErrNoAPIKey)} {
		r := failoverRouter(t)
		if !r.FailOver(mainModel(t, r), apiStatus(503), false) || !r.FailOver(mainModel(t, r), err, false) || mainModel(t, r).Model != "c" {
			t.Errorf("%v of b: want c, got %s", err, mainModel(t, r).Model)
		}
	}
	r := failoverRouter(t)
	if !r.FailOver(mainModel(t, r), apiStatus(503), false) || r.FailOver(mainModel(t, r), apiStatus(400), false) {
		t.Error("a request a fallback refuses is no reason to ask another")
	}
}

func TestFailOverWithImagesNeedsVision(t *testing.T) {
	t.Parallel()

	r := failoverRouter(t)
	if !r.FailOver(mainModel(t, r), apiStatus(503), true) || mainModel(t, r).Model != "b" {
		t.Fatalf("want b, which sees images; got %s", mainModel(t, r).Model)
	}
	if r.FailOver(mainModel(t, r), apiStatus(503), true) {
		t.Errorf("%s took over without seeing the images", mainModel(t, r).Model)
	}
}

func TestSpendCapNeedsPricesOfFallbacks(t *testing.T) {
	t.Parallel()

	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}}, config.ModelsConfig{
		Main:    config.ModelSpec{Model: "a", Pricing: config.ModelPricing{InputPer1M: 1, OutputPer1M: 1}, Fallbacks: []string{"b"}},
		Choices: []config.ModelSpec{{Model: "b"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetSpendCap(1); !errors.Is(err, llm.ErrSpendCap) {
		t.Errorf("a fallback without a price: %v", err)
	}
}

func TestMainDoesTheWorkOfATierForAWhile(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := failoverRouter(t)
		r.SetTier(llm.TierStrong, config.ModelSpec{Provider: "other", Model: "wise", Vision: true})
		r.SetTier(llm.TierFast, config.ModelSpec{Model: "quick"})
		var told []string
		r.OnFailOver(func(tier string, from, to config.ModelSpec, _ error) {
			told = append(told, tier+" "+from.Model+">"+to.Model)
		})
		strong := func() config.ModelSpec {
			_, spec, err := r.Choice(llm.TierStrong)
			if err != nil {
				t.Fatal(err)
			}
			return spec
		}
		wise := strong()
		if wise.Provider != "other" || !wise.Vision {
			t.Fatalf("strong = %+v", wise)
		}
		if r.FailOver(wise, apiStatus(400), false) || r.FailOver(wise, apiStatus(503), true) || strong().Model != "wise" {
			t.Error("a bad request, or images that main cannot see, are no reason to take over")
		}
		if stopped := (&url.Error{Op: "Post", URL: "x", Err: context.Canceled}); r.FailOver(wise, stopped, false) {
			t.Error("the user stopped the request: that is no reason either")
		}
		if refused := (&url.Error{Op: "Post", URL: "x", Err: io.EOF}); !r.FailOver(config.ModelSpec{Model: "quick"}, refused, false) {
			t.Error("a server that cannot be reached is one")
		}
		r.SetTier(llm.TierFast, config.ModelSpec{Model: "quick"})
		for range 2 { // of an account without money, by two agents at once
			if !r.FailOver(wise, apiStatus(402), false) || strong().Model != "a" {
				t.Errorf("want main in place of wise, got %+v", strong())
			}
		}
		if _, fast, _ := r.Fast(); fast.Model != "quick" {
			t.Errorf("fast = %+v: it is not down", fast)
		}
		time.Sleep(11 * time.Minute)
		if strong().Model != "wise" {
			t.Error("the strong model is not tried again")
		}
		if got := fmt.Sprint(told); got != "[fast quick>a strong wise>a]" {
			t.Errorf("told %s", got)
		}
	})
}

func TestTheChosenModelComesBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := failoverRouter(t)
		if _, back := r.ComeBack(); back || !r.FailOver(mainModel(t, r), apiStatus(429), false) {
			t.Fatal("nothing has failed yet, and then the first one does")
		}
		time.Sleep(9 * time.Minute)
		if _, back := r.ComeBack(); back || mainModel(t, r).Model != "b" || r.Chosen().Model != "a" {
			t.Errorf("after nine minutes main is %s and chosen %s, back %v", mainModel(t, r).Model, r.Chosen().Model, back)
		}
		r.SetFallbacks([]string{"c"})
		time.Sleep(2 * time.Minute)
		if spec, back := r.ComeBack(); !back || spec.Model != "a" || mainModel(t, r).Model != "a" {
			t.Errorf("came back %v to %s", back, spec.Model)
		}
		if r.FailOver(mainModel(t, r), apiStatus(429), false); mainModel(t, r).Model != "c" {
			t.Errorf("main = %s: the backup set meanwhile is lost", mainModel(t, r).Model)
		}
		if _, _, err := r.SelectMain("d", ""); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		if _, back := r.ComeBack(); back || r.Chosen().Model != "d" {
			t.Errorf("the choice of the user does not stay: %s", r.Chosen().Model)
		}
	})
}

// stallingClient tells its usage and then nothing more.
type stallingClient struct{ llm.Client }

func (stallingClient) StreamChat(ctx context.Context, _ llm.ChatRequest, _ func(llm.StreamEvent) error) (llm.ChatResponse, error) {
	return llm.ChatResponse{}, errors.Join(llm.ErrStreamIdleTimeout, llm.CountFailedAnswer(ctx, llm.TokenUsage{InputTokens: 9}))
}

// In a turn that lasts for hours the backup fails long after the first model is well again.
func TestTheFirstModelTakesOverFromTheLastBackup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{}, "other": stallingClient{}}, config.ModelsConfig{
			Main: config.ModelSpec{Model: "a", Fallbacks: []string{"b"}}, Choices: []config.ModelSpec{{Model: "a"}, {Provider: "other", Model: "b"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		fail := func(over bool, model string) {
			t.Helper()
			if got := r.FailOver(mainModel(t, r), apiStatus(503), false); got != over || mainModel(t, r).Model != model {
				t.Errorf("failed over %v to %s, want %v to %s", got, mainModel(t, r).Model, over, model)
			}
		}
		fail(true, "b")
		time.Sleep(3 * time.Hour)
		b := mainModel(t, r)
		fail(true, "a")
		if !r.FailOver(b, apiStatus(503), false) || mainModel(t, r).Model != "a" {
			t.Error("another agent that failed on the backup does not go on")
		}
		fail(true, "b") // both are down now, and each takes its time to say so
		time.Sleep(20 * time.Minute)
		fail(false, "a")
		time.Sleep(20 * time.Minute)
		fail(true, "b")
		time.Sleep(20 * time.Minute)
		fail(false, "a")
		fail(true, "b")
		client, _, err := r.Main()
		if err != nil {
			t.Fatal(err)
		}
		// An answer that stalls after the provider has told its usage is none.
		if _, err := client.StreamChat(t.Context(), llm.ChatRequest{}, nil); err == nil {
			t.Fatal("the backup answers")
		}
		time.Sleep(20 * time.Minute)
		fail(false, "a")
		fail(true, "b")
		r.RecordUsage(b, llm.TokenUsage{InputTokens: 1}) // it answers again
		time.Sleep(time.Hour)
		fail(true, "a")
	})
}

func TestWithoutABackupNobodyTakesOver(t *testing.T) {
	t.Parallel()
	r := failoverRouter(t)
	r.SetFallbacks(nil)
	r.OnFailOver(func(_ string, from, to config.ModelSpec, _ error) {
		t.Errorf("%s takes over from %s", to.Model, from.Model)
	})
	if r.FailOver(mainModel(t, r), apiStatus(402), false) {
		t.Error("the only model is asked again")
	}
}

// Nothing of a configuration that /setup has replaced comes back when the new
// provider is not there for a moment.
func TestAFailOverForgetsTheConfigurationBefore(t *testing.T) {
	t.Parallel()
	r, err := llm.NewRouter(map[string]llm.Client{"default": &fakeClient{name: "old"}}, config.ModelsConfig{
		Main:    config.ModelSpec{Provider: "default", Model: "old-main", Fallbacks: []string{"old-backup"}},
		Choices: []config.ModelSpec{{Provider: "default", Model: "old-main"}, {Provider: "default", Model: "old-backup"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, old, err := r.Main()
	if err != nil || !r.FailOver(old, apiStatus(429), false) {
		t.Fatalf("no failover to the backup: %v", err)
	}
	next := config.ModelSpec{Provider: "newp", Model: "new-main"}
	if err := r.Reconfigure(map[string]llm.Client{"newp": &fakeClient{name: "new"}}, config.ModelsConfig{Main: next, Choices: []config.ModelSpec{next}}); err != nil {
		t.Fatal(err)
	}
	r.FailOver(next, apiStatus(503), false)
	if _, spec, err := r.Main(); err != nil || !llm.SameModel(spec, next) {
		t.Errorf("the main model is %+v, %v", spec, err)
	}
}
