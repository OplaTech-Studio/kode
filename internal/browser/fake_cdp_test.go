package browser_test

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testWSGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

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

type rawServerFrame struct {
	fin     bool
	rsv     byte
	opcode  byte
	masked  bool
	payload []byte
}

// acceptTestWS performs a server-side RFC 6455 handshake over conn.
func acceptTestWS(conn net.Conn) (*bufio.Reader, error) {
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return nil, err
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	sum := sha1.Sum([]byte(key + testWSGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := io.WriteString(conn, resp); err != nil {
		return nil, err
	}
	return br, nil
}

func readClientFrame(br *bufio.Reader) (rawServerFrame, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return rawServerFrame{}, err
	}
	f := rawServerFrame{
		fin:    hdr[0]&0x80 != 0,
		rsv:    hdr[0] & 0x70,
		opcode: hdr[0] & 0x0f,
		masked: hdr[1]&0x80 != 0,
	}
	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return rawServerFrame{}, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return rawServerFrame{}, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var maskKey [4]byte
	if f.masked {
		if _, err := io.ReadFull(br, maskKey[:]); err != nil {
			return rawServerFrame{}, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return rawServerFrame{}, err
	}
	if f.masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	f.payload = payload
	return f, nil
}

func writeServerFrame(w io.Writer, fin bool, rsv, opcode byte, payload []byte) error {
	var hdr []byte
	b0 := (opcode & 0x0f) | (rsv & 0x70)
	if fin {
		b0 |= 0x80
	}
	n := len(payload)
	switch {
	case n <= 125:
		hdr = []byte{b0, byte(n)}
	case n <= 65535:
		hdr = []byte{b0, 126, byte(n >> 8), byte(n)}
	default:
		hdr = make([]byte, 10)
		hdr[0] = b0
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

type cdpCallRecord struct {
	ID        int64
	SessionID string
	Method    string
	Params    map[string]any
}

type fakeFetchStep struct {
	URL          string
	ResourceType string
}

type fakeCDPServer struct {
	ln   net.Listener
	port int

	mu               sync.Mutex
	calls            []cdpCallRecord
	downloadBehavior string
	fetchEnabled     bool
	currentURL       string
	currentTitle     string
	axNodes          []map[string]any
	boxHrefByNode    map[int64]string
	clickTriggersNav map[int64]fakeFetchStep
	openFetchChain   []fakeFetchStep
	failedRequests   []string
	typedTexts       []string
	screenshotBytes  []byte

	writeMu sync.Mutex
	activeW net.Conn
}

func newFakeCDPServer(t *testing.T) *fakeCDPServer {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen 127.0.0.1:0: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	s := &fakeCDPServer{
		ln:               ln,
		port:             port,
		currentURL:       "about:blank",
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
	t.Cleanup(func() { _ = ln.Close() })
	go s.serve()
	return s
}

func (s *fakeCDPServer) writeDevToolsActivePort(profileDir string) error {
	content := fmt.Sprintf("%d\n/devtools/browser/fake-browser-id\n", s.port)
	return os.WriteFile(filepath.Join(profileDir, "DevToolsActivePort"), []byte(content), 0o600)
}

func (s *fakeCDPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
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
	return writeServerFrame(s.activeW, true, 0, 0x1, raw)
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

func (s *fakeCDPServer) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	br, err := acceptTestWS(conn)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	s.activeW = conn
	s.writeMu.Unlock()

	pendingFetches := make(map[string]chan bool)
	var fetchMu sync.Mutex
	reqSeq := 0

	for {
		fr, err := readClientFrame(br)
		if err != nil {
			return
		}
		if !fr.masked {
			// RFC 6455 requires client frames to be masked.
			_ = writeServerFrame(conn, true, 0, 0x8, nil)
			return
		}
		switch fr.opcode {
		case 0x8:
			_ = writeServerFrame(conn, true, 0, 0x8, nil)
			return
		case 0x9:
			_ = writeServerFrame(conn, true, 0, 0xA, fr.payload)
			continue
		case 0x1:
		default:
			continue
		}

		var msg struct {
			ID        int64          `json:"id"`
			SessionID string         `json:"sessionId"`
			Method    string         `json:"method"`
			Params    map[string]any `json:"params"`
		}
		if err := json.Unmarshal(fr.payload, &msg); err != nil {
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

		go s.dispatchCommand(msg.ID, msg.SessionID, msg.Method, msg.Params, &fetchMu, pendingFetches, &reqSeq)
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
		"request": map[string]any{
			"url":    step.URL,
			"method": "GET",
		},
	})
	return <-ch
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

	case "Target.getTargets":
		reply(map[string]any{
			"targetInfos": []map[string]any{
				{
					"targetId":         "page-1",
					"type":             "page",
					"title":            "",
					"url":              "about:blank",
					"attached":         false,
					"browserContextId": "ctx-incog",
				},
			},
		})

	case "Target.createTarget":
		reply(map[string]any{"targetId": "page-1"})

	case "Target.attachToTarget":
		reply(map[string]any{"sessionId": "sess-1"})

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
				if step.ResourceType == "" || step.ResourceType == "Document" {
					reply(map[string]any{
						"frameId":   "frame-1",
						"errorText": "net::ERR_BLOCKED_BY_CLIENT",
					})
					return
				}
				continue
			}
			if step.ResourceType == "" || step.ResourceType == "Document" {
				finalURL = step.URL
			}
		}
		s.mu.Lock()
		s.currentURL = finalURL
		if s.currentTitle == "" && finalURL != "about:blank" {
			s.currentTitle = "Welcome Page"
		}
		s.mu.Unlock()
		reply(map[string]any{"frameId": "frame-1"})
		s.emitEvent(sessionID, "Page.loadEventFired", map[string]any{"timestamp": 1.0})

	case "Page.getFrameTree":
		s.mu.Lock()
		u := s.currentURL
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
		u := s.currentURL
		title := s.currentTitle
		s.mu.Unlock()
		val := any("")
		switch {
		case strings.Contains(expr, "document.title") && strings.Contains(expr, "location.href"):
			raw, _ := json.Marshal(map[string]string{"title": title, "url": u})
			val = string(raw)
		case strings.Contains(expr, "document.title"):
			val = title
		case strings.Contains(expr, "location.href"):
			val = u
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

		if strings.Contains(decl, "href") || strings.Contains(decl, "action") {
			reply(map[string]any{
				"result": map[string]any{
					"type":  "string",
					"value": href,
				},
			})
			return
		}
		if hasNav {
			if s.pauseAndAwaitFetch(sessionID, navStep, fetchMu, pending, reqSeq) {
				s.mu.Lock()
				if navStep.ResourceType == "" || navStep.ResourceType == "Document" {
					s.currentURL = navStep.URL
				}
				s.mu.Unlock()
			}
		}
		reply(map[string]any{
			"result": map[string]any{"type": "undefined"},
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
			"model": map[string]any{
				"border": []float64{10, 10, 50, 10, 50, 30, 10, 30},
			},
		})
		if hasNav {
			go func() {
				if s.pauseAndAwaitFetch(sessionID, navStep, fetchMu, pending, reqSeq) {
					s.mu.Lock()
					if navStep.ResourceType == "" || navStep.ResourceType == "Document" {
						s.currentURL = navStep.URL
					}
					s.mu.Unlock()
				}
			}()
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
