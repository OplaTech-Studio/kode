package browser

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// Reading a page: snapshot, screenshot and console.

// Snapshot captures the live Accessibility tree with deterministic e1..eN refs.
func (m *Manager) Snapshot(ctx context.Context, ac tools.AgentContext) (tools.CallOutput, error) {
	return m.onPage(ctx, ac, "browser_snapshot", func(c *pageCall) (tools.CallOutput, error) {
		page, err := c.axTree(c.tab.sessionID, nil)
		if errors.Is(err, errCDPMessageTooLarge) {
			return refusal("browser_snapshot: the page has more elements than can be read at once; browser_screenshot shows the part that is on the screen", "page too large"), nil
		}
		if err != nil {
			return c.failed("browser_snapshot failed", "snapshot failed", err)
		}
		if len(page.nodes) > maxAXRenderedNodes {
			page.from = c.screenStart()
		}
		formatted, refs, count := formatAXSnapshot(c.url, c.title, page, c.frameReader())
		m.stateMu.Lock()
		if c.tab.refs == nil {
			c.tab.refs = make(map[string]map[string]elementTarget)
		}
		c.tab.refs[ac.Name] = refs
		m.stateMu.Unlock()
		return tools.CallOutput{Content: formatted, Summary: fmt.Sprintf("%d nodes · %d refs", count, len(refs))}, nil
	})
}

func (c *pageCall) axTree(session string, params map[string]any) (axTree, error) {
	var resp struct {
		Nodes []axNode `json:"nodes"`
	}
	err := c.cdp.Call(c.work, session, "Accessibility.getFullAXTree", params, &resp)
	return axTree{session: session, nodes: resp.Nodes}, err
}

// frameReader returns what reads the frame that an element holds. Most pages
// have none, so it looks for them only once it is asked.
func (c *pageCall) frameReader() func(elementTarget) (axTree, bool) {
	frames := sync.OnceValue(c.frames)
	return func(holder elementTarget) (axTree, bool) {
		at := slices.IndexFunc(frames(), func(f *pageFrame) bool {
			return f.owner.session == holder.session && f.owner.backendNodeID == holder.backendNodeID
		})
		if at < 0 {
			return axTree{}, false
		}
		f := frames()[at]
		var params map[string]any
		if !f.ownProcess() {
			params = map[string]any{"frameId": f.id}
		}
		tree, err := c.axTree(f.session, params)
		tree.url = f.url
		return tree, err == nil
	}
}

// Screenshot captures a PNG screenshot and stores it in the project's 0600/0700
// artifact.Store via ImportMedia, and in the file at path too unless that is "".
func (m *Manager) Screenshot(ctx context.Context, ac tools.AgentContext, path string) (tools.CallOutput, error) {
	var png []byte
	out, err := m.onPage(ctx, ac, "browser_screenshot", func(c *pageCall) (tools.CallOutput, error) {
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
		png, _ = base64.StdEncoding.DecodeString(shot.Data)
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
		out := tools.CallOutput{
			Content: fmt.Sprintf("Saved browser screenshot as media artifact %q (id: %s, %d bytes); the user sees it in /artifacts.",
				ui.ClipOneLine(meta.Name, 80), ui.ClipOneLine(meta.ID, 40), meta.Size),
			Summary: fmt.Sprintf("artifact %s · %d KB", ui.ClipOneLine(meta.ID, 24), (meta.Size+1023)/1024),
		}
		if len(png) <= llm.MaxImageBytes {
			out.Images = []llm.Image{{MediaType: "image/png", Data: png}}
		}
		return out, nil
	})
	if err != nil || out.IsError || path == "" {
		return out, err
	}
	// The page is free again: saving may ask the user.
	saved, err := m.opts.SavePicture(ctx, "browser_screenshot", path, png)
	if err != nil {
		return tools.CallOutput{}, err
	}
	saved.Content, saved.Images, saved.Summary = saved.Content+"\n"+out.Content, out.Images, cmp.Or(saved.Summary, out.Summary)
	return saved, nil
}

// Console returns the bounded ring buffer of console messages, JS exceptions,
// and failed network requests of the current page, a list of its requests when
// request is "list", or else the details of the request with that number, all
// wrapped in <untrusted_browser_console>.
func (m *Manager) Console(ctx context.Context, ac tools.AgentContext, request string) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, "browser_console"); out != nil {
		return *out, nil
	}

	var lines []string
	switch request {
	case "":
		m.stateMu.Lock()
		if t := m.bindTab(ac.Name); t != nil {
			lines = latestPages(t.console.snapshot())
		}
		m.stateMu.Unlock()
	case "list":
		lines = m.listRequests(ac.Name)
	default:
		return m.showRequest(ctx, ac, request)
	}
	return tools.CallOutput{
		Content: formatConsoleBlock(strings.Join(lines, "\n")),
		Summary: fmt.Sprintf("%d entries", len(lines)),
	}, nil
}
