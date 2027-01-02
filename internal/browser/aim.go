package browser

// Whether a click reaches the element that it is meant for.

import (
	"errors"
	"fmt"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// takesNoClick is why no click was given to an element. over is what lies over it, in the words
// of the page.
type takesNoClick struct{ why, over string }

func (e *takesNoClick) Error() string { return e.why }

const liesUnder = "something else lies over the element"

var (
	whyNoClick = map[string]string{
		"covered":  liesUnder,
		"disabled": "the element is disabled",
		"off":      "the element takes no clicks (pointer-events: none)",
		"option":   "the element is an option of a closed list; browser_act select, with the ref of the list and the text of the option, picks it",
	}
	errOffScreen = errors.New("the element is outside of what can be scrolled to")
)

// describeOver formats an obstructing element for error reporting.
const describeOver = `
	over = (over.closest && over.closest("a[href], button, dialog, [role]")) || over;
	const name = ((over.getAttribute && over.getAttribute("aria-label")) || over.innerText || "").trim().replace(/\s+/g, " ").slice(0, 80);
	return {why: "covered", over: over.localName + " " + JSON.stringify(name)};
`

// findSpot looks for a place where a click reaches an element, from its middle: a link that goes
// over two lines has its middle between them, where the text around it is. A label passes a click
// on to its field. What is pinned to the screen covers what was scrolled only just into it, so the
// element is brought to the middle before it counts as covered.
const findSpot = `function() {
	const self = this && this.nodeType === 1 ? this : this && this.parentElement;
	if (!self || typeof self.closest !== "function" || typeof self.getRootNode !== "function") { return {}; }
	const list = self.closest("select"), control = self.closest("a[href], button, input, select, textarea, summary"), want = control || self;
	if (list && self !== list && !list.multiple && list.size < 2) { return {why: "option"}; }
	if (want.matches && want.matches(":disabled")) { return {why: "disabled"}; }
	let from = this;
	if (this.nodeType !== 1) {
		if (!self.ownerDocument || typeof self.ownerDocument.createRange !== "function") { return {}; }
		const range = self.ownerDocument.createRange();
		range.selectNode(this);
		from = range;
	}
	if (typeof from.getBoundingClientRect !== "function" || typeof from.getClientRects !== "function") { return {}; }
	const firstRoot = self.getRootNode();
	if (!firstRoot || typeof firstRoot.elementFromPoint !== "function") { return {}; }
	const hitAt = (x, y) => {
		let node = want, root = firstRoot;
		while (root && typeof root.elementFromPoint === "function") {
			const hit = root.elementFromPoint(x, y);
			if (!hit) { return null; }
			const label = node === want && hit.closest && hit.closest("label");
			if (hit !== node && !node.contains(hit) && !(label && label.control === want)) { return hit; }
			if (!root.host) { return want; }
			node = root.host;
			root = node.getRootNode();
		}
		return want;
	};
	let over = null;
	for (const centered of [false, true]) {
		if (centered) { self.scrollIntoView({block: "center", inline: "center", behavior: "instant"}); }
		const whole = from.getBoundingClientRect();
		over = null;
		for (const box of [...from.getClientRects()].filter(b => b.width > 1 && b.height > 1).slice(0, 20)) {
			for (const part of [0.5, 0.2, 0.8]) {
				const x = box.left + box.width * part, y = box.top + box.height / 2, hit = hitAt(x, y);
				if (hit === want) {
					return {dx: x - whole.left - whole.width / 2, dy: y - whole.top - whole.height / 2};
				}
				over = over || hit;
			}
		}
		if (over && over.contains(want)) { return control ? {why: "off"} : {}; } // what holds a plain element takes its click
	}
	if (!over) { return {why: "off screen"}; }` + describeOver + `
}`

// findFrameCover checks whether the point (dx, dy) from an iframe holder's
// border-box top-left reaches that iframe in its enclosing document (and any
// outer shadow roots). If a fixed header covers it near the edge, it scrolls
// the enclosing window to bring the point toward the middle before refusing.
const findFrameCover = `function(raw) {
	const [dx, dy] = JSON.parse(raw);
	if (!this || typeof this.getBoundingClientRect !== "function" || typeof this.getRootNode !== "function") { return {}; }
	const check = () => {
		const rect = this.getBoundingClientRect(), x = rect.left + dx, y = rect.top + dy;
		let node = this, root = node.getRootNode();
		while (root && typeof root.elementFromPoint === "function") {
			const hit = root.elementFromPoint(x, y);
			if (!hit) { return {why: "off screen"}; }
			if (hit !== node && !node.contains(hit)) {
				if (getComputedStyle(node).pointerEvents === "none") { return {why: "off"}; }
				return {why: "covered", over: hit};
			}
			if (!root.host) { return {}; }
			node = root.host;
			root = node.getRootNode();
		}
		return {};
	};
	let res = check();
	if (res.why === "covered" || res.why === "off screen") {
		const rect = this.getBoundingClientRect(), x = rect.left + dx, y = rect.top + dy;
		const win = this.ownerDocument && this.ownerDocument.defaultView;
		if (win && (Math.abs(x - win.innerWidth / 2) > 1 || Math.abs(y - win.innerHeight / 2) > 1)) {
			const bx = win.scrollX, by = win.scrollY;
			win.scrollBy({left: x - win.innerWidth / 2, top: y - win.innerHeight / 2, behavior: "instant"});
			if (win.scrollX !== bx || win.scrollY !== by) {
				res = check();
				if (!res.why) { return {scrolled: true}; }
			}
		}
	}
	if (res.why === "covered") { let over = res.over;` + describeOver + ` }
	return res.why ? {why: res.why} : {};
}`

type aimSpot struct {
	DX, DY    float64
	Why, Over string
	Scrolled  bool
}

func (s aimSpot) err() error {
	if why := whyNoClick[s.Why]; why != "" {
		return &takesNoClick{why: why, over: s.Over}
	}
	if s.Why != "" {
		return errOffScreen
	}
	return nil
}

// aim returns how far from the middle of target a click reaches it. Of an element that cannot
// tell it is the middle.
func (c *pageCall) aim(target elementTarget) (dx, dy float64, err error) {
	var spot aimSpot
	if err := c.js(&target, findSpot, "", &spot); err != nil {
		return 0, 0, err
	}
	if err := spot.err(); err != nil {
		return 0, 0, err
	}
	return spot.DX, spot.DY, nil
}

// frameCover checks whether (dx, dy) from holder's border-box top-left reaches
// holder in its enclosing document.
func (c *pageCall) frameCover(holder elementTarget, dx, dy float64) (scrolled bool, err error) {
	var spot aimSpot
	if err := c.js(&holder, findFrameCover, fmt.Sprintf("[%.6f,%.6f]", dx, dy), &spot); err != nil {
		return false, err
	}
	if spot.Scrolled {
		return true, nil
	}
	return false, spot.err()
}

// notClicked is the result of a click that was not sent.
func (c *pageCall) notClicked(ref string, err error) (tools.CallOutput, error) {
	if no, ok := errors.AsType[*takesNoClick](err); ok && no.over != "" {
		return refusal("browser_click: something else lies over ["+ref+"], so nothing was clicked. Close what is there, or scroll, first. It is:\n"+
			untrustedPageBlock(c.url, c.title, no.over), "covered"), nil
	}
	return c.failed("browser_click failed", "click failed", err)
}
