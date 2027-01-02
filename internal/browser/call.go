package browser

// One tool call against the open page: the checks before it, and what the page
// did because of it.

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/tools"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// inputReaction is how long a page gets to begin what an input leads to. On a
// busy machine 40 ms were too short, and the page it left was taken for the result.
const inputReaction = 150 * time.Millisecond

type pageCall struct {
	m    *Manager
	ac   tools.AgentContext
	tool string
	ctx  context.Context // the tool call; prompts have no time limit
	work context.Context // ctx within the limit of the call
	cdp  *cdpClient
	tab  *tab

	title, url string // the page the call found
	target     *elementTarget
	op         *activeBrowserOp
	load       *loadWatch
	keyed      bool // a key was pressed, which may move the focus
}

func (c *pageCall) call(method string, params map[string]any, out any) error {
	return c.cdp.Call(c.work, c.tab.sessionID, method, params, out)
}

// callOn is call for the session of target.
func (c *pageCall) callOn(target elementTarget, method string, params map[string]any, out any) error {
	err := c.cdp.Call(c.work, target.session, method, params, out)
	if err != nil && strings.Contains(err.Error(), "given backend") { // no node found for it
		return errGone
	}
	return err
}

// onPage runs one tool call against the open page once the page's address was
// found to be permitted.
func (m *Manager) onPage(ctx context.Context, ac tools.AgentContext, tool string, do func(*pageCall) (tools.CallOutput, error)) (tools.CallOutput, error) {
	if err := ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if out := m.checkModeAllowed(ac, tool); out != nil {
		return *out, nil
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	cdp, ok := m.client()
	if !ok {
		return refusal(tool+": browser is not open; call browser_open first", "not open"), nil
	}

	ctx, work, cancel := withBudget(ctx, m.opts.CallTimeout)
	defer cancel()
	t := m.turnTo(work, cdp, ac.Name)
	if t == nil {
		return refusal(tool+": "+errNoOpenTab.Error(), "no tab"), nil
	}
	c := &pageCall{m: m, ac: ac, tool: tool, ctx: ctx, work: work, cdp: cdp, tab: t}
	var denied *tools.CallOutput
	if c.title, c.url, denied = m.verifyCommittedPage(work, ac, cdp, t, tool); denied != nil {
		return *denied, ctx.Err()
	}
	defer c.end()
	return do(c)
}

// begin makes what the page does from here on part of this call: requests ask
// the user, and the pages it goes to are followed.
func (c *pageCall) begin() {
	c.op = &activeBrowserOp{ctx: c.ctx, ac: c.ac, toolName: c.tool, initialDomain: c.domain(), rejectedDomains: make(map[string]bool)}
	c.load = c.m.watchLoad(c.tab)
	c.m.setOp(c.tab, c.op)
}

func (c *pageCall) end() {
	if c.op != nil {
		c.op.fetches.wait()
		c.m.setOp(c.tab, nil)
	}
}

func refusal(content, summary string) tools.CallOutput {
	return tools.CallOutput{Content: content, Summary: summary, IsError: true}
}

// failed is the result of a call that could not do what, unless the user ended
// the call.
func (c *pageCall) failed(what, summary string, err error) (tools.CallOutput, error) {
	if ctxErr := c.ctx.Err(); ctxErr != nil {
		return tools.CallOutput{}, ctxErr
	}
	return refusal(what+": "+ui.ClipOneLine(err.Error(), 220), summary), nil
}

// element finds what the latest snapshot of this agent calls ref.
func (c *pageCall) element(ref string) (elementTarget, *tools.CallOutput) {
	c.m.stateMu.Lock()
	defer c.m.stateMu.Unlock()
	target, ok := c.tab.refs[c.ac.Name][ref]
	if !ok {
		out := refusal(fmt.Sprintf("%s: unknown element ref %q; run browser_snapshot to refresh refs", c.tool, ui.ClipOneLine(ref, 32)), "unknown ref")
		return target, &out
	}
	c.target = &target
	return target, nil
}

// domain is that of the page the call found, or "".
func (c *pageCall) domain() string {
	u, err := url.Parse(c.url)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	domain, _ := config.NormalizeDomain(u.Hostname())
	return domain
}

// report waits for what an input led to and tells how the page is afterwards.
// done says what the input was.
func (c *pageCall) report(done, summary string) (tools.CallOutput, error) {
	select {
	case <-time.After(inputReaction):
	case <-c.ctx.Done():
		return tools.CallOutput{}, c.ctx.Err()
	}
	c.op.fetches.wait()
	loaded := c.op.takeBlocked() == nil && c.m.awaitArrival(c.work, c.tab, c.load)
	c.op.fetches.wait()

	if blocked := c.op.takeBlocked(); blocked != nil {
		out, err := blockedResult(c.ctx, c.tool, c.tool+" blocked", blocked)
		if out.Content != "" {
			out.Content = done + ", so check what that did before doing it again. " + out.Content
		}
		return out, err
	}
	if err := c.ctx.Err(); err != nil {
		return tools.CallOutput{}, err
	}
	if !loaded && c.m.isLeaving(c.tab) {
		return unanswered(done+c.op.note()+". It is going to another page, which its server has not sent yet", summary+" · navigating"), nil
	}
	// c.work is used up when the limit ended the wait.
	verifyCtx, cancel := nextLimit(c.ctx, c.m.opts.CallTimeout)
	defer cancel()
	title, address, denied := c.m.verifyCommittedPage(verifyCtx, c.ac, c.cdp, c.tab, c.tool)
	if denied != nil {
		if denied.Summary == pageNotResponding {
			return unanswered(done+c.op.note()+", but the page does not answer, so its address and title are unknown", summary+" · "+pageNotResponding), c.ctx.Err()
		}
		if denied.Summary == pageNotLoaded {
			denied.Content = done + c.op.note() + ", but the page that this led to could not be loaded; browser_console says why"
		}
		return *denied, c.ctx.Err()
	}
	if out, opened, err := c.openWindow(done, summary); opened || err != nil {
		return out, err
	}
	still := ""
	if !loaded {
		still = " (still loading)"
	}
	return tools.CallOutput{
		Content: done + c.op.note() + "; the page is now" + still + c.m.badStatus(c.tab) + ":\n" + untrustedPageBlock(address, title, c.focused()),
		Summary: summary,
	}, nil
}

// openWindow opens the address that the input wanted a new window for in a tab.
func (c *pageCall) openWindow(done, summary string) (out tools.CallOutput, opened bool, err error) {
	c.m.stateMu.Lock()
	wanted := c.op.window
	c.m.stateMu.Unlock()
	if wanted == "" {
		return out, false, nil
	}
	var sends bool
	// An element that is gone since the click is no form that can be told of.
	_ = c.js(c.target, `function() {
	const el = this === document ? document.activeElement : this, form = el && (el.form || el.closest("form"));
	return !!form && form.method === "post" && !el.closest("a[href]");
}`, "", &sends)
	if sends {
		return refusal(done+", but the page sends that form to a new window, which kode does not open; nothing was sent", "new window refused"), true, nil
	}
	address, err := c.m.validateTargetURL(c.ctx, wanted) // which the page chose
	if err == nil {
		address, err = c.m.mayOpen(c.ctx, c.ac, c.tool, wanted, "")
	}
	if err == nil {
		out, err = c.m.openBeside(c.ctx, c.ac, c.tool, c.cdp, address)
	} else {
		out, err = blockedResult(c.ctx, c.tool, c.tool+" blocked", err)
	}
	if err != nil {
		return tools.CallOutput{}, false, err
	}
	if out.IsError {
		out.Content = done + ", which opens a new tab, but " + out.Content
		return out, true, nil
	}
	out.Content = done + ", which opened a new tab. " + out.Content
	out.Summary = summary + " · new tab"
	return out, true, nil
}

// unanswered reports an input that was sent to a page which then stopped
// answering. It is no failure: a model told so would do it again.
func unanswered(what, summary string) tools.CallOutput {
	return tools.CallOutput{
		Content: what + ". Do not repeat it before browser_snapshot shows what it did; browser_close ends a page that stays stuck.",
		Summary: summary,
	}
}
