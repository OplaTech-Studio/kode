package browser

// Which part of a long page a snapshot shows.

import (
	"fmt"
	"regexp"
	"slices"
)

// findScreenStart finds the text with which the screen begins: the first one behind what is scrolled
// out at the top, in the order of the document. Where the page itself stands still, that is so in
// the largest of its parts that is scrolled. What is pinned to the screen, as a menu, is passed
// over. At the top of the page there is none.
// ponytail: text in a shadow root is not looked at, so a page that is all in one is shown from
// its beginning; that takes a walk through the roots.
const findScreenStart = `(() => {
	let part = document.body, top = 0, gone = scrollY;
	if (!part) { return null; }
	if (!(gone > 0)) {
		const area = el => el.clientWidth * el.clientHeight;
		part = [...document.querySelectorAll("*")].filter(el => el.scrollTop > 0).sort((a, b) => area(b) - area(a))[0];
		if (!part) { return null; }
		[top, gone] = [part.getBoundingClientRect().top, part.scrollTop];
	}
	const known = new Map([[part, false], [null, false]]);
	const pinned = el => {
		if (!known.has(el)) { known.set(el, /fixed|sticky/.test(getComputedStyle(el).position) || pinned(el.parentElement)); }
		return known.get(el);
	};
	const texts = document.createTreeWalker(part, NodeFilter.SHOW_TEXT), range = document.createRange();
	let passed = false, last = null;
	for (let text; (text = texts.nextNode());) {
		if (!text.data.trim()) { continue; }
		range.selectNode(text);
		const box = range.getBoundingClientRect();
		if (!box.height || pinned(text.parentElement)) { continue; }
		last = text;
		if (box.bottom > top) {
			if (passed) { return text; }
		} else if (box.bottom - top + gone > 0) { passed = true; }
	}
	return passed ? last : null;
})()`

// screenStart returns the node of that text, or 0.
func (c *pageCall) screenStart() int64 {
	var found struct {
		Result struct {
			ObjectID string `json:"objectId"`
		} `json:"result"`
	}
	if c.call("Runtime.evaluate", map[string]any{"expression": findScreenStart}, &found) != nil || found.Result.ObjectID == "" {
		return 0
	}
	var described struct {
		Node struct {
			BackendNodeID int64 `json:"backendNodeId"`
		} `json:"node"`
	}
	_ = c.call("DOM.describeNode", map[string]any{"objectId": found.Result.ObjectID}, &described)
	return described.Node.BackendNodeID
}

var lineRef = regexp.MustCompile(`^ *\[(e\d+)\] `)

// onScreen cuts a long page to a part that begins where the screen does and says how to get to
// the rest. Without that only the beginning of it could ever be read or clicked.
func (d *axDocument) onScreen() {
	total := len(d.lines)
	if total <= maxAXRenderedNodes {
		return
	}
	first := min(d.at, total-maxInlineNodes)
	last := first + maxInlineNodes
	shown := slices.Clone(d.lines[first:last])
	moved := -first
	if first > 0 {
		shown = slices.Insert(shown, 0, fmt.Sprintf("... [%d elements further up are not shown; browser_act scroll top, then browser_snapshot, shows the beginning]", first))
		moved++
	}
	if last < total {
		next := "scroll down"
		for _, line := range slices.Backward(shown) {
			if ref := lineRef.FindStringSubmatch(line); ref != nil {
				next = "hover over " + ref[1]
				break
			}
		}
		shown = append(shown, fmt.Sprintf("... [%d elements further down are not shown; browser_act %s, then browser_snapshot, shows what follows]", total-last, next))
	}
	d.lines = shown
	d.frames = slices.DeleteFunc(d.frames, func(f *axFrame) bool { return f.line < first || f.line >= last })
	for _, f := range d.frames {
		f.line += moved
	}
}
