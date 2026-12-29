package main

import (
	"fmt"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// contextStatus is the answer to /context.
func (r *repl) contextStatus() (string, error) {
	_, spec, err := r.app.LLMRouter.Main()
	if err != nil {
		return "", err
	}
	window := spec.ContextWindow
	if most := r.app.Config.Agent.MaxContextTokens; most > 0 {
		window = min(window, most)
	}
	return contextTable(r.session, window), nil
}

func contextTable(session *agent.Session, window int) string {
	parts, total := session.ContextUse()
	window = max(window, 1)
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "context: about %s of %s tokens (%d%%)", ui.FormatTokens(total), ui.FormatTokens(window), total*100/window)
	const free = "free"
	column := len(free) // as narrow as the names allow, for a narrow window
	for _, p := range parts {
		column = max(column, len(p.Name))
	}
	row := func(name string, tokens int) {
		share := fmt.Sprintf("%.0f%%", float64(tokens)*100/float64(window))
		if share == "0%" && tokens > 0 {
			share = "<1%"
		}
		_, _ = fmt.Fprintf(&b, "\n  %-*s  %6s  %4s", column, name, ui.FormatTokens(tokens), share)
	}
	for _, p := range parts {
		row(p.Name, p.Tokens)
	}
	row(free, max(0, window-total))
	_, _ = fmt.Fprintf(&b, "\nat %d%% kode summarizes the older part by itself; /compact does it now, /clear starts over", int(agent.CompactionThreshold*100))
	return b.String()
}
