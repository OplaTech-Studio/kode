package browser

// Delivering a click, and telling the model what is known about one.

import (
	"context"
	"errors"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// pageNotResponding marks a result for a page whose address could not be
// checked because it did not answer.
const pageNotResponding = "page not responding"

func notResponding(toolName string, err error) *tools.CallOutput {
	return &tools.CallOutput{
		Content: toolName + " failed: the page does not answer, so its address could not be checked (" + ui.ClipOneLine(err.Error(), 180) + "). " +
			"A page waiting for a server to answer its next navigation does this too: try again in a moment; browser_close ends a page that stays stuck",
		Summary: pageNotResponding,
		IsError: true,
	}
}

// unansweredClick reports a click that was sent to a page which then stopped
// answering. It is no failure: a model told so would click again.
func unansweredClick(ref, note string) tools.CallOutput {
	return tools.CallOutput{
		Content: "The click was sent to [" + ref + "]" + note + ", but the page does not answer, so its address and title are unknown. " +
			"Do not click again before browser_snapshot shows what the click did; browser_close ends a page that stays stuck.",
		Summary: "clicked " + ref + " · " + pageNotResponding,
	}
}

// blockedResult is the result of a call whose page was refused.
func blockedResult(ctx context.Context, toolName, what string, blocked error) (tools.CallOutput, error) {
	if out, abortErr, ok := classifyBrowserPolicyError(toolName, blocked, ctx); ok {
		return out, abortErr
	}
	return tools.CallOutput{
		Content: what + ": " + ui.ClipOneLine(blocked.Error(), 220),
		Summary: "blocked",
		IsError: true,
	}, nil
}

// afterClick says that a refused navigation came of a click or Enter that was
// sent: the form behind it may have been submitted.
func afterClick(ref string, out tools.CallOutput) tools.CallOutput {
	if out.Content != "" {
		out.Content = "The click was sent to [" + ref + "], so check what it did before doing it again. " + out.Content
	}
	return out
}

// sendClick gives Chrome one click on backendID: mouse events where the element
// has a box, else its click(). sent is also true when the time ran out before
// Chrome acknowledged the click, which the page may have got by then.
func (m *Manager) sendClick(ctx context.Context, cdp *cdpClient, sid string, backendID int64, objID string) (sent bool, err error) {
	sent, err = m.dispatchMouseClick(ctx, cdp, sid, backendID)
	if sent || objID == "" || ctx.Err() != nil {
		return sent, err
	}
	err = cdp.Call(ctx, sid, "Runtime.callFunctionOn", map[string]any{
		"objectId":            objID,
		"functionDeclaration": `function() { if (typeof this.click === "function") { this.click(); } }`,
		"returnByValue":       true,
	}, nil)
	return err == nil || ctx.Err() != nil, err
}

func (m *Manager) dispatchMouseClick(ctx context.Context, cdp *cdpClient, sid string, backendID int64) (bool, error) {
	var boxResp struct {
		Model struct {
			Border []float64 `json:"border"`
		} `json:"model"`
	}
	if err := cdp.Call(ctx, sid, "DOM.getBoxModel", map[string]any{
		"backendNodeId": backendID,
	}, &boxResp); err != nil {
		return false, err
	}
	b := boxResp.Model.Border
	if len(b) < 8 {
		return false, errors.New("empty box model")
	}
	minX := slices.Min([]float64{b[0], b[2], b[4], b[6]})
	maxX := slices.Max([]float64{b[0], b[2], b[4], b[6]})
	minY := slices.Min([]float64{b[1], b[3], b[5], b[7]})
	maxY := slices.Max([]float64{b[1], b[3], b[5], b[7]})
	if maxX <= minX || maxY <= minY {
		return false, errors.New("zero-area element")
	}
	cx := (b[0] + b[2] + b[4] + b[6]) / 4.0
	cy := (b[1] + b[3] + b[5] + b[7]) / 4.0

	events := []map[string]any{
		{"type": "mouseMoved", "x": cx, "y": cy},
		{"type": "mousePressed", "x": cx, "y": cy, "button": "left", "clickCount": 1},
		{"type": "mouseReleased", "x": cx, "y": cy, "button": "left", "clickCount": 1},
	}
	for _, ev := range events {
		if err := cdp.Call(ctx, sid, "Input.dispatchMouseEvent", ev, nil); err != nil {
			// A busy click handler holds the acknowledgement of a button event.
			return ev["type"] != "mouseMoved" && ctx.Err() != nil, err
		}
	}
	return true, nil
}
