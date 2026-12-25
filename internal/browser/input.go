package browser

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/logging"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

// Clicking and typing.

// Click resolves ref from the latest snapshot, checks where a link or form
// leads against the URL, address and domain policy, and clicks.
func (m *Manager) Click(ctx context.Context, ac tools.AgentContext, rawRef string) (tools.CallOutput, error) {
	ref := normalizeRef(rawRef)
	if ref == "" {
		return refusal("browser_click: ref is required", "missing ref"), nil
	}
	return m.onPage(ctx, ac, "browser_click", func(c *pageCall) (tools.CallOutput, error) {
		target, unknown := c.element(ref)
		if unknown != nil {
			return *unknown, nil
		}
		objID, links := c.inspectElementTargets(target)
		if out, err := c.mayFollow(ref, links); out != nil || err != nil {
			return deref(out), err
		}
		c.begin()
		c.scrollTo(target)
		sent, err := c.sendClick(target, objID)
		if !sent {
			return c.failed("browser_click failed", "click failed", cmp.Or(err, errors.New("element is not clickable")))
		}
		return c.report("Clicked ["+ref+"]", "clicked "+ref)
	})
}

func deref(out *tools.CallOutput) tools.CallOutput {
	if out == nil {
		return tools.CallOutput{}
	}
	return *out
}

// mayFollow asks for the domains the links of a clicked element lead to. It
// returns why the click may not go ahead, or nothing.
func (c *pageCall) mayFollow(ref string, links []string) (*tools.CallOutput, error) {
	domain := c.domain()
	// A PreToolUse "ask" joins the first link target's domain dialog; once
	// that dialog is answered the hook's ask is too.
	hookAsk := tools.HookForceAskFromContext(c.ctx)
	for _, link := range links {
		if strings.HasPrefix(link, "#") {
			continue
		}
		if hasForbiddenSchemePrefix(link) {
			out := refusal("browser_click blocked: disallowed link or form scheme", "blocked")
			return &out, nil
		}
		resolved := resolveRelativeTarget(c.url, link)
		if resolved == "" {
			continue
		}
		target, err := c.m.validateTargetURL(c.work, resolved)
		if err == nil {
			targetDomain, _ := config.NormalizeDomain(target.Hostname())
			crosses := domain == "" || !strings.EqualFold(targetDomain, domain)
			err = c.m.authorizeDomain(c.ctx, c.ac, c.tool, target, crosses, true, hookAsk)
		}
		if err != nil {
			out, abort := blockedResult(c.ctx, c.tool, "browser_click blocked", err)
			return &out, abort
		}
		hookAsk = ""
	}
	if hookAsk == "" {
		return nil, nil
	}
	return c.m.confirmHookAsk(c.ctx, ref, hookAsk)
}

// Type focuses ref, replaces its text without logging the new one to kode.log,
// and presses Enter when submit is true.
func (m *Manager) Type(ctx context.Context, ac tools.AgentContext, rawRef, text string, submit bool) (tools.CallOutput, error) {
	ref := normalizeRef(rawRef)
	if ref == "" {
		return refusal("browser_type: ref is required", "missing ref"), nil
	}
	return m.onPage(ctx, ac, "browser_type", func(c *pageCall) (tools.CallOutput, error) {
		target, unknown := c.element(ref)
		if unknown != nil {
			return *unknown, nil
		}
		runes := utf8.RuneCountInString(text)
		logging.FromContext(ctx).Debug("browser_type", zap.String("ref", ref), zap.Int("runes", runes), zap.Bool("submit", submit))

		c.begin()
		c.scrollTo(target)
		if err := c.focus(target); err != nil {
			return c.failed("browser_type failed to focus element", "focus failed", err)
		}
		if err := c.enter(target, text); err != nil {
			return c.failed("browser_type failed", "type failed", err)
		}
		done := fmt.Sprintf("Typed %d characters into [%s]", runes, ref)
		summary := fmt.Sprintf("typed %d chars into %s", runes, ref)
		if !submit {
			return tools.CallOutput{Content: done + c.op.note(), Summary: summary}, nil
		}
		if enter, err := keyEvent("Enter"); err == nil {
			_ = c.press(enter)
		}
		return c.report(done+" and pressed Enter", summary+" + Enter")
	})
}

// enter gives target, which has the focus, its text. A field with a picker takes
// typed text into the part under its cursor only, as the day of a date, so it gets
// its value as from the picker.
func (c *pageCall) enter(target elementTarget, text string) error {
	var picker struct {
		Type  string `json:"type"`
		Taken bool   `json:"taken"`
	}
	if err := c.js(&target, setPicker, text, &picker); err != nil || picker.Type == "" {
		return c.call("Input.insertText", map[string]any{"text": text}, nil)
	}
	if !picker.Taken {
		return fmt.Errorf("a %s field takes text like %s", picker.Type, cmp.Or(pickerText[picker.Type], "50"))
	}
	return nil
}

// pickerText is an example of what a field with a picker takes.
var pickerText = map[string]string{
	"date": "2026-12-31", "month": "2026-12", "week": "2026-W52", "time": "09:30", "datetime-local": "2026-12-31T09:30", "color": "#336699",
}

const setPicker = `function(text) {
	if (this.tagName !== "INPUT" || !/^(date|month|week|time|datetime-local|color|range)$/.test(this.type)) { return {}; }
	const before = this.value, value = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(this), "value");
	value.set.call(this, text);
	if (this.disabled || this.readOnly || (text !== "" && !this.value.startsWith(text.toLowerCase()) && !this.value.startsWith(text))) {
		value.set.call(this, before);
		return {type: this.type, taken: false};
	}
	this.dispatchEvent(new Event("input", {bubbles: true}));
	this.dispatchEvent(new Event("change", {bubbles: true}));
	return {type: this.type, taken: true};
}`

// focus puts the cursor into target and selects what it holds.
func (c *pageCall) focus(target elementTarget) error {
	focusErr := c.callOn(target, "DOM.focus", map[string]any{"backendNodeId": target.backendNodeID}, nil)
	if c.js(&target, `function() { if (typeof this.focus === "function") { this.focus(); } if ("value" in this && typeof this.select === "function") { this.select(); } }`, "", nil) == nil {
		return nil
	}
	return focusErr
}

// resolve returns the JavaScript object of target, or "".
func (c *pageCall) resolve(target elementTarget) string {
	var resolved struct {
		Object struct {
			ObjectID string `json:"objectId"`
		} `json:"object"`
	}
	if err := c.callOn(target, "DOM.resolveNode", map[string]any{"backendNodeId": target.backendNodeID}, &resolved); err != nil {
		return ""
	}
	return resolved.Object.ObjectID
}

func normalizeRef(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	s = strings.TrimSpace(s)
	if len(s) < 2 || (s[0] != 'e' && s[0] != 'E') {
		return ""
	}
	num, err := strconv.Atoi(s[1:])
	if err != nil || num <= 0 {
		return ""
	}
	return "e" + strconv.Itoa(num)
}

func resolveRelativeTarget(baseURL, href string) string {
	trimmed := strings.TrimSpace(href)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	if u.IsAbs() {
		return u.String()
	}
	base, bErr := url.Parse(baseURL)
	if bErr != nil || !base.IsAbs() {
		return trimmed
	}
	return base.ResolveReference(u).String()
}

// inspectElementTargets returns the JavaScript object of target and every
// address a click on it may lead to.
func (c *pageCall) inspectElementTargets(target elementTarget) (objectID string, hrefs []string) {
	addHref := func(v string) {
		v = strings.TrimSpace(v)
		if v != "" && !slices.Contains(hrefs, v) {
			hrefs = append(hrefs, v)
		}
	}
	addHref(target.axURL)

	var descResp struct {
		Node struct {
			Attributes []string `json:"attributes"`
		} `json:"node"`
	}
	if err := c.callOn(target, "DOM.describeNode", map[string]any{
		"backendNodeId": target.backendNodeID,
	}, &descResp); err == nil {
		attrs := descResp.Node.Attributes
		for i := 0; i+1 < len(attrs); i += 2 {
			switch strings.ToLower(attrs[i]) {
			case "href", "action", "formaction":
				addHref(attrs[i+1])
			}
		}
	}

	if objectID = c.resolve(target); objectID == "" {
		return "", hrefs
	}

	var evalResp struct {
		Result struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"result"`
	}
	const jsInspectHref = `function() {
  const el = this && this.nodeType === 1 ? this : (this && this.parentElement ? this.parentElement : null);
  if (!el || typeof el.closest !== "function") return "";
  const link = el.closest("a[href], area[href]");
  if (link) {
    const raw = (link.getAttribute("href") || "").trim();
    if (/^(javascript|vbscript|data|file|chrome|chrome-extension|devtools|view-source|ftp|blob):/i.test(raw)) {
      return raw;
    }
    return link.href || raw;
  }
  const form = el.closest("form[action]");
  if (form) {
    const raw = (form.getAttribute("action") || "").trim();
    if (/^(javascript|vbscript|data|file|chrome|chrome-extension|devtools|view-source|ftp|blob):/i.test(raw)) {
      return raw;
    }
    return form.action || raw;
  }
  return "";
}`
	if err := c.callOn(target, "Runtime.callFunctionOn", map[string]any{
		"objectId":            objectID,
		"functionDeclaration": jsInspectHref,
		"returnByValue":       true,
	}, &evalResp); err == nil {
		addHref(evalResp.Result.Value)
	}
	return objectID, hrefs
}
