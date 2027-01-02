package browser_test

import (
	"bufio"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// minimal 1x1 transparent PNG for screenshot tests.
var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

// fakeBox is where every element of the fake page is, as a DOM quad.
var fakeBox = []float64{10, 10, 50, 10, 50, 30, 10, 30}

type cdpCallRecord struct {
	ID        int64
	SessionID string
	Method    string
	Params    map[string]any
}

type fakeFetchStep struct {
	Method       string
	URL          string
	ResourceType string
	FrameID      string // set for a document of a frame inside the page
}

// pageDocument reports whether the step is the page's own document.
func (s fakeFetchStep) pageDocument() bool {
	return s.FrameID == "" && (s.ResourceType == "" || s.ResourceType == "Document")
}

// fakeDocEvent is the commit of a document by loader, or a load event when
// loader is empty.
type fakeDocEvent struct{ loader string }

func (s *fakeCDPServer) emitDocEvents(sessionID, url string, events []fakeDocEvent) {
	if events == nil {
		events = []fakeDocEvent{{loader: "loader-1"}, {}}
	}
	for _, ev := range events {
		if ev.loader == "" {
			s.emitEvent(sessionID, "Page.loadEventFired", map[string]any{"timestamp": 1.0})
			continue
		}
		s.emitEvent(sessionID, "Page.frameNavigated", map[string]any{
			"frame": map[string]any{"id": "frame-1", "loaderId": ev.loader, "url": url},
		})
	}
}

// fakeCDPServer answers CDP over the pipe pair the manager hands to its
// starter, the way Chrome does with --remote-debugging-pipe.
type fakeCDPServer struct {
	mu               sync.Mutex
	calls            []cdpCallRecord
	downloadBehavior string
	fetchEnabled     bool
	urls             map[string]string // of the page of each session
	currentTitle     string
	axNodes          []map[string]any
	boxHrefByNode    map[int64]string
	clickTriggersNav map[int64]fakeFetchStep
	openFetchChain   []fakeFetchStep
	failedRequests   []string
	typedTexts       []string
	screenshotBytes  []byte
	broken           map[string]bool // method: answered with an error (true) or never (false)
	dialog           map[string]any  // a JavaScript dialog every load opens
	// before runs ahead of the reply to a call. request makes the page ask for
	// a URL and waits for kode's decision, as a synchronous XHR holds Chrome.
	before func(method string, params map[string]any, request func(fakeFetchStep))
	// events replaces what follows the reply to a navigation; nil commits the
	// new document and loads it.
	events []fakeDocEvent
	// arrive runs before the page a click leads to replaces the one clicked on,
	// which it does not when arrive returns false.
	arrive func(sessionID string) bool
	// answer replaces the reply to a call when it returns one. The parameters
	// have the session of the call added as "session".
	answer func(method string, params map[string]any) map[string]any

	writeMu sync.Mutex
	activeW io.Writer
}

func newFakeCDPServer(t *testing.T) *fakeCDPServer {
	t.Helper()
	s := &fakeCDPServer{
		urls:             make(map[string]string),
		currentTitle:     "",
		boxHrefByNode:    make(map[int64]string),
		clickTriggersNav: make(map[int64]fakeFetchStep),
		screenshotBytes:  tinyPNG,
		axNodes: []map[string]any{
			{
				"nodeId":   "1",
				"ignored":  false,
				"role":     map[string]any{"type": "role", "value": "RootWebArea"},
				"name":     map[string]any{"type": "computedString", "value": "Welcome Page"},
				"childIds": []string{"2", "3", "4"},
			},
			{
				"nodeId":           "2",
				"ignored":          false,
				"role":             map[string]any{"type": "role", "value": "heading"},
				"name":             map[string]any{"type": "computedString", "value": "Sign In"},
				"backendDOMNodeId": 101,
			},
			{
				"nodeId":           "3",
				"ignored":          false,
				"role":             map[string]any{"type": "role", "value": "textbox"},
				"name":             map[string]any{"type": "computedString", "value": "Username"},
				"value":            map[string]any{"type": "string", "value": ""},
				"backendDOMNodeId": 102,
			},
			{
				"nodeId":           "4",
				"ignored":          false,
				"role":             map[string]any{"type": "role", "value": "button"},
				"name":             map[string]any{"type": "computedString", "value": "Continue"},
				"backendDOMNodeId": 103,
			},
		},
	}
	return s
}

// attach serves the Chrome ends of a launch's pipes: files[0] is what Chrome
// reads (fd 3), files[1] what it writes (fd 4).
func (s *fakeCDPServer) attach(t *testing.T, files []*os.File) error {
	if len(files) != 2 {
		return fmt.Errorf("chrome launched with %d extra files, want the fd 3/4 pipe pair", len(files))
	}
	t.Cleanup(func() {
		_ = files[0].Close()
		_ = files[1].Close()
	})
	go s.handlePipe(files[0], files[1])
	return nil
}

// fail makes every later call of method answer with a CDP error.
func (s *fakeCDPServer) fail(method string) { s.breakMethod(method, true) }

// hang makes every later call of method go unanswered.
func (s *fakeCDPServer) hang(method string) { s.breakMethod(method, false) }

func (s *fakeCDPServer) breakMethod(method string, answer bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broken = map[string]bool{method: answer}
}

// refused deals with a call of a broken method and reports that it did.
func (s *fakeCDPServer) refused(id int64, sessionID, method string) bool {
	s.mu.Lock()
	answer, broken := s.broken[method]
	s.mu.Unlock()
	if answer {
		_ = s.sendJSON(map[string]any{"id": id, "sessionId": sessionID, "error": map[string]any{"code": -32000, "message": "renderer is not responding"}})
	}
	return broken
}

// sent returns the parameters of every call of method.
func (s *fakeCDPServer) sent(method string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var params []map[string]any
	for _, c := range s.calls {
		if c.Method == method {
			params = append(params, c.Params)
		}
	}
	return params
}

// closedTargets names the pages kode closed since Chrome started.
func (s *fakeCDPServer) closedTargets() []string {
	var ids []string
	for _, call := range s.sent("Target.closeTarget") {
		if id, _ := call["targetId"].(string); id != "startup" {
			ids = append(ids, id)
		}
	}
	return ids
}

// countCalls reports how many times the client sent method.
func (s *fakeCDPServer) countCalls(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

func (s *fakeCDPServer) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.activeW == nil {
		return errors.New("no active connection")
	}
	_, err = s.activeW.Write(append(raw, 0))
	return err
}

func (s *fakeCDPServer) emitEvent(sessionID, method string, params map[string]any) {
	msg := map[string]any{
		"method": method,
		"params": params,
	}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	_ = s.sendJSON(msg)
}

func (s *fakeCDPServer) handlePipe(r, w *os.File) {
	defer func() {
		_ = r.Close()
		_ = w.Close()
	}()
	br := bufio.NewReader(r)
	s.writeMu.Lock()
	s.activeW = w
	s.writeMu.Unlock()

	pendingFetches := make(map[string]chan bool)
	var fetchMu sync.Mutex
	reqSeq := 0

	for {
		raw, err := br.ReadBytes(0)
		if err != nil {
			return
		}

		var msg struct {
			ID        int64          `json:"id"`
			SessionID string         `json:"sessionId"`
			Method    string         `json:"method"`
			Params    map[string]any `json:"params"`
		}
		if err := json.Unmarshal(raw[:len(raw)-1], &msg); err != nil {
			continue
		}

		s.mu.Lock()
		s.calls = append(s.calls, cdpCallRecord{
			ID:        msg.ID,
			SessionID: msg.SessionID,
			Method:    msg.Method,
			Params:    msg.Params,
		})
		s.mu.Unlock()

		if s.refused(msg.ID, msg.SessionID, msg.Method) {
			continue
		}

		// Handle Fetch.continueRequest / Fetch.failRequest asynchronously so
		// paused navigations waiting on them can unblock.
		switch msg.Method {
		case "Fetch.continueRequest":
			reqID, _ := msg.Params["requestId"].(string)
			fetchMu.Lock()
			ch := pendingFetches[reqID]
			delete(pendingFetches, reqID)
			fetchMu.Unlock()
			if ch != nil {
				ch <- true
			}
			_ = s.sendJSON(map[string]any{"id": msg.ID, "sessionId": msg.SessionID, "result": map[string]any{}})
			continue

		case "Fetch.failRequest":
			reqID, _ := msg.Params["requestId"].(string)
			s.mu.Lock()
			s.failedRequests = append(s.failedRequests, reqID)
			s.mu.Unlock()
			fetchMu.Lock()
			ch := pendingFetches[reqID]
			delete(pendingFetches, reqID)
			fetchMu.Unlock()
			if ch != nil {
				ch <- false
			}
			_ = s.sendJSON(map[string]any{"id": msg.ID, "sessionId": msg.SessionID, "result": map[string]any{}})
			continue
		}

		go func() {
			if s.before != nil {
				s.before(msg.Method, msg.Params, func(step fakeFetchStep) {
					s.pauseAndAwaitFetch(msg.SessionID, step, &fetchMu, pendingFetches, &reqSeq)
				})
			}
			if s.answer != nil {
				params := maps.Clone(msg.Params)
				if params == nil {
					params = make(map[string]any)
				}
				params["session"] = msg.SessionID
				if res := s.answer(msg.Method, params); res != nil {
					_ = s.sendJSON(map[string]any{"id": msg.ID, "sessionId": msg.SessionID, "result": res})
					return
				}
			}
			s.dispatchCommand(msg.ID, msg.SessionID, msg.Method, msg.Params, &fetchMu, pendingFetches, &reqSeq)
		}()
	}
}

func (s *fakeCDPServer) pauseAndAwaitFetch(
	sessionID string,
	step fakeFetchStep,
	fetchMu *sync.Mutex,
	pending map[string]chan bool,
	reqSeq *int,
) bool {
	s.mu.Lock()
	enabled := s.fetchEnabled
	s.mu.Unlock()
	if !enabled {
		return true
	}

	fetchMu.Lock()
	*reqSeq++
	reqID := "req-" + strconv.Itoa(*reqSeq)
	ch := make(chan bool, 1)
	pending[reqID] = ch
	fetchMu.Unlock()

	rt := step.ResourceType
	if rt == "" {
		rt = "Document"
	}
	s.emitEvent(sessionID, "Fetch.requestPaused", map[string]any{
		"requestId":    reqID,
		"resourceType": rt,
		"frameId":      step.FrameID,
		"request": map[string]any{
			"url":    step.URL,
			"method": cmp.Or(step.Method, "GET"),
		},
	})
	return <-ch
}

// finishNavigation commits url and answers Page.navigate the way Chrome behind
// kode's egress proxy does. A change of only the #fragment stays in the
// document: no loader, response or load event. Otherwise the response reports
// the proxy's address, 127.0.0.1, whatever the site's is.
func (s *fakeCDPServer) finishNavigation(sessionID, url string, reply func(map[string]any)) {
	s.mu.Lock()
	document, _, _ := strings.Cut(s.urls[sessionID], "#")
	s.urls[sessionID] = url
	if s.currentTitle == "" && url != "about:blank" {
		s.currentTitle = "Welcome Page"
	}
	s.mu.Unlock()
	if next, _, fragment := strings.Cut(url, "#"); fragment && next == document {
		reply(map[string]any{"frameId": "frame-1"})
		return
	}
	if strings.HasPrefix(url, "http") {
		s.emitEvent(sessionID, "Network.responseReceived", map[string]any{
			"requestId": "navigation",
			"response":  map[string]any{"url": url, "status": 200, "remoteIPAddress": "127.0.0.1"},
		})
	}
	reply(map[string]any{"frameId": "frame-1", "loaderId": "loader-1"})
	s.mu.Lock()
	dialog, events := s.dialog, s.events
	s.mu.Unlock()
	if dialog != nil {
		s.emitEvent(sessionID, "Page.javascriptDialogOpening", dialog)
	}
	s.emitDocEvents(sessionID, url, events)
}

// navigateItself is what a click on a link does: the page asks for step and,
// when it may, goes there.
func (s *fakeCDPServer) navigateItself(sessionID string, step fakeFetchStep, fetchMu *sync.Mutex, pending map[string]chan bool, reqSeq *int) {
	if !s.pauseAndAwaitFetch(sessionID, step, fetchMu, pending, reqSeq) || !step.pageDocument() {
		return
	}
	if s.arrive != nil && !s.arrive(sessionID) {
		return
	}
	s.mu.Lock()
	s.urls[sessionID] = step.URL
	s.mu.Unlock()
	s.emitDocEvents(sessionID, step.URL, nil)
}

// targetAnswer is the reply about the tabs: the Nth one kode makes is page-N with
// session sess-N.
func (s *fakeCDPServer) targetAnswer(method string, params map[string]any) map[string]any {
	switch method {
	case "Target.getTargets":
		return map[string]any{"targetInfos": []map[string]any{{"targetId": "startup", "type": "page", "url": "about:blank"}}}
	case "Target.createBrowserContext":
		return map[string]any{"browserContextId": "profile-1"}
	case "Target.createTarget":
		id := s.countCalls(method)
		target := fmt.Sprintf("page-%d", id)
		// Chrome attaches kode to every new page and says so first.
		s.emitEvent("", "Target.attachedToTarget", map[string]any{
			"sessionId": fmt.Sprintf("auto-%d", id), "targetInfo": map[string]any{"targetId": target, "type": "page"},
		})
		return map[string]any{"targetId": target}
	}
	target, _ := params["targetId"].(string)
	return map[string]any{"sessionId": strings.Replace(target, "page-", "sess-", 1)}
}

func (s *fakeCDPServer) dispatchCommand(
	id int64,
	sessionID string,
	method string,
	params map[string]any,
	fetchMu *sync.Mutex,
	pending map[string]chan bool,
	reqSeq *int,
) {
	reply := func(res map[string]any) {
		env := map[string]any{"id": id, "result": res}
		if sessionID != "" {
			env["sessionId"] = sessionID
		}
		_ = s.sendJSON(env)
	}

	switch method {
	case "Browser.setDownloadBehavior":
		beh, _ := params["behavior"].(string)
		s.mu.Lock()
		s.downloadBehavior = beh
		s.mu.Unlock()
		reply(map[string]any{})

	case "Target.getTargets", "Target.createBrowserContext", "Target.createTarget", "Target.attachToTarget":
		reply(s.targetAnswer(method, params))

	case "Target.setAutoAttach":
		reply(map[string]any{})

	case "Fetch.enable":
		s.mu.Lock()
		s.fetchEnabled = true
		s.mu.Unlock()
		reply(map[string]any{})

	case "Page.enable", "Runtime.enable", "Log.enable", "Network.enable", "DOM.enable", "Accessibility.enable", "Page.setInterceptFileChooserDialog", "Page.setLifecycleEventsEnabled":
		reply(map[string]any{})

	case "Page.navigate":
		targetURL, _ := params["url"].(string)
		s.mu.Lock()
		chain := append([]fakeFetchStep{{URL: targetURL, ResourceType: "Document"}}, s.openFetchChain...)
		s.mu.Unlock()

		finalURL := targetURL
		for _, step := range chain {
			if !s.pauseAndAwaitFetch(sessionID, step, fetchMu, pending, reqSeq) {
				if step.pageDocument() {
					reply(map[string]any{
						"frameId":   "frame-1",
						"errorText": "net::ERR_BLOCKED_BY_CLIENT",
					})
					return
				}
				continue
			}
			if step.pageDocument() {
				finalURL = step.URL
			}
		}
		s.finishNavigation(sessionID, finalURL, reply)

	case "Page.getFrameTree":
		s.mu.Lock()
		u := cmp.Or(s.urls[sessionID], "about:blank")
		s.mu.Unlock()
		reply(map[string]any{
			"frameTree": map[string]any{
				"frame": map[string]any{
					"id":  "frame-1",
					"url": u,
				},
			},
		})

	case "Runtime.evaluate":
		expr, _ := params["expression"].(string)
		s.mu.Lock()
		title := s.currentTitle
		s.mu.Unlock()
		val := ""
		if strings.Contains(expr, "document.title") {
			val = title
		}
		reply(map[string]any{
			"result": map[string]any{
				"type":  "string",
				"value": val,
			},
		})

	case "Accessibility.getFullAXTree":
		s.mu.Lock()
		nodes := s.axNodes
		s.mu.Unlock()
		reply(map[string]any{"nodes": nodes})

	case "DOM.scrollIntoViewIfNeeded", "DOM.focus":
		reply(map[string]any{})

	case "DOM.resolveNode":
		var backendID int64
		if f, ok := params["backendNodeId"].(float64); ok {
			backendID = int64(f)
		}
		reply(map[string]any{
			"object": map[string]any{
				"objectId": fmt.Sprintf("obj-%d", backendID),
			},
		})

	case "Runtime.callFunctionOn":
		objID, _ := params["objectId"].(string)
		decl, _ := params["functionDeclaration"].(string)
		var backendID int64
		_, _ = fmt.Sscanf(objID, "obj-%d", &backendID)
		s.mu.Lock()
		href := s.boxHrefByNode[backendID]
		navStep, hasNav := s.clickTriggersNav[backendID]
		s.mu.Unlock()

		if strings.Contains(decl, "form[action]") {
			reply(map[string]any{
				"result": map[string]any{
					"type":  "string",
					"value": href,
				},
			})
			return
		}
		if hasNav && strings.Contains(decl, "this.click()") {
			s.navigateItself(sessionID, navStep, fetchMu, pending, reqSeq)
		}
		reply(map[string]any{
			"result": map[string]any{"type": "object", "value": map[string]any{}},
		})

	case "DOM.getBoxModel":
		var backendID int64
		if f, ok := params["backendNodeId"].(float64); ok {
			backendID = int64(f)
		}
		s.mu.Lock()
		navStep, hasNav := s.clickTriggersNav[backendID]
		s.mu.Unlock()
		reply(map[string]any{
			"model": map[string]any{"border": fakeBox, "content": fakeBox},
		})
		if hasNav {
			go s.navigateItself(sessionID, navStep, fetchMu, pending, reqSeq)
		}

	case "Input.dispatchMouseEvent", "Input.dispatchKeyEvent":
		reply(map[string]any{})

	case "Input.insertText":
		txt, _ := params["text"].(string)
		s.mu.Lock()
		s.typedTexts = append(s.typedTexts, txt)
		s.mu.Unlock()
		reply(map[string]any{})

	case "Page.captureScreenshot":
		s.mu.Lock()
		png := s.screenshotBytes
		s.mu.Unlock()
		reply(map[string]any{
			"data": base64.StdEncoding.EncodeToString(png),
		})

	case "Browser.close":
		reply(map[string]any{})

	default:
		reply(map[string]any{})
	}
}

var refLinePattern = regexp.MustCompile(`\[(e\d+)\]\s+([A-Za-z]+)\s+"([^"]*)"`)

func findRefForLabel(t *testing.T, snapshot, wantRole, wantLabel string) string {
	t.Helper()
	for _, m := range refLinePattern.FindAllStringSubmatch(snapshot, -1) {
		if strings.EqualFold(m[2], wantRole) && strings.Contains(m[3], wantLabel) {
			return m[1]
		}
	}
	t.Fatalf("could not find [%s %q] ref in snapshot:\n%s", wantRole, wantLabel, snapshot)
	return ""
}
