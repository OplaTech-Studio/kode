package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// loadWatch follows the documents the page commits and loads while a call waits
// for one. A load event names no document, so it counts
// only once that document has committed: the page being left may still finish.
type loadWatch struct {
	signal    chan struct{} // told of each load, closed with the browser
	committed []string      // the loader of each document committed so far
	loaded    int           // len(committed) at the latest load event
}

// watchLoad starts following documents; call it before Page.navigate.
func (m *Manager) watchLoad(t *tab) *loadWatch {
	w := &loadWatch{signal: make(chan struct{}, 1)}
	m.stateMu.Lock()
	t.load = w
	t.dialogs = 0
	m.stateMu.Unlock()
	return w
}

// noteNavigated records a document the main frame committed.
func (m *Manager) noteNavigated(sessionID string, params json.RawMessage) {
	var p struct {
		Frame struct {
			ParentID string `json:"parentId"`
			LoaderID string `json:"loaderId"`
			URL      string `json:"url"`
		} `json:"frame"`
	}
	if json.Unmarshal(params, &p) != nil || p.Frame.ParentID != "" || p.Frame.URL == "" {
		return
	}
	t := m.lockTab(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	t.currentURL = p.Frame.URL
	t.refs = nil
	if !strings.HasPrefix(p.Frame.URL, failedPage) {
		t.console.add(pageMark + scrubURL(p.Frame.URL))
	}
	t.leaving = false
	t.posted = t.posting
	t.status, t.answered = t.answered, 0
	t.crashed = false
	t.dialogs = 0
	if t.load != nil {
		t.load.committed = append(t.load.committed, p.Frame.LoaderID)
	}
}

// noteStopped records that a frame loads nothing any more. For the page itself
// that ends a navigation that came to nothing too: a download, or an answer
// without a page.
func (m *Manager) noteStopped(sessionID string, params json.RawMessage) {
	var p struct {
		FrameID string `json:"frameId"`
	}
	t := m.lockTab(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	if json.Unmarshal(params, &p) == nil && p.FrameID == t.targetID {
		t.leaving = false
		t.load.settle()
	}
}

func (m *Manager) noteLoad(sessionID string) {
	t := m.lockTab(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	t.load.settle()
}

// settle notes that every document committed so far has loaded.
func (w *loadWatch) settle() {
	if w == nil {
		return
	}
	w.loaded = len(w.committed)
	select {
	case w.signal <- struct{}{}:
	default:
	}
}

// awaitLoad waits until the document of loaderID, or one that replaced it, has
// loaded. It reports false when ctx ended first.
func (m *Manager) awaitLoad(ctx context.Context, t *tab, w *loadWatch, loaderID string) bool {
	return m.await(ctx, t, w, func() bool {
		at := slices.Index(w.committed, loaderID)
		return at >= 0 && w.loaded > at
	})
}

// awaitArrival waits until the page, if it is going to another one, has got
// there and loaded it. It reports false when ctx ended first.
func (m *Manager) awaitArrival(ctx context.Context, t *tab, w *loadWatch) bool {
	return m.await(ctx, t, w, func() bool { return !t.leaving && w.loaded == len(w.committed) })
}

// await waits for done, which stateMu guards, or until the browser is closed,
// and ends the watch.
func (m *Manager) await(ctx context.Context, t *tab, w *loadWatch, done func() bool) bool {
	defer func() {
		m.stateMu.Lock()
		t.load = nil
		m.stateMu.Unlock()
	}()
	for {
		m.stateMu.Lock()
		reached := done()
		m.stateMu.Unlock()
		if reached {
			return true
		}
		select {
		case _, open := <-w.signal:
			if !open {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
}

// noteWithinDocument records that the page changed its address without loading,
// as a step in the history of a single-page application does.
func (m *Manager) noteWithinDocument(sessionID string, params json.RawMessage) {
	var p struct {
		FrameID string `json:"frameId"`
		URL     string `json:"url"`
	}
	t := m.lockTab(sessionID)
	if t == nil {
		return
	}
	defer m.stateMu.Unlock()
	if json.Unmarshal(params, &p) == nil && p.FrameID == t.targetID {
		t.currentURL = p.URL
		t.leaving = false
		t.load.settle()
	}
}

func (m *Manager) setLeaving(t *tab, leaving bool) {
	m.stateMu.Lock()
	t.leaving = leaving
	m.stateMu.Unlock()
}

func (m *Manager) isLeaving(t *tab) bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return t.leaving
}

// awaitOpened waits for the page browser_open navigated to and says how that
// went. A same-document navigation (a #fragment of the open page) names no
// loader and fires no load event.
func (m *Manager) awaitOpened(ctx context.Context, t *tab, w *loadWatch, loaderID string) string {
	switch {
	case loaderID == "":
		return "Moved to that #fragment of the page already open, which was not reloaded (open the address without the fragment to reload it)"
	case !m.awaitLoad(ctx, t, w, loaderID):
		return "Opened the page, which is still loading"
	}
	return "Opened the page"
}

// badStatus names the status of a page that says it is none, as of an address that does not
// exist: the page may look like any other.
func (m *Manager) badStatus(t *tab) string {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if t.status < http.StatusBadRequest {
		return ""
	}
	return fmt.Sprintf(" (the server answered HTTP %d)", t.status)
}

// notOpened says why browser_open got no page, where Chrome only gives the name of an error.
func (m *Manager) notOpened(t *tab, op *activeBrowserOp, address *url.URL, failed string) string {
	m.stateMu.Lock()
	status := t.answered
	m.stateMu.Unlock()
	op.errMu.Lock()
	defer op.errMu.Unlock()
	switch {
	case op.download.Load():
		return "the address is a file to download, not a page; web_fetch reads one that is text"
	case errors.Is(op.unreached, syscall.ECONNREFUSED):
		return "no server listens at " + net.JoinHostPort(address.Hostname(), portOf(address)) + "; start it first"
	case op.unreached != nil:
		return failed + ": " + op.unreached.Error()
	case strings.Contains(failed, "HTTP_RESPONSE_CODE"):
		return fmt.Sprintf("the server answered HTTP %d without a page", status)
	}
	return failed
}

// letThrough notes that a navigation of the page, not of a frame, goes ahead
// with a request of that method.
func (m *Manager) letThrough(sessionID, method string) {
	if t := m.lockTab(sessionID); t != nil {
		t.leaving, t.posting = true, method != "" && method != http.MethodGet
		m.stateMu.Unlock()
	}
}

// openedAndLeaving is browser_open's result for a page that does not answer
// because it has redirected itself to a server that has not replied yet: Chrome
// says nothing about a page until then. The address is the one Chrome reported
// committing, checked like any other.
func (m *Manager) openedAndLeaving(ctx context.Context, ac tools.AgentContext, t *tab, op *activeBrowserOp, failed *tools.CallOutput) (tools.CallOutput, bool) {
	m.stateMu.Lock()
	pageURL, leaving := t.currentURL, t.leaving
	m.stateMu.Unlock()
	if failed.Summary != pageNotResponding || !leaving || ctx.Err() != nil {
		return tools.CallOutput{}, false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if m.checkAddress(checkCtx, ac, "browser_open", pageURL) != nil {
		return tools.CallOutput{}, false
	}
	m.claimTab(ac.Name, t)
	return tools.CallOutput{
		Content: "Opened the page, which is navigating on to one its server has not sent yet; browser_snapshot shows it once it has." +
			op.note() + "\n" + untrustedPageBlock(pageURL, "", ""),
		Summary: "navigating",
	}, true
}
