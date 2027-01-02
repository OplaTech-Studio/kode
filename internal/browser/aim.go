package browser

// Whether a click reaches the element that it is meant for.

import (
	"errors"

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

// findSpot looks for a place where a click reaches an element, from its middle: a link that goes
// over two lines has its middle between them, where the text around it is. A label passes a click
// on to its field. What is pinned to the screen covers what was scrolled only just into it, so the
// element is brought to the middle before it counts as covered.
const findSpot = `function() {
	const self = this.nodeType === 1 ? this : this.parentElement, range = document.createRange();
	const list = self.closest("select"), control = self.closest("a[href], button, input, select, textarea, summary"), want = control || self;
	if (list && self !== list && !list.multiple && list.size < 2) { return {why: "option"}; }
	if (want.matches(":disabled")) { return {why: "disabled"}; }
	range.selectNode(this);
	const from = this.nodeType === 1 ? this : range;
	let over = null;
	for (const centered of [false, true]) {
		if (centered) { self.scrollIntoView({block: "center", inline: "center", behavior: "instant"}); }
		const whole = from.getBoundingClientRect();
		over = null;
		for (const box of [...from.getClientRects()].filter(b => b.width > 1 && b.height > 1).slice(0, 20)) {
			for (const part of [0.5, 0.2, 0.8]) {
				const x = box.left + box.width * part, y = box.top + box.height / 2, hit = self.getRootNode().elementFromPoint(x, y);
				const label = hit && hit.closest("label");
				if (hit && (want.contains(hit) || label && label.control === want)) {
					return {dx: x - whole.left - whole.width / 2, dy: y - whole.top - whole.height / 2};
				}
				over = over || hit;
			}
		}
		if (over && over.contains(want)) { return control ? {why: "off"} : {}; } // what holds a plain element takes its click
	}
	if (!over) { return {why: "off screen"}; }
	over = over.closest("a[href], button, dialog, [role]") || over;
	const name = (over.getAttribute("aria-label") || over.innerText || "").trim().replace(/\s+/g, " ").slice(0, 80);
	return {why: "covered", over: over.localName + " " + JSON.stringify(name)};
}`

// aim returns how far from the middle of target a click reaches it. Of an element that cannot
// tell it is the middle.
func (c *pageCall) aim(target elementTarget) (dx, dy float64, err error) {
	var spot struct {
		DX, DY    float64
		Why, Over string
	}
	_ = c.js(&target, findSpot, "", &spot)
	if why := whyNoClick[spot.Why]; why != "" {
		return 0, 0, &takesNoClick{why: why, over: spot.Over}
	}
	if spot.Why != "" {
		return 0, 0, errOffScreen
	}
	return spot.DX, spot.DY, nil
}

// notClicked is the result of a click that was not sent.
func (c *pageCall) notClicked(ref string, err error) (tools.CallOutput, error) {
	if no, ok := errors.AsType[*takesNoClick](err); ok && no.over != "" {
		return refusal("browser_click: something else lies over ["+ref+"], so nothing was clicked. Close what is there, or scroll, first. It is:\n"+
			untrustedPageBlock(c.url, c.title, no.over), "covered"), nil
	}
	return c.failed("browser_click failed", "click failed", err)
}
