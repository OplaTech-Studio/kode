package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Reading a page: snapshot, screenshot and console.

// Snapshot captures the live Accessibility tree with deterministic e1..eN refs.
func (m *Manager) Snapshot(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	return m.onPage(ctx, ac, "browser_snapshot", func(c *pageCall) (tools.CallOutput, error) {
		var tree struct {
			Nodes []axNode `json:"nodes"`
		}
		if err := c.call("Accessibility.getFullAXTree", nil, &tree); err != nil {
			return c.failed("browser_snapshot failed", "snapshot failed", err)
		}
		formatted, refs, count := formatAXSnapshot(c.url, c.title, tree.Nodes)
		m.stateMu.Lock()
		c.tab.refs = refs
		m.stateMu.Unlock()
		return tools.CallOutput{Content: formatted, Summary: fmt.Sprintf("%d nodes · %d refs", count, len(refs))}, nil
	})
}

// Screenshot captures a PNG screenshot and stores it strictly in the project's
// 0600/0700 artifact.Store via ImportMedia.
func (m *Manager) Screenshot(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	return m.onPage(ctx, ac, "browser_screenshot", func(c *pageCall) (tools.CallOutput, error) {
		if m.opts.Artifacts == nil {
			return refusal("browser_screenshot: artifact store is not configured", "no artifact store"), nil
		}
		var shot struct {
			Data string `json:"data"`
		}
		if err := c.call("Page.captureScreenshot", map[string]any{"format": "png"}, &shot); err != nil {
			return c.failed("browser_screenshot failed", "screenshot failed", err)
		}
		if len(shot.Data) > maxScreenshotB64Bytes {
			return refusal("browser_screenshot failed: screenshot exceeds size limit", "too large"), nil
		}
		png, _ := base64.StdEncoding.DecodeString(shot.Data)
		if !bytes.HasPrefix(png, pngMagic) {
			return refusal("browser_screenshot failed: invalid PNG data from browser", "invalid png"), nil
		}
		meta, err := m.opts.Artifacts.ImportMedia("browser-screenshot.png", bytes.NewReader(png))
		if err != nil {
			return c.failed("browser_screenshot: save media artifact", "save failed", err)
		}
		mediaPath, err := m.opts.Artifacts.MediaPath(meta.ID)
		if err != nil {
			return c.failed("browser_screenshot: resolve media artifact", "save failed", err)
		}
		_ = os.Chmod(filepath.Dir(mediaPath), 0o700)
		_ = os.Chmod(mediaPath, 0o600)
		return tools.CallOutput{
			Content: fmt.Sprintf("Saved browser screenshot as media artifact %q (id: %s, %d bytes); inspect via /artifacts.",
				ui.ClipOneLine(meta.Name, 80), ui.ClipOneLine(meta.ID, 40), meta.Size),
			Summary: fmt.Sprintf("artifact %s · %d KB", ui.ClipOneLine(meta.ID, 24), (meta.Size+1023)/1024),
		}, nil
	})
}

// Console returns the bounded ring buffer of console messages, JS exceptions,
// and failed network requests of the current page wrapped in <untrusted_browser_console>.
func (m *Manager) Console(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_console"); out != nil {
		return *out, nil
	}

	var lines []string
	if t := m.lockTab(""); t != nil {
		lines = t.console.snapshot()
		m.stateMu.Unlock()
	}

	return tools.CallOutput{
		Content: formatConsoleBlock(lines),
		Summary: fmt.Sprintf("%d entries", len(lines)),
	}, nil
}
