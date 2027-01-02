package browser

// What browser_act does to the open page besides clicking and typing.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

type actArgs struct {
	Action string `json:"action"`
	Ref    string `json:"ref,omitempty"`
	Value  string `json:"value,omitempty"`
}

// pageAction does one thing and says what it did. target is nil when the call
// names no element.
type pageAction struct {
	needsRef, needsValue bool
	do                   func(c *pageCall, target *elementTarget, value string) (done string, err error)
}

// actErrorPrefix begins what browser_act refuses with, as the other browser
// tools name themselves.
const actErrorPrefix = "browser_act: "

var pageActions = map[string]pageAction{
	"scroll":       {do: (*pageCall).scroll},
	"press_key":    {needsValue: true, do: (*pageCall).pressKey},
	"select":       {needsRef: true, needsValue: true, do: (*pageCall).selectOption},
	"hover":        {needsRef: true, do: (*pageCall).hover},
	"wait_for":     {needsValue: true, do: (*pageCall).waitFor},
	"back":         {do: func(c *pageCall, _ *elementTarget, _ string) (string, error) { return c.travel(-1, "back") }},
	"forward":      {do: func(c *pageCall, _ *elementTarget, _ string) (string, error) { return c.travel(1, "forward") }},
	"reload":       {do: (*pageCall).reload},
	"resize":       {needsValue: true, do: (*pageCall).resize},
	"color_scheme": {needsValue: true, do: (*pageCall).colorScheme},
	"tab":          {}, // see useTab
	"close_tab":    {},
}

// Act does one of pageActions and reports how the page is afterwards.
func (m *Manager) Act(ctx context.Context, ac tools.AgentContext, args actArgs) (tools.CallOutput, error) {
	action, known := pageActions[args.Action]
	ref := normalizeRef(args.Ref)
	switch {
	case !known:
		return refusal(actErrorPrefix+"unknown action "+strconv.Quote(ui.ClipOneLine(args.Action, 32)), "unknown action"), nil
	case action.needsRef && ref == "":
		return refusal(actErrorPrefix+args.Action+" needs a ref", "missing ref"), nil
	case action.needsValue && args.Value == "":
		return refusal(actErrorPrefix+args.Action+" needs a value", "missing value"), nil
	case action.do == nil:
		return m.useTab(ctx, ac, args.Action, args.Value)
	}
	return m.onPage(ctx, ac, "browser_act", func(c *pageCall) (tools.CallOutput, error) {
		var target *elementTarget
		if ref != "" {
			found, unknown := c.element(ref)
			if unknown != nil {
				return *unknown, nil
			}
			target = &found
		}
		c.begin()
		done, err := action.do(c, target, args.Value)
		if err != nil {
			return c.failed(actErrorPrefix+args.Action+" failed", args.Action+" failed", err)
		}
		return c.report(done, args.Action)
	})
}

// js calls the JavaScript function fn on target, or on the document, with arg.
func (c *pageCall) js(target *elementTarget, fn, arg string, out any) error {
	var resp struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails json.RawMessage `json:"exceptionDetails"`
	}
	if target == nil {
		target = &elementTarget{session: c.tab.sessionID}
	}
	method, params := "Runtime.evaluate", map[string]any{"returnByValue": true}
	if target.backendNodeID == 0 {
		quoted, err := json.Marshal(arg)
		if err != nil {
			return err
		}
		params["expression"] = fmt.Sprintf("(%s).call(document, %s)", fn, quoted)
	} else {
		objID := c.resolve(*target)
		if objID == "" {
			return errGone
		}
		method = "Runtime.callFunctionOn"
		params["objectId"], params["functionDeclaration"], params["arguments"] = objID, fn, []map[string]any{{"value": arg}}
	}
	if err := c.callOn(*target, method, params, &resp); err != nil {
		return err
	}
	if len(resp.ExceptionDetails) > 0 {
		return errors.New("the page raised an error")
	}
	if out == nil {
		return nil
	}
	if json.Unmarshal(resp.Result.Value, out) != nil {
		return errors.New("the page gave an unexpected answer")
	}
	return nil
}

func (c *pageCall) scroll(target *elementTarget, value string) (string, error) {
	to := cmp.Or(strings.ToLower(strings.TrimSpace(value)), "down")
	switch to {
	case "up", "down", "top", "bottom":
	default:
		return "", errors.New("value must be up, down, top or bottom")
	}
	var at [2]float64
	if err := c.js(target, `function(to) {
	const page = document.scrollingElement || document.documentElement;
	let box = this === document ? page : this;
	while (box && box !== page && !(box.scrollHeight > box.clientHeight && /auto|scroll|overlay/.test(getComputedStyle(box).overflowY))) box = box.parentElement;
	box = box || page;
	const end = box.scrollHeight - box.clientHeight, step = box.clientHeight * 0.8;
	box.scrollTo({top: {up: box.scrollTop - step, down: box.scrollTop + step, top: 0, bottom: end}[to], behavior: "instant"});
	return [box.scrollTop, end];
}`, to, &at); err != nil {
		return "", err
	}
	return fmt.Sprintf("Scrolled %s, now %.0f of %.0f pixels from the top", to, at[0], at[1]), nil
}

// selectOption sets a <select> to the option with that text or value and tells
// the page, as picking it by hand does.
func (c *pageCall) selectOption(target *elementTarget, value string) (string, error) {
	var result string
	if err := c.js(target, `function(want) {
	if (!(this instanceof HTMLSelectElement)) return "not a list";
	const text = s => s.replace(/\s+/g, " ").trim(), options = [...this.options];
	const found = options.find(o => text(o.label) === text(want)) || options.find(o => o.value === want);
	if (!found) return "no option";
	if (this.disabled || found.disabled) return "disabled";
	found.selected = true;
	this.dispatchEvent(new Event("input", {bubbles: true}));
	this.dispatchEvent(new Event("change", {bubbles: true}));
	return "ok";
}`, value, &result); err != nil {
		return "", err
	}
	switch result {
	case "ok":
		return "Selected the option", nil
	case "not a list":
		return "", errors.New("the element is not a select list; open it with browser_click and click the option")
	case "disabled":
		return "", errors.New("the list or the option is disabled")
	}
	return "", errors.New("the list has no such option; browser_snapshot shows them")
}

func (c *pageCall) hover(target *elementTarget, _ string) (string, error) {
	c.scrollTo(*target)
	_, _, err := c.pointAt(*target)
	return "Moved the pointer over the element", err
}

func (c *pageCall) waitFor(_ *elementTarget, text string) (string, error) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	shows := func(document *elementTarget) bool {
		var there bool
		// A page that is being replaced answers with an error: look again.
		err := c.js(document, `function(text) { return !!this.body && this.body.innerText.includes(text); }`, text, &there)
		return err == nil && there
	}
	for round := 0; ; round++ {
		if shows(nil) {
			return "The text is on the page", nil
		}
		if round%5 == 0 && slices.ContainsFunc(c.frames(), func(f *pageFrame) bool {
			document, err := c.document(f)
			return err == nil && shows(&document)
		}) {
			return "The text is in a frame of the page", nil
		}
		select {
		case <-tick.C:
		case <-c.work.Done():
			return "", errors.New("the text did not appear in time")
		}
		if c.op.takeBlocked() != nil || c.m.hasCrashed(c.tab) {
			return "Stopped waiting", nil // report says what was refused, or that the page crashed
		}
	}
}

// travel goes step pages back or forward in the history of the tab.
func (c *pageCall) travel(step int, name string) (string, error) {
	var history struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID  int    `json:"id"`
			URL string `json:"url"`
		} `json:"entries"`
	}
	if err := c.call("Page.getNavigationHistory", nil, &history); err != nil {
		return "", err
	}
	at := history.CurrentIndex + step
	if at < 0 || at >= len(history.Entries) || history.Entries[at].URL == blankPage {
		return "", errors.New("there is no page to go " + name + " to")
	}
	return "Went " + name, c.navigate("Page.navigateToHistoryEntry", map[string]any{"entryId": history.Entries[at].ID})
}

func (c *pageCall) reload(_ *elementTarget, _ string) (string, error) {
	c.m.stateMu.Lock()
	posted := c.tab.posted
	c.m.stateMu.Unlock()
	if posted {
		return "", errors.New("the page answers a form that was sent, and reloading would send it again; browser_open its address instead")
	}
	return "Reloaded", c.navigate("Page.reload", nil)
}

// navigate has Chrome begin a navigation, which it announces only later.
func (c *pageCall) navigate(method string, params map[string]any) error {
	c.m.setLeaving(c.tab, true)
	err := c.call(method, params, nil)
	if err != nil {
		c.m.setLeaving(c.tab, false)
	}
	return err
}

// resize gives the page another viewport, to see how it lays itself out.
func (c *pageCall) resize(_ *elementTarget, value string) (string, error) {
	const least, most = 200, 4000
	w, h, ok := strings.Cut(strings.ToLower(strings.ReplaceAll(value, " ", "")), "x")
	width, errW := strconv.Atoi(w)
	height, errH := strconv.Atoi(h)
	if !ok || errW != nil || errH != nil || min(width, height) < least || max(width, height) > most {
		return "", fmt.Errorf("value must be a width and height from %d to %d such as 390x844", least, most)
	}
	return fmt.Sprintf("The viewport is now %dx%d", width, height), c.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height, "deviceScaleFactor": 0, "mobile": false,
	}, nil)
}

// colorScheme has the page believe that the user prefers light or dark colors.
func (c *pageCall) colorScheme(_ *elementTarget, value string) (string, error) {
	if value != "light" && value != "dark" {
		return "", errors.New("value must be light or dark")
	}
	return "The page now sees a preference for " + value + " colors", c.call("Emulation.setEmulatedMedia", map[string]any{
		"features": []map[string]string{{"name": "prefers-color-scheme", "value": value}},
	}, nil)
}

// keyCodes gives the virtual key code of each key that has a name.
var keyCodes = map[string]int{
	"Backspace": 8, "Tab": 9, "Enter": 13, "Escape": 27, "PageUp": 33, "PageDown": 34, "End": 35, "Home": 36,
	"ArrowLeft": 37, "ArrowUp": 38, "ArrowRight": 39, "ArrowDown": 40, "Delete": 46,
}

// pressKey presses a key such as Enter or Control+a, on target if there is one.
func (c *pageCall) pressKey(target *elementTarget, value string) (string, error) {
	params, err := keyEvent(value)
	if err != nil {
		return "", err
	}
	if target != nil {
		c.scrollTo(*target)
		if err := c.js(target, `function() { this.focus(); }`, "", nil); err != nil {
			return "", err
		}
	}
	c.keyed = true
	return "Pressed the key", c.press(params)
}

// focused tells after a key where the focus is, or returns "". Without it an agent
// that goes through a page by keyboard looks at a screenshot after every key.
func (c *pageCall) focused() string {
	if !c.keyed {
		return ""
	}
	var at string
	_ = c.js(nil, `function() {
	const el = document.activeElement;
	if (!el || el === document.body) { return "nothing has the focus"; }
	const field = "value" in el && !/^(BUTTON|LI)$/.test(el.tagName), quote = (s) => JSON.stringify(s.trim().replace(/\s+/g, " ").slice(0, 80));
	const label = el.getAttribute("aria-label") || (el.labels && el.labels[0] ? el.labels[0].textContent : "") || (field ? "" : el.textContent) || el.title || el.placeholder || el.name || el.id || "";
	return "focus: " + el.tagName.toLowerCase() + (field && el.type ? " " + el.type : "") + " " + quote(label) + (field && el.type !== "password" && el.value ? " value=" + quote(el.value) : "");
}`, "", &at)
	return at
}

func (c *pageCall) press(params map[string]any) error {
	params["type"] = "keyDown"
	if err := c.call("Input.dispatchKeyEvent", params, nil); err != nil {
		return err
	}
	delete(params, "text")
	params["type"] = "keyUp"
	return c.call("Input.dispatchKeyEvent", params, nil)
}

// keyEvent describes a key such as a, Enter or Control+Shift+ArrowLeft to Chrome.
func keyEvent(combo string) (map[string]any, error) {
	bits := map[string]int{"alt": 1, "control": 2, "ctrl": 2, "meta": 4, "cmd": 4, "shift": 8}
	name, modifiers := combo, 0
	if len(combo) > 1 {
		name = strings.TrimSpace(combo)
	}
	for {
		before, after, ok := strings.Cut(name, "+")
		bit := bits[strings.ToLower(strings.TrimSpace(before))]
		if !ok || bit == 0 || after == "" {
			break
		}
		name, modifiers = strings.TrimLeft(after, " "), modifiers|bit
	}
	params := map[string]any{"modifiers": modifiers}
	command := modifiers&^8 != 0
	if strings.EqualFold(name, "space") {
		name = " "
	}
	if utf8.RuneCountInString(name) == 1 {
		r, _ := utf8.DecodeRuneInString(name)
		if command && strings.ContainsRune("cvx", unicode.ToLower(r)) {
			return nil, errors.New("keys that reach the user's clipboard are not pressed")
		}
		params["key"] = name
		switch upper := unicode.ToUpper(r); {
		case r == ' ':
			params["code"], params["windowsVirtualKeyCode"] = "Space", 32
		case upper >= 'A' && upper <= 'Z':
			params["code"], params["windowsVirtualKeyCode"] = "Key"+string(upper), upper
		case r >= '0' && r <= '9':
			params["code"], params["windowsVirtualKeyCode"] = "Digit"+name, r
		}
		if !command {
			params["text"] = name
		} else if unicode.ToLower(r) == 'a' && modifiers&1 == 0 {
			// Only some systems do this for the key itself.
			params["commands"] = []string{"selectAll"}
		}
		return params, nil
	}
	for known, code := range keyCodes {
		if !strings.EqualFold(known, name) {
			continue
		}
		if known == "Delete" && modifiers&8 != 0 {
			return nil, errors.New("keys that reach the user's clipboard are not pressed")
		}
		params["key"], params["code"], params["windowsVirtualKeyCode"] = known, known, code
		if known == "Enter" {
			params["text"] = "\r"
		}
		return params, nil
	}
	return nil, fmt.Errorf("unknown key; use one character, a name such as Enter, Tab, Escape or ArrowDown, or a combination such as Control+a")
}
