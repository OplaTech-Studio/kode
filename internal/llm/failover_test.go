package llm_test

import (
	"errors"
	"fmt"
	"io"
	"testing"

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
		{apiStatus(429), true}, {apiStatus(500), true}, {apiStatus(503), true}, {apiStatus(529), true},
		{apiStatus(400), false}, {apiStatus(401), false}, {apiStatus(404), false},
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
	r.OnFailOver(func(from, to config.ModelSpec, _ error) { switches = append(switches, from.Model+">"+to.Model) })

	a := mainModel(t, r)
	if !r.FailOver(a, apiStatus(503), false) {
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

// A fallback may be misconfigured without the user knowing: what would be an
// error of the main model to fix makes the next fallback take over.
func TestFailOverPassesABrokenFallback(t *testing.T) {
	t.Parallel()

	for _, err := range []error{apiStatus(401), apiStatus(403), apiStatus(404), fmt.Errorf("%w: set X", llm.ErrNoAPIKey)} {
		r := failoverRouter(t)
		if r.FailOver(mainModel(t, r), err, false) {
			t.Errorf("%v replaced the main model", err)
		}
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
