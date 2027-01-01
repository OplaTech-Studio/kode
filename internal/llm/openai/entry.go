package openai

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// entry is one model of a provider's list as it came, or a part of it.
type entry map[string]any

// at is what stands at path, nil where nothing does.
func (e entry) at(path ...string) any {
	var v any = map[string]any(e)
	for _, key := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[key]
	}
	return v
}

func (e entry) part(path ...string) entry {
	m, _ := e.at(path...).(map[string]any)
	return m
}

func (e entry) parts(path ...string) []entry {
	list, _ := e.at(path...).([]any)
	out := make([]entry, 0, len(list))
	for _, v := range list {
		if m, ok := v.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (e entry) text(path ...string) string {
	s, _ := e.at(path...).(string)
	return s
}

func (e entry) words(path ...string) []string {
	list, _ := e.at(path...).([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// says reports what a yes or no at path is, and whether there is one.
func (e entry) says(path ...string) (yes, said bool) {
	yes, said = e.at(path...).(bool)
	return yes, said
}

// number reads a number or a numeric string; NaN and infinities are not numbers.
func (e entry) number(path ...string) (float64, bool) {
	v, ok := e.at(path...).(float64)
	if s, isText := e.at(path...).(string); isText {
		parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		v, ok = parsed, err == nil
	}
	return v, ok && !math.IsNaN(v) && !math.IsInf(v, 0)
}

// tokens is the first sane count of tokens among the fields of these names.
func (e entry) tokens(names ...string) int {
	for _, name := range names {
		if v, ok := e.number(strings.Split(name, ".")...); ok && v >= minContextWindow && v <= maxContextWindow {
			return int(v)
		}
	}
	return 0
}

// unit is how many of what a price is given for go into 1M tokens.
type unit float64

const (
	perToken    unit = 1_000_000
	perThousand unit = 1_000
	perMillion  unit = 1
	// perTenThousandth is that of Novita, which counts a dollar in 10,000 parts.
	perTenThousandth unit = 1.0 / 10_000
)

// names are the fields of the rates in a list of prices. A point leads into a part.
type names struct{ in, out, cached, written string }

// price reads the rates of e. It is nil where one for the input or the output is missing, or one
// that no model can have: a wrong price is worse than none.
func (e entry) price(u unit, n names) *config.ModelPricing {
	in, okIn := e.rate(u, n.in)
	out, okOut := e.rate(u, n.out)
	if !okIn || !okOut {
		return nil
	}
	p := &config.ModelPricing{InputPer1M: in, OutputPer1M: out}
	if cached, ok := e.rate(u, n.cached); ok && cached <= in {
		p.CachedPer1M = cached
	}
	p.CacheWritePer1M, _ = e.rate(u, n.written)
	return p
}

// rate is the dollars for 1M tokens in the field called name.
func (e entry) rate(u unit, name string) (float64, bool) {
	if name == "" {
		return 0, false
	}
	v, ok := e.number(strings.Split(name, ".")...)
	v = math.Round(v*float64(u)*1e6) / 1e6
	if !ok || v < 0 || v > maxPricePer1M {
		return 0, false
	}
	return v, true
}

// setPrice notes p, if it is known. A model for nothing has no price that /cost could count with,
// and is called free.
func setPrice(info *llm.ModelInfo, p *config.ModelPricing) {
	switch {
	case p == nil:
	case p.InputPer1M == 0 && p.OutputPer1M == 0:
		info.Tags = append(info.Tags, "free")
	default:
		info.Pricing, info.HasPricing = *p, true
	}
}

// setVision notes whether a model reads images, from the kinds of input it takes.
func setVision(info *llm.ModelInfo, inputs []string) {
	if len(inputs) > 0 {
		info.VisionKnown = true
		info.Vision = slices.ContainsFunc(inputs, func(s string) bool { return s == "image" || strings.HasPrefix(s, "image/") })
	}
}

// setEfforts notes the reasoning levels that kode can send, in their order.
func setEfforts(info *llm.ModelInfo, levels []string) {
	if len(levels) == 0 {
		return
	}
	info.Efforts = slices.DeleteFunc(slices.Clone(config.ReasoningEfforts), func(e string) bool { return !slices.Contains(levels, e) })
}

// noTools is why kode, which works by tools, has no use for a model.
const noTools = "no tools"

// setTools notes a model that says that it no tools.
func setTools(info *llm.ModelInfo, takes, said bool) {
	if said && !takes {
		info.Unfit = noTools
	}
}
