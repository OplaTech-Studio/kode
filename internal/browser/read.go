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
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_snapshot"); out != nil {
		return *out, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cdp, t, ok := m.activeTab()
	if !ok {
		return tools.CallOutput{
			Content: "browser_snapshot: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}
	sid := t.sessionID

	callCtx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()

	title, curURL, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, t, "browser_snapshot")
	if verifyOut != nil {
		return *verifyOut, ctx.Err()
	}

	var axResp struct {
		Nodes []axNode `json:"nodes"`
	}
	if err := cdp.Call(callCtx, sid, "Accessibility.getFullAXTree", nil, &axResp); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		return tools.CallOutput{
			Content: "browser_snapshot failed: " + ui.ClipOneLine(err.Error(), 220),
			Summary: "snapshot failed",
			IsError: true,
		}, nil
	}

	formatted, refs, count := formatAXSnapshot(curURL, title, axResp.Nodes)
	m.stateMu.Lock()
	t.refs = refs
	m.stateMu.Unlock()

	return tools.CallOutput{
		Content: formatted,
		Summary: fmt.Sprintf("%d nodes · %d refs", count, len(refs)),
	}, nil
}

// Screenshot captures a PNG screenshot and stores it strictly in the project's
// 0600/0700 artifact.Store via ImportMedia.
func (m *Manager) Screenshot(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_screenshot"); out != nil {
		return *out, nil
	}
	if m.opts.Artifacts == nil {
		return tools.CallOutput{
			Content: "browser_screenshot: artifact store is not configured",
			Summary: "no artifact store",
			IsError: true,
		}, nil
	}

	m.opMu.Lock()
	defer m.opMu.Unlock()

	cdp, t, ok := m.activeTab()
	if !ok {
		return tools.CallOutput{
			Content: "browser_screenshot: browser is not open; call browser_open first",
			Summary: "not open",
			IsError: true,
		}, nil
	}
	sid := t.sessionID

	callCtx, cancel := context.WithTimeout(ctx, m.opts.CallTimeout)
	defer cancel()

	if _, _, verifyOut := m.verifyCommittedPage(callCtx, ac, cdp, t, "browser_screenshot"); verifyOut != nil {
		return *verifyOut, ctx.Err()
	}

	var shotResp struct {
		Data string `json:"data"`
	}
	if err := cdp.Call(callCtx, sid, "Page.captureScreenshot", map[string]any{
		"format": "png",
	}, &shotResp); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return tools.CallOutput{}, ctxErr
		}
		return tools.CallOutput{
			Content: "browser_screenshot failed: " + ui.ClipOneLine(err.Error(), 220),
			Summary: "screenshot failed",
			IsError: true,
		}, nil
	}
	if shotResp.Data == "" {
		return tools.CallOutput{
			Content: "browser_screenshot failed: empty screenshot payload",
			Summary: "empty screenshot",
			IsError: true,
		}, nil
	}
	if len(shotResp.Data) > maxScreenshotB64Bytes {
		return tools.CallOutput{
			Content: "browser_screenshot failed: screenshot exceeds size limit",
			Summary: "too large",
			IsError: true,
		}, nil
	}

	pngBytes, err := base64.StdEncoding.DecodeString(shotResp.Data)
	if err != nil || !bytes.HasPrefix(pngBytes, pngMagic) {
		return tools.CallOutput{
			Content: "browser_screenshot failed: invalid PNG data from browser",
			Summary: "invalid png",
			IsError: true,
		}, nil
	}

	meta, err := m.opts.Artifacts.ImportMedia("browser-screenshot.png", bytes.NewReader(pngBytes))
	if err != nil {
		return tools.CallOutput{
			Content: "browser_screenshot: save media artifact: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "save failed",
			IsError: true,
		}, nil
	}

	mediaPath, err := m.opts.Artifacts.MediaPath(meta.ID)
	if err != nil {
		return tools.CallOutput{
			Content: "browser_screenshot: resolve media artifact: " + ui.ClipOneLine(err.Error(), 200),
			Summary: "save failed",
			IsError: true,
		}, nil
	}
	_ = os.Chmod(filepath.Dir(mediaPath), 0o700)
	_ = os.Chmod(mediaPath, 0o600)

	return tools.CallOutput{
		Content: fmt.Sprintf("Saved browser screenshot as media artifact %q (id: %s, %d bytes); inspect via /artifacts.",
			ui.ClipOneLine(meta.Name, 80), ui.ClipOneLine(meta.ID, 40), meta.Size),
		Summary: fmt.Sprintf("artifact %s · %d KB", ui.ClipOneLine(meta.ID, 24), (meta.Size+1023)/1024),
	}, nil
}

// Console returns the bounded ring buffer of console messages, JS exceptions,
// and failed network requests wrapped in <untrusted_browser_console>.
func (m *Manager) Console(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_console"); out != nil {
		return *out, nil
	}

	m.stateMu.Lock()
	lines := m.console.snapshot()
	m.stateMu.Unlock()

	return tools.CallOutput{
		Content: formatConsoleBlock(lines),
		Summary: fmt.Sprintf("%d entries", len(lines)),
	}, nil
}
