package openai

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

// The samples in testdata/lists are entries of the public lists of the providers as they were on
// 2027-01-01, with long descriptions and the details of single hosts cut. Those of xAI, Groq,
// Mistral, DeepSeek and LM Studio are from their documentation.
func TestEachProviderIsReadInItsOwnWay(t *testing.T) {
	t.Parallel()
	day := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		file, baseURL, protocol string
		now                     time.Time
		want                    string
	}{
		{"openrouter", "https://openrouter.ai/api/v1", "", day, `
deepseek/deepseek-v4.1-flash-1214 | context 1048576 | answer 393216 | $0.15/0.6 cache 0.003/0 at [[1 4] [6 10]] $0.3/1.2 cache 0.006/0 | images true | levels none low high max
google/gemini-3.7-flash | context 1048576 | answer 65536 | $1.5/7.5 cache 0.15/0.083333 | images true | levels low medium high | until 2027-01-28
google/lyria-4 | context 1048576 | answer 65536 | no price | images false | unfit: no tools
openai/gpt-6.3-astra | context 1050000 | answer 128000 | $8/40 cache 0.4/10 above 271999 $16/60 cache 0.8/20 | images true | levels low medium high xhigh max
openrouter/auto | context 2000000 | answer 65536 | no price | images true
prime-intellect/intellect-4:free | context 1048576 | answer 131072 | no price | images false | levels low high max | tags free`},
		{"nanogpt", "https://api.nano-gpt.com/api/v1", "", day, `
TEE/kimi-k3 | context 1048576 | answer 65535 | $1.85/9.5 cache 0.185/0 | images true | levels low high max | unfit: paused
deepseek/deepseek-v4.1-flash-1214 | context 1048576 | answer 393216 | $0.1425/0.57 cache 0.003/0 at [[1 4] [6 10]] $0.285/1.14 cache 0.006/0 | images true | levels none low high max | tags in your plan
doubao-seed-2-0-code-preview-260215 | context 128000 | answer 32000 | $0.782/3.893 cache 0.391/0 above 127999 $1/6 cache 0.5/0 | images false | unfit: no tools
fastgpt | context 0 | answer 32768 | no price | images false | unfit: no tools
ibm-granite/granite-4.2-8b | context 131072 | $0.06/0.15 cache 0.015/0 | images false | levels none low high | tags in your plan
tencent/hy4 | context 1048576 | answer 65536 | $0.417/1.2505 cache 0.021/0 | images true | levels none low high | tags in your plan, input counts twice`},
		{"vercel", "https://ai-gateway.vercel.sh/v1", "", day, `
alibaba/qwen-3-32b | context 128000 | answer 8192 | no price | images false | levels none low medium high
alibaba/qwen3.5-plus | context 1000000 | answer 64000 | $0.4/2.4 cache 0.04/0.5 above 256000 $0.5/3 cache 0.05/0.625 | images true | levels none minimal low medium high xhigh max | tags zero retention
google/gemini-3.7-flash | context 1000000 | answer 65535 | $1.5/7.5 cache 0.15/0 | images true | levels low medium high | until 2027-01-28 | tags zero retention`},
		{"zen", "https://opencode.ai/zen/v1", "", day, `
big-pickle | context 200000 | answer 32000 | no price | images false | tags free
deepseek-v4.1-flash | context 1000000 | answer 384000 | $0.12/0.48 cache 0.0024/0 | images true | levels low high max
gemini-3.8-flash | context 1048576 | answer 65536 | $1.5/7.5 cache 0.15/0 | images true | levels low medium high | unfit: another protocol
gpt-5.4 | context 1050000 | answer 128000 | $2.5/15 cache 0.25/0 above 272000 $5/22.5 cache 0.5/0 | images true | levels none low medium high xhigh | unfit: another protocol`},
		{"zen", "https://opencode.ai/zen/v1", "responses", day.AddDate(0, 0, -1), `
big-pickle | context 200000 | answer 32000 | no price | images false | tags free | unfit: another protocol
deepseek-v4.1-flash | context 1000000 | answer 384000 | $0.12/0.48 cache 0.0024/0 | images true | levels low high max | unfit: another protocol
gemini-3.8-flash | context 1048576 | answer 65536 | $0.75/3.75 cache 0.075/0 | images true | levels low medium high | unfit: another protocol
gpt-5.4 | context 1050000 | answer 128000 | $2.5/15 cache 0.25/0 above 272000 $5/22.5 cache 0.5/0 | images true | levels none low medium high xhigh`},
		{"chutes", "https://llm.chutes.ai/v1", "", day, `
deepseek-ai/DeepSeek-V4.1-Flash-1214-TEE | context 1048576 | answer 393216 | $0.65/3.35 cache 0.0065/0 | images true | tags confidential`},
		{"huggingface", "https://router.huggingface.co/v1", "", day, `
Qwen/Qwen4-35B-A3B | context 262144 | answer 32768 | no price | images true | levels none low high xhigh
meta-llama/Llama-3.1-8B-Instruct | context 131072 | answer 117964 | no price | images false
mistralai/NemoChonk-Nano-95B-A7B-Preview | context 1048576 | answer 262144 | $0.105/0.3 cache 0.0125/0 | images true | levels low high max`},
		{"cerebras", "https://api.cerebras.ai/v1", "", day, `
gpt-oss-120b | context 131072 | answer 40960 | $0.35/0.75 | images false
inkling-2-small | context 262144 | answer 40960 | $0.19/1.5 | images true | tags preview`},
		{"deepinfra", "https://api.deepinfra.com/v1/openai", "", day, `
deepseek-ai/DeepSeek-V3.1 | context 163840 | $0.25/0.95 cache 0.13/0 | images false | levels minimal low medium high`},
		{"novita", "https://api.novita.ai/openai/v1", "", day, `
qwen/qwen3-vl-plus | context 262000 | answer 32000 | $0.144/1.434 cache 0.014/0.18 above 32000 $0.216/2.151 cache 0.022/0.27 above 128000 $0.431/4.301 cache 0.043/0.539 | images true
qwen/qwen4-max | context 1000000 | answer 131072 | $1.413/4.24 cache 0.071/1.767 | images true`},
		{"nvidia", "https://integrate.api.nvidia.com/v1", "", day, `
google/gemma-3-12b-it | context 0 | no price
moonshotai/kimi-k3.1-pro | context 1048576 | no price | images true`},
		{"xai", "https://api.x.ai/v1", "", day, `
grok-420-reasoning | context 256000 | $2/8 cache 0.2/0 above 127999 $4/16 cache 0.2/0 | levels low medium high xhigh
latest | context 131072 | $1.25/2.5 cache 0.2/0 | images true`},
		{"groq", "https://api.groq.com/openai/v1", "", day, `
gemma2-9b-it | context 8192 | no price
llama-3.1-8b-instant | context 131072 | no price
whisper-large-v3-turbo | context 0 | no price`},
		{"mistral", "https://api.mistral.ai/v1", "", day, `
<model_id> | context 32768 | no price | images false | unfit: no tools`},
		{"deepseek", "https://api.deepseek.com", "", day, `
deepseek-flash | context 1048576 | answer 393216 | no price | images true | levels low high max
deepseek-v4-pro | context 1048576 | answer 393216 | no price | images false | levels low high max`},
		{"lmstudio", "http://localhost:1234/v1", "", day, `
deepseek-r1 | context 0 | of 131072 | no price | images false
google/gemma-4-26b-a4b | context 4096 | no price | images true`},
	} {
		t.Run(tc.file+" "+tc.protocol, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(filepath.Join("testdata", "lists", tc.file+".json"))
			if err != nil {
				t.Fatal(err)
			}
			protocol := tc.protocol
			if protocol == "" {
				protocol = "chat-completions"
			}
			models := read(t, tc.baseURL, string(data), asking{protocol: protocol, now: tc.now})
			var got strings.Builder
			for _, m := range models {
				got.WriteString("\n" + told(m))
			}
			if got.String() != strings.TrimRight(tc.want, "\n\t") {
				t.Errorf("it reads%s\nwant%s", got.String(), tc.want)
			}
		})
	}
}

// told is all that is known of a model, in a line.
func told(m llm.ModelInfo) string {
	parts := []string{m.ID, fmt.Sprintf("context %d", m.ContextWindow)}
	add := func(name, value string) {
		if value != "" {
			parts = append(parts, strings.TrimSpace(name+" "+value))
		}
	}
	if m.MaxContext > 0 {
		add("of", fmt.Sprint(m.MaxContext))
	}
	if m.MaxOutput > 0 {
		add("answer", fmt.Sprint(m.MaxOutput))
	}
	if m.HasPricing {
		add("", rates(m.Pricing))
	} else {
		add("", "no price")
	}
	if m.VisionKnown {
		add("images", fmt.Sprint(m.Vision))
	}
	add("levels", strings.Join(m.Efforts, " "))
	add("until", m.Ends)
	add("tags", strings.Join(m.Tags, ", "))
	add("unfit:", m.Unfit)
	return strings.Join(parts, " | ")
}

func rates(p config.ModelPricing) string {
	out := fmt.Sprintf("$%g/%g", p.InputPer1M, p.OutputPer1M)
	if p.CachedPer1M+p.CacheWritePer1M > 0 {
		out += fmt.Sprintf(" cache %g/%g", p.CachedPer1M, p.CacheWritePer1M)
	}
	if p.LongPrompt != nil {
		out += fmt.Sprintf(" above %d %s", p.LongPrompt.AboveTokens, rates(p.LongPrompt.ModelPricing))
	}
	if p.Peak != nil {
		out += fmt.Sprintf(" at %v %s", p.Peak.Hours, rates(p.Peak.ModelPricing))
	}
	return out
}

// read is what the provider at baseURL would be understood to say with list.
func read(t *testing.T, baseURL, list string, asked asking) []llm.ModelInfo {
	t.Helper()
	entries, err := parseList([]byte(list))
	if err != nil {
		t.Fatal(err)
	}
	return catalogOf(baseURL).models(entries, asked)
}

// priceOf is the price of the one model in list, "" when it is unknown.
func priceOf(t *testing.T, baseURL, list string) string {
	t.Helper()
	models := read(t, baseURL, list, asking{})
	if len(models) != 1 {
		t.Fatalf("%s gives %+v", list, models)
	}
	if !models[0].HasPricing {
		return ""
	}
	return rates(models[0].Pricing)
}

func TestWhereTheListOfAProviderIs(t *testing.T) {
	t.Parallel()
	for baseURL, want := range map[string]string{
		"https://openrouter.ai/api/v1":           "https://openrouter.ai/api/v1/models",
		"https://api.nano-gpt.com/api/v1":        "https://api.nano-gpt.com/api/v1/models?detailed=true",
		"https://api.cerebras.ai/v1":             "https://api.cerebras.ai/public/v1/models",
		"https://opencode.ai/zen/v1":             "https://opencode.ai/zen/v1/models",
		"https://api.cerebras.ai.example.com/v1": "https://api.cerebras.ai.example.com/v1/models",
		"https://notcerebras.ai/v1":              "https://notcerebras.ai/v1/models",
		"http://localhost:8080/v1":               "http://localhost:8080/v1/models",
		"http://192.0.2.7:1234/v1":               "http://192.0.2.7:1234/api/v1/models",
	} {
		if got := catalogOf(baseURL).addresses(baseURL)[0]; got != want {
			t.Errorf("%s is asked at %s, want %s", baseURL, got, want)
		}
	}
}

// A provider that kode does not know does not say for how many tokens its prices are. Where that
// cannot be told from the numbers the price is unknown, and so is any that no model can have.
func TestAPriceIsNeverGuessed(t *testing.T) {
	t.Parallel()
	for pricing, want := range map[string]string{
		`{"prompt": "0.0000004", "completion": "0.00000175", "input_cache_read": "0.00000011"}`: "$0.4/1.75 cache 0.11/0",
		`{"input": 3, "output": 15, "cached_input": 0.3}`:                                       "$3/15 cache 0.3/0",
		`{"input": 0.02, "output": 0.04, "cache_read": 0.0005}`:                                 "$0.02/0.04 cache 0.0005/0",
		`{"input": 0.003, "output": 0.015}`:                                                     "", // for a thousand, or cheap
		`{"input": 0.0005, "output": 0.0015}`:                                                   "",
		`{"input": 0.0005, "output": 15}`:                                                       "",
		`{"prompt": "-1", "completion": "-1"}`:                                                  "",
		`{"prompt": "3"}`:                                                                       "",
		`{"prompt": "NaN", "completion": "1"}`:                                                  "",
		`{"prompt": 900000, "completion": 1}`:                                                   "",
		`{"prompt": {"usd": 3}, "completion": [15]}`:                                            "",
		`"free"`: "",
		`{"input": 1, "output": 2, "cached_input": 5}`: "$1/2", // a cache costs no more
	} {
		if got := priceOf(t, "https://models.example.com/v1", `{"data": [{"id": "m", "pricing": `+pricing+`}]}`); got != want {
			t.Errorf("%s is read as %q, want %q", pricing, got, want)
		}
	}
}

// A price by the hour that kode cannot count with is unknown, and never that of the hour in which
// the list was read.
func TestAPriceByTheHour(t *testing.T) {
	t.Parallel()
	const usual = `"prompt": "0.000001", "completion": "0.000002"`
	dear := func(when string) string { return `{` + when + `, "prompt": "0.000002", "completion": "0.000004"}` }
	for name, tc := range map[string]struct{ overrides, want string }{
		"hours of work":        {dear(`"utc_days": ["monday","tuesday","wednesday","thursday","friday"], "utc_start": 900, "utc_end": 1700`), "$1/2 at [[9 17]] $2/4"},
		"each day":             {dear(`"utc_start": 900, "utc_end": 1700`), ""},
		"the weekend":          {dear(`"utc_days": ["saturday","sunday"]`), "$2/4 at [[0 24]] $1/2"},
		"half hours":           {dear(`"utc_days": ["monday","tuesday","wednesday","thursday","friday"], "utc_start": 930, "utc_end": 1700`), ""},
		"one day alone":        {dear(`"utc_days": ["monday"]`), ""},
		"a day of no calendar": {dear(`"utc_days": ["funday"]`), ""},
		"over midnight":        {dear(`"utc_start": 2200, "utc_end": 200`), ""},
		"and by the length":    {dear(`"min_prompt_tokens": 200000`) + "," + dear(`"utc_start": 900, "utc_end": 1700`), ""},
		"by the length alone":  {dear(`"min_prompt_tokens": 200000`), "$1/2 above 199999 $2/4"},
	} {
		list := `{"data": [{"id": "m", "architecture": {"output_modalities": ["text"]}, "supported_parameters": ["tools"], "pricing": {` + usual + `, "overrides": [` + tc.overrides + `]}}]}`
		if got := priceOf(t, "https://openrouter.ai/api/v1", list); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
