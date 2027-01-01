package openai

import (
	"context"
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// Servers at home say more of their models at addresses of their own. What a model remembers is
// there what the server was told to give it, which can be much less than it could.

// gatherOllama asks for the models that were pulled, for those that run now, and for each of them
// what it can do. https://docs.ollama.com/api
func gatherOllama(ctx context.Context, c *Client) ([]entry, error) {
	base, err := url.Parse(c.endpoint.BaseURL)
	if err != nil {
		return nil, err
	}
	at := func(path string) string { return base.ResolveReference(&url.URL{Path: path}).String() }
	data, err := c.endpoint.ListModels(ctx, at("/api/tags"), c.header())
	if err != nil {
		return nil, err
	}
	pulled, err := parseList(data)
	if err != nil {
		return nil, err
	}
	running := map[string]any{}
	if data, err := c.endpoint.Get(ctx, "/api/ps", at("/api/ps"), c.header()); err == nil {
		now, _ := parseList(data)
		for _, m := range now {
			running[m.text("name")] = m["context_length"]
		}
	}
	for _, m := range pulled {
		name := m.text("name")
		m["id"], m["running"] = name, running[name]
		question, err := json.Marshal(map[string]string{"model": name})
		if err != nil {
			return nil, err
		}
		data, err := c.endpoint.Post(ctx, "/api/show", at("/api/show"), c.header(), string(question))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var shown map[string]any
		if err == nil && json.Unmarshal(data, &shown) == nil {
			m["show"] = shown
		}
	}
	return pulled, nil
}

func readOllama(m entry, info *llm.ModelInfo, asked asking) bool {
	if m["name"] == nil { // another server has this port
		return readCommon(m, info, asked)
	}
	can := m.words("show", "capabilities")
	if len(can) > 0 && !slices.Contains(can, "completion") {
		return false
	}
	setTools(info, slices.Contains(can, "tools"), len(can) > 0)
	info.Vision, info.VisionKnown = slices.Contains(can, "vision"), len(can) > 0
	setEfforts(info, m.words("show", "thinking", "values"))
	most := entry{"most": m.at("show", "model_info", m.text("show", "model_info", "general.architecture")+".context_length")}.tokens("most")
	given := entry{"given": numCtx(m.text("show", "parameters"))}.tokens("given")
	switch info.ContextWindow = m.tokens("running"); {
	case info.ContextWindow > 0:
	case given > 0:
		info.ContextWindow = given
	case m.text("remote_host") != "": // it runs in the cloud of Ollama, with all that it can have
		info.ContextWindow = most
	default:
		if info.ContextWindow = m.tokens("show.serving_context_length"); info.ContextWindow == 0 {
			info.MaxContext = most
		}
	}
	return true
}

// numCtx is the num_ctx of the settings of a model, which are lines of a name and a value.
func numCtx(parameters string) any {
	for line := range strings.Lines(parameters) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "num_ctx" {
			return f[1]
		}
	}
	return nil
}

// readLMStudio reads its own list, the newer one or the older one.
// https://lmstudio.ai/docs/developer/rest/list
func readLMStudio(m entry, info *llm.ModelInfo, asked asking) bool {
	kind := m.text("type")
	if kind == "" { // another server has this port
		return readCommon(m, info, asked)
	}
	if kind != "llm" && kind != "vlm" {
		return false
	}
	if info.Vision, info.VisionKnown = m.says("capabilities", "vision"); !info.VisionKnown {
		info.Vision, info.VisionKnown = kind == "vlm", true
	}
	if loaded := m.parts("loaded_instances"); len(loaded) > 0 {
		info.ContextWindow = loaded[0].tokens("config.context_length")
	}
	if info.ContextWindow == 0 {
		info.MaxContext = m.tokens("max_context_length")
	}
	return true
}
