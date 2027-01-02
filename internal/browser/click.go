package browser

// Delivering a click, and telling the model what is known about one.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// pageNotResponding marks a result for a page whose address could not be
// checked because it did not answer.
const pageNotResponding = "page not responding"

// pageNotLoaded marks a result for a page that Chrome did not get.
const pageNotLoaded = "page not loaded"

func notResponding(toolName string, err error) *tools.CallOutput {
	return &tools.CallOutput{
		Content: toolName + " failed: the page does not answer, so its address could not be checked (" + ui.ClipOneLine(err.Error(), 180) + "). " +
			"A page waiting for a server to answer its next navigation does this too: try again in a moment; browser_close ends a page that stays stuck",
		Summary: pageNotResponding,
		IsError: true,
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

// sendClick gives Chrome one click on target: mouse events where the element
// has a box, else its click(). sent is also true when the time ran out before
// Chrome acknowledged the click, which the page may have got by then.
func (c *pageCall) sendClick(target elementTarget, objID string) (sent bool, err error) {
	sent, err = c.dispatchMouseClick(target)
	_, refused := errors.AsType[*takesNoClick](err)
	if sent || refused || objID == "" || c.work.Err() != nil {
		return sent, err
	}
	err = c.callOn(target, "Runtime.callFunctionOn", map[string]any{
		"objectId":            objID,
		"functionDeclaration": `function() { if (typeof this.click === "function") { this.click(); } }`,
		"returnByValue":       true,
	}, nil)
	return err == nil || c.work.Err() != nil, err
}

// scrollTo brings target into view. Frames around it in other processes scroll
// only after this returns; see pointAt.
func (c *pageCall) scrollTo(target elementTarget) {
	_ = c.callOn(target, "DOM.scrollIntoViewIfNeeded", map[string]any{"backendNodeId": target.backendNodeID}, nil)
}

// centerOf returns where the middle of an element is in the viewport.
func (c *pageCall) centerOf(target elementTarget) (x, y float64, err error) {
	holders, err := c.holders(target)
	if err != nil {
		return 0, 0, err
	}
	border, _, err := c.boxOf(target)
	if err != nil {
		return 0, 0, err
	}
	minX := slices.Min([]float64{border[0], border[2], border[4], border[6]})
	maxX := slices.Max([]float64{border[0], border[2], border[4], border[6]})
	minY := slices.Min([]float64{border[1], border[3], border[5], border[7]})
	maxY := slices.Max([]float64{border[1], border[3], border[5], border[7]})
	if maxX <= minX || maxY <= minY {
		return 0, 0, errors.New("zero-area element")
	}
	x, y = (border[0]+border[2]+border[4]+border[6])/4.0, (border[1]+border[3]+border[5]+border[7])/4.0
	// A process knows only its own viewport.
	// ponytail: a frame that the page scales or turns is not clicked where it
	// is; that takes the matrix of each holder.
	for _, holder := range holders {
		_, content, err := c.boxOf(holder)
		if err != nil {
			return 0, 0, err
		}
		x, y = x+content[0], y+content[1]
	}
	return x, y, nil
}

func (c *pageCall) boxOf(target elementTarget) (border, content []float64, err error) {
	var resp struct {
		Model struct {
			Border  []float64 `json:"border"`
			Content []float64 `json:"content"`
		} `json:"model"`
	}
	if err := c.callOn(target, "DOM.getBoxModel", map[string]any{"backendNodeId": target.backendNodeID}, &resp); err != nil {
		if strings.Contains(err.Error(), "box model") {
			err = errNoPlace
		}
		return nil, nil, err
	}
	if len(resp.Model.Border) < 8 || len(resp.Model.Content) < 8 {
		return nil, nil, errors.New("empty box model")
	}
	return resp.Model.Border, resp.Model.Content, nil
}

func (c *pageCall) dispatchMouseClick(target elementTarget) (bool, error) {
	x, y, err := c.pointAt(target)
	if err != nil {
		return false, err
	}
	for _, kind := range []string{"mousePressed", "mouseReleased"} {
		if err := c.call("Input.dispatchMouseEvent", map[string]any{"type": kind, "x": x, "y": y, "button": "left", "clickCount": 1}, nil); err != nil {
			// A busy click handler holds the acknowledgement of a button event.
			return c.work.Err() != nil, err
		}
	}
	return true, nil
}

// pointAt moves the pointer over target, where a click reaches it, and returns where that
// is. After a scroll it takes a moment until the pointer reaches an element in
// the process of a frame: the frames around it scroll one after another, and
// Chrome sends the pointer to what was there when it last drew.
func (c *pageCall) pointAt(target elementTarget) (x, y float64, err error) {
	dx, dy, err := c.aim(target)
	if err != nil {
		return 0, 0, err
	}
	for range 20 {
		if x, y, err = c.centerOf(target); err == nil {
			x, y = x+dx, y+dy
			err = c.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
		}
		if err != nil || target.session == c.tab.sessionID || c.isUnderPointer(target) {
			return x, y, err
		}
		select {
		case <-time.After(25 * time.Millisecond):
		case <-c.work.Done():
			return 0, 0, c.work.Err()
		}
	}
	return x, y, nil
}

// isUnderPointer also holds for an element that cannot tell.
func (c *pageCall) isUnderPointer(target elementTarget) bool {
	var over bool
	// Without a name, :hover is for links only in a page of the old kind.
	err := c.js(&target, `function() {
	const el = this.nodeType === 1 ? this : this.parentElement;
	return el.matches(CSS.escape(el.localName) + ":hover");
}`, "", &over)
	return over || err != nil
}
