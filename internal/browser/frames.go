package browser

// The frames of a page. One whose site differs from that of the frame around it
// runs in a process of its own, which Chrome gives a DevTools session of its
// own; the others share the session of the frame around them.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
)

// maxFrames bounds the calls that reading a page takes.
const maxFrames = 50

// frameSession is a frame in a process of its own, as attached to a tab.
type frameSession struct {
	frameID, session string
	parent           string        // the session of the frame around it
	ready            chan struct{} // closed once the session can be used
}

var (
	errGone    = errors.New("the element is gone; run browser_snapshot to refresh refs")
	errCrashed = errors.New("the page has crashed, as when it uses up its memory; browser_open opens it again")
	errNoPlace = errors.New("the element is hidden or gone; run browser_snapshot to refresh refs")
)

type pageFrame struct {
	id, url string
	session string
	owner   elementTarget // the element that holds it
}

// ownProcess reports whether coordinates in f start at its own corner.
func (f *pageFrame) ownProcess() bool { return f.session != f.owner.session }

// attachFrame notes a frame that Chrome has attached kode to. It runs on the
// loop that reads Chrome's messages.
func (m *Manager) attachFrame(connCtx context.Context, parent, session, frameID string) {
	t := m.lockSession(parent)
	if t == nil {
		return
	}
	f := &frameSession{frameID: frameID, session: session, parent: parent, ready: make(chan struct{})}
	t.frames = append(t.frames, f)
	cdp := m.cdp
	m.stateMu.Unlock()
	go func() {
		defer crash.Recover()
		defer close(f.ready)
		ctx, cancel := context.WithTimeout(connCtx, 3*time.Second)
		defer cancel()
		_ = watchDocument(ctx, cdp, session)
		_ = watchFrames(ctx, cdp, session)
	}()
}

// watchFrames has Chrome attach kode to the frames of session that run in a
// process of their own.
func watchFrames(ctx context.Context, cdp *cdpClient, session string) error {
	return cdp.Call(ctx, session, "Target.setAutoAttach", map[string]any{
		"autoAttach": true, "waitForDebuggerOnStart": false, "flatten": true, "filter": []map[string]any{{"type": "iframe"}},
	}, nil)
}

func (m *Manager) detachFrame(params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	if t := m.lockSession(p.SessionID); t != nil {
		t.frames = slices.DeleteFunc(t.frames, func(f *frameSession) bool { return f.session == p.SessionID })
		m.stateMu.Unlock()
	}
}

// lockSession is lockTab for what may also come from a frame of the page.
func (m *Manager) lockSession(sessionID string) *tab {
	m.stateMu.Lock()
	for _, t := range m.tabs {
		if t.sessionID == sessionID || slices.ContainsFunc(t.frames, func(f *frameSession) bool { return f.session == sessionID }) {
			return t
		}
	}
	m.stateMu.Unlock()
	return nil
}

type frameTree struct {
	Frame struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	} `json:"frame"`
	ChildFrames []frameTree `json:"childFrames"`
}

// frames returns the frames of the page that are reachable now, one after the
// frame that holds it. A frame that goes away meanwhile is left out.
func (c *pageCall) frames() []*pageFrame {
	c.m.stateMu.Lock()
	attached := slices.Clone(c.tab.frames)
	c.m.stateMu.Unlock()

	var found []*pageFrame
	add := func(id, session, parent string) *pageFrame {
		var owner struct {
			BackendNodeID int64 `json:"backendNodeId"`
		}
		if len(found) >= maxFrames || c.cdp.Call(c.work, parent, "DOM.getFrameOwner", map[string]any{"frameId": id}, &owner) != nil {
			return nil
		}
		f := &pageFrame{id: id, session: session, owner: elementTarget{session: parent, backendNodeID: owner.BackendNodeID}}
		found = append(found, f)
		return f
	}
	var walk func(top *pageFrame)
	walk = func(top *pageFrame) {
		var resp struct {
			FrameTree frameTree `json:"frameTree"`
		}
		if c.cdp.Call(c.work, top.session, "Page.getFrameTree", nil, &resp) != nil {
			return
		}
		top.url = resp.FrameTree.Frame.URL
		pending := resp.FrameTree.ChildFrames
		for len(pending) > 0 {
			next := pending[0]
			pending = pending[1:]
			if f := add(next.Frame.ID, top.session, top.session); f != nil {
				f.url = next.Frame.URL
				pending = append(pending, next.ChildFrames...)
			}
		}
		for _, f := range attached {
			if f.parent != top.session || !c.isReady(f) {
				continue
			}
			if inner := add(f.frameID, f.session, top.session); inner != nil {
				walk(inner)
			}
		}
	}
	walk(&pageFrame{session: c.tab.sessionID})
	return found
}

func (c *pageCall) isReady(f *frameSession) bool {
	select {
	case <-f.ready:
		return true
	case <-c.work.Done():
		return false
	}
}

// holders returns the elements that hold the processes target is in, from the
// one closest to it to the one in the process of the page.
func (c *pageCall) holders(target elementTarget) (holders []elementTarget, err error) {
	if target.session == c.tab.sessionID {
		return nil, nil
	}
	frames := c.frames()
	for at := target.session; at != c.tab.sessionID; at = holders[len(holders)-1].session {
		i := slices.IndexFunc(frames, func(f *pageFrame) bool { return f.session == at && f.ownProcess() })
		if i < 0 {
			return nil, errGone
		}
		holders = append(holders, frames[i].owner)
	}
	return holders, nil
}

// document returns the document that f shows, to run JavaScript on.
func (c *pageCall) document(f *pageFrame) (elementTarget, error) {
	if f.ownProcess() {
		return elementTarget{session: f.session}, nil
	}
	var resp struct {
		Node struct {
			ContentDocument struct {
				BackendNodeID int64 `json:"backendNodeId"`
			} `json:"contentDocument"`
		} `json:"node"`
	}
	if err := c.callOn(f.owner, "DOM.describeNode", map[string]any{"backendNodeId": f.owner.backendNodeID}, &resp); err != nil {
		return elementTarget{}, err
	}
	if resp.Node.ContentDocument.BackendNodeID == 0 {
		return elementTarget{}, errGone
	}
	return elementTarget{session: f.session, backendNodeID: resp.Node.ContentDocument.BackendNodeID}, nil
}
