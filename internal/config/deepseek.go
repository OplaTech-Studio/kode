package config

import (
	"cmp"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"
)

// DeepSeekBaseURL is where DeepSeek serves its API.
const DeepSeekBaseURL = "https://api.deepseek.com"

func isDeepSeek(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && strings.EqualFold(u.Hostname(), "api.deepseek.com")
}

// KnownModel is what kode knows of a model whose provider lists only its name.
type KnownModel struct {
	ContextWindow int
	Vision        bool
	Efforts       []string
	Pricing       ModelPricing
}

// PeakPricing has the rates of the hours in which a provider charges more.
type PeakPricing struct {
	Hours        [][2]int `yaml:"utc_hours"` // each from the first up to the second, Monday to Friday
	ModelPricing `yaml:",inline"`
}

func (p *PeakPricing) sane() bool {
	return len(p.Hours) > 0 && p.InputPer1M > 0 && p.OutputPer1M > 0 && p.Peak == nil && p.LongPrompt == nil &&
		!slices.ContainsFunc(p.Hours, func(h [2]int) bool { return h[0] < 0 || h[0] >= h[1] || h[1] > 24 })
}

func (p *PeakPricing) covers(at time.Time) bool {
	at = at.UTC()
	if day := at.Weekday(); day == time.Saturday || day == time.Sunday {
		return false
	}
	return slices.ContainsFunc(p.Hours, func(h [2]int) bool { return at.Hour() >= h[0] && at.Hour() < h[1] })
}

// deepSeekEfforts are the levels that DeepSeek tells apart: it takes medium and
// xhigh for high. Without one a model thinks at high, and with none not at all.
var deepSeekEfforts = []string{"none", "low", "high", "max"}

// deepSeekPrice doubles in the peak hours. DeepSeek leaves them out on Chinese
// public holidays; kode does not know those and counts too much on them.
// https://api-docs.deepseek.com/quick_start/pricing, read on 2026-12-25.
func deepSeekPrice(miss, hit, output float64) ModelPricing {
	rates := func(times float64) ModelPricing {
		return ModelPricing{InputPer1M: miss * times, CachedPer1M: hit * times, OutputPer1M: output * times}
	}
	p := rates(1)
	p.Peak = &PeakPricing{Hours: [][2]int{{1, 4}, {6, 10}}, ModelPricing: rates(2)}
	return p
}

// DeepSeekModel returns what kode knows of a model of DeepSeek's own API.
func DeepSeekModel(name string) (m KnownModel, ok bool) {
	m = KnownModel{ContextWindow: 1_000_000, Efforts: deepSeekEfforts}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "deepseek-flash", "deepseek-v4-flash", "deepseek-v4-flash-vision-exp": // the last two are older names of the first
		m.Vision, m.Pricing = true, deepSeekPrice(0.15, 0.003, 0.60)
	case "deepseek-v4-pro":
		m.Pricing = deepSeekPrice(0.66, 0.022, 1.98)
	default:
		return KnownModel{}, false
	}
	return m, true
}

// isDeepSeeks reports whether p is what kode knows of model, and so need not be written down: kode
// keeps it up to date.
func (p ModelPricing) isDeepSeeks(model string) bool {
	known, ok := DeepSeekModel(model)
	return ok && reflect.DeepEqual(known.Pricing, p)
}

// fillKnownModel adds what kode knows of the model of spec to what the config
// leaves out.
func (c *Config) fillKnownModel(spec *ModelSpec) {
	provider := spec.Provider
	if provider == "" {
		provider = DefaultProvider
	}
	if c.Providers[provider].withDefaults().Protocol != ProtocolDeepSeek {
		return
	}
	m, ok := DeepSeekModel(spec.Model)
	if !ok {
		return
	}
	if spec.ContextWindow == 0 {
		spec.ContextWindow = m.ContextWindow
	}
	if len(spec.Efforts) == 0 {
		spec.Efforts = slices.Clone(m.Efforts)
	}
	if spec.Pricing == (ModelPricing{}) {
		spec.Pricing = m.Pricing
	}
}

// fillKnownModels fills what kode knows of built-in models (and the default
// main context window) wherever the config left them out.
func (c *Config) fillKnownModels() {
	c.fillKnownModel(&c.Models.Main)
	c.Models.Main.ContextWindow = cmp.Or(c.Models.Main.ContextWindow, defaultContextWindow)
	c.fillKnownModel(&c.Models.Strong)
	c.fillKnownModel(&c.Models.Fast)
	c.fillKnownModel(&c.Models.Compact)
	for i := range c.Models.Choices {
		c.fillKnownModel(&c.Models.Choices[i])
	}
}
