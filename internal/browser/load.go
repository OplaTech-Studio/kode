package browser

import (
	"context"
	"encoding/json"
	"slices"
)

// loadWatch follows the documents the page commits and loads while
// browser_open waits for its own. A load event names no document, so it counts
// only once that document has committed: the page being left may still finish.
type loadWatch struct {
	signal    chan struct{} // told of each load, closed with the browser
	committed []string      // the loader of each document committed so far
	loaded    int           // len(committed) at the latest load event
}

// watchLoad starts following documents; call it before Page.navigate.
func (m *Manager) watchLoad() *loadWatch {
	w := &loadWatch{signal: make(chan struct{}, 1)}
	m.stateMu.Lock()
	m.load = w
	m.stateMu.Unlock()
	return w
}

// noteNavigated records a document the main frame committed.
func (m *Manager) noteNavigated(params json.RawMessage) {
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
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.currentURL = p.Frame.URL
	if m.load != nil {
		m.load.committed = append(m.load.committed, p.Frame.LoaderID)
	}
}

func (m *Manager) noteLoad() {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.load == nil {
		return
	}
	m.load.loaded = len(m.load.committed)
	select {
	case m.load.signal <- struct{}{}:
	default:
	}
}

// awaitLoad waits until the document of loaderID, or one that replaced it, has
// loaded, or the browser is closed, and ends the watch. It reports false when
// ctx ended first.
func (m *Manager) awaitLoad(ctx context.Context, w *loadWatch, loaderID string) bool {
	defer func() {
		m.stateMu.Lock()
		m.load = nil
		m.stateMu.Unlock()
	}()
	for {
		m.stateMu.Lock()
		at := slices.Index(w.committed, loaderID)
		done := at >= 0 && w.loaded > at
		m.stateMu.Unlock()
		if done {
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
