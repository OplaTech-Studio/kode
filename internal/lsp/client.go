// Package lsp implements kode's opportunistic stdio JSON-RPC 2.0 Language Server
// Protocol client, post-hook diagnostics synchronization, lsp_query tool, and /lsp status.
package lsp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
	"github.com/OplaTech-Studio/kode/internal/crash"
)

const (
	maxLSPFrameBytes = 8 << 20 // 8 MiB per JSON-RPC payload
	maxHeaderLines   = 24
	maxHeaderLineLen = 4096
	defaultCallWait  = 10 * time.Second
	defaultDiagWait  = 1500 * time.Millisecond
	// writeQueueFrames bounds frames waiting for the writer goroutine. A server
	// that stops reading stdin fills it, and senders then give up with their ctx.
	writeQueueFrames = 64
)

var errClientClosed = errors.New("lsp client is closed")

// Position is a 0-based line and UTF-16 character offset in a text document.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range spans [Start, End) in a text document.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Location points to a range inside a target URI.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// Diagnostic represents one compiler or typechecker issue from publishDiagnostics.
type Diagnostic struct {
	Range    Range  `json:"range"`
	Severity int    `json:"severity"` // 1=Error, 2=Warning, 3=Information, 4=Hint
	Source   string `json:"source,omitempty"`
	// Code and Data go back to the server when it is asked for a fix.
	Code    json.RawMessage `json:"code,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Message string          `json:"message"`
}

type diagSnapshot struct {
	seq         uint64
	version     int // 0 when the server published without a version
	diagnostics []Diagnostic
}

// docTicket names the content last sent for a document: its version and the
// diagnostics sequence number of that URI at the moment it was queued.
type docTicket struct {
	version int
	seq     uint64
}

type docState struct {
	ticket docTicket
	hash   [32]byte
	synced bool // false after a failed send, so the next sync resends
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcOutgoing struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Method  string `json:"method,omitempty"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("lsp rpc error %d: %s", e.Code, e.Message)
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

// Client multiplexes JSON-RPC 2.0 requests, server-initiated callbacks, and
// publishDiagnostics notifications over a single stdio stream. Only the writer
// goroutine writes to the stream, so a server that stops reading blocks that
// goroutine and never a caller: callers queue frames and give up with their ctx.
type Client struct {
	transport io.ReadWriteCloser
	reader    *bufio.Reader

	writeCh    chan []byte
	writerDone chan struct{}
	nextID     atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan rpcReply
	closed    bool
	closeErr  error

	// syncMu covers a document's version bump and the queueing of its frame,
	// so didOpen/didChange reach the server in version order.
	syncMu   sync.Mutex
	docs     map[string]*docState
	openDocs atomic.Int32

	// disk is every file of the server's language as the server last heard of
	// it; only Manager.syncDisk touches it, one call at a time.
	disk map[string]codeindex.FileStamp

	diagMu     sync.Mutex
	diagsByURI map[string]diagSnapshot
	diagNotify chan struct{}

	closeOnce sync.Once
	done      chan struct{}
}

// NewClient wraps transport and starts its frame reader and writer goroutines.
func NewClient(transport io.ReadWriteCloser) *Client {
	c := &Client{
		transport:  transport,
		reader:     bufio.NewReaderSize(transport, 32*1024),
		writeCh:    make(chan []byte, writeQueueFrames),
		writerDone: make(chan struct{}),
		pending:    make(map[int64]chan rpcReply),
		docs:       make(map[string]*docState),
		diagsByURI: make(map[string]diagSnapshot),
		diagNotify: make(chan struct{}),
		done:       make(chan struct{}),
	}
	go c.readLoop()
	go c.writeLoop()
	return c
}

// Dead reports whether the underlying JSON-RPC stream has terminated.
func (c *Client) Dead() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// OpenDocumentCount returns the number of workspace documents currently opened on this server.
func (c *Client) OpenDocumentCount() int {
	return int(c.openDocs.Load())
}

// Initialize performs the LSP initialize handshake followed by the initialized
// notification. initOptions, when non-nil, is sent as initializationOptions.
func (c *Client) Initialize(ctx context.Context, rootURI, workspaceName string, initOptions any) error {
	params := map[string]any{
		"processId": os.Getpid(),
		"rootUri":   rootURI,
		"workspaceFolders": []map[string]any{
			{"uri": rootURI, "name": workspaceName},
		},
		"capabilities": map[string]any{
			"workspace": map[string]any{
				"configuration": true,
				"symbol":        map[string]any{},
				"workspaceEdit": map[string]any{"documentChanges": true},
			},
			"textDocument": map[string]any{
				"synchronization": map[string]any{
					"dynamicRegistration": false,
					"didSave":             true,
				},
				"publishDiagnostics": map[string]any{
					"versionSupport": true,
				},
				"definition": map[string]any{
					"linkSupport": true,
				},
				"references":     map[string]any{},
				"implementation": map[string]any{"linkSupport": true},
				"hover":          map[string]any{"contentFormat": []string{"plaintext", "markdown"}},
				"callHierarchy":  map[string]any{},
				"rename":         map[string]any{},
				"codeAction": map[string]any{
					"codeActionLiteralSupport": map[string]any{"codeActionKind": map[string]any{
						"valueSet": []string{"", "quickfix", "refactor", "refactor.extract", "refactor.inline", "refactor.rewrite", "source", "source.organizeImports"},
					}},
					"dataSupport":     true,
					"disabledSupport": true,
					"resolveSupport":  map[string]any{"properties": []string{"edit"}},
				},
				"documentSymbol": map[string]any{"hierarchicalDocumentSymbolSupport": true},
			},
		},
	}
	if initOptions != nil {
		params["initializationOptions"] = initOptions
	}
	var initResult json.RawMessage
	if err := c.Call(ctx, "initialize", params, &initResult); err != nil {
		return fmt.Errorf("lsp initialize: %w", err)
	}
	return c.Notify(ctx, "initialized", map[string]any{})
}

// syncDocument sends didOpen on first sight of uri, or a full-content didChange
// when content differs from what the server last received. It returns the
// ticket of the content the server now has and whether a frame was sent.
func (c *Client) syncDocument(ctx context.Context, uri, languageID, content string) (docTicket, bool, error) {
	normURI := normalizeURIKey(uri)
	hash := sha256.Sum256([]byte(content))

	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	doc, opened := c.docs[normURI]
	if opened && doc.synced && doc.hash == hash {
		return doc.ticket, false, nil
	}
	next := docTicket{version: 1, seq: c.currentDiagSeq(normURI)}
	var msg rpcOutgoing
	if !opened {
		msg = notification("textDocument/didOpen", map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": languageID,
				"version":    next.version,
				"text":       content,
			},
		})
	} else {
		next.version = doc.ticket.version + 1
		msg = notification("textDocument/didChange", map[string]any{
			"textDocument": map[string]any{
				"uri":     uri,
				"version": next.version,
			},
			"contentChanges": []map[string]any{
				{"text": content},
			},
		})
	}
	if err := c.send(ctx, msg); err != nil {
		if opened {
			// The version is spent; a later sync resends the full content as version+1.
			doc.ticket.version = next.version
			doc.synced = false
		}
		return docTicket{}, false, err
	}
	if !opened {
		doc = &docState{}
		c.docs[normURI] = doc
		c.openDocs.Add(1)
	}
	doc.ticket, doc.hash, doc.synced = next, hash, true
	return next, true, nil
}

// closeDocument sends didClose for an open document whose file is gone.
func (c *Client) closeDocument(ctx context.Context, uri string) error {
	normURI := normalizeURIKey(uri)
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if c.docs[normURI] == nil {
		return nil
	}
	err := c.Notify(ctx, "textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}})
	if err == nil {
		delete(c.docs, normURI)
		c.openDocs.Add(-1)
	}
	return err
}

// isOpen reports whether the server has uri open.
func (c *Client) isOpen(uri string) bool {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	return c.docs[normalizeURIKey(uri)] != nil
}

// resendAll makes the next sync of every document send it again: when one file
// changed, the diagnostics held for the others may no longer be true, and a
// server publishes them again for a new version.
func (c *Client) resendAll() {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	for _, doc := range c.docs {
		doc.synced = false
	}
}

// waitDiagnostics blocks until diagnostics for the content named by t arrive,
// or until waitTimeout / ctx expires; ok is false when they did not arrive.
//
// A versioned publish counts when its version is at least t.version. A server
// that publishes without a version is trusted by order instead: a publish
// counts when it arrived after the frame was queued. That cannot tell apart a
// late publish for the previous content that lands between queueing and the
// server reading the change, so unversioned servers may rarely show one stale set.
func (c *Client) waitDiagnostics(ctx context.Context, uri string, t docTicket, waitTimeout time.Duration) ([]Diagnostic, bool) {
	normURI := normalizeURIKey(uri)
	if waitTimeout <= 0 {
		waitTimeout = defaultDiagWait
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()

	for {
		c.diagMu.Lock()
		snap := c.diagsByURI[normURI]
		ch := c.diagNotify
		c.diagMu.Unlock()

		if snapshotCovers(snap, t) {
			return slices.Clone(snap.diagnostics), true
		}
		select {
		case <-ch:
		case <-c.done:
			return nil, false
		case <-timer.C:
			return nil, false
		case <-ctx.Done():
			return nil, false
		}
	}
}

func snapshotCovers(snap diagSnapshot, t docTicket) bool {
	if snap.seq == 0 {
		return false
	}
	if snap.version != 0 {
		return snap.version >= t.version
	}
	return snap.seq > t.seq
}

// locations sends a request whose answer is null, one Location, a list of them
// or a list of LocationLinks.
func (c *Client) locations(ctx context.Context, method string, params any) ([]Location, error) {
	var raw json.RawMessage
	if err := c.Call(ctx, method, params, &raw); err != nil {
		return nil, err
	}
	return decodeLocationsOrLinks(raw)
}

// Call sends a JSON-RPC 2.0 request and awaits its matching response. When ctx
// ends first, the server is told to stop working on it with $/cancelRequest.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	replyCh := make(chan rpcReply, 1)

	c.pendingMu.Lock()
	if c.closed {
		err := c.closeErr
		c.pendingMu.Unlock()
		if err == nil {
			err = errClientClosed
		}
		return err
	}
	c.pending[id] = replyCh
	c.pendingMu.Unlock()

	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}()

	if err := c.send(ctx, rpcOutgoing{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
		return err
	}

	select {
	case rep := <-replyCh:
		if rep.err != nil {
			return rep.err
		}
		if out != nil && len(rep.result) > 0 && string(rep.result) != "null" {
			if err := json.Unmarshal(rep.result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.trySend(notification("$/cancelRequest", map[string]any{"id": id}))
		return ctx.Err()
	}
}

// Notify sends a one-way JSON-RPC 2.0 notification (no id).
func (c *Client) Notify(ctx context.Context, method string, params any) error {
	return c.send(ctx, notification(method, params))
}

// Close closes the transport, wakes any blocked callers, and waits for the
// reader and writer goroutines.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.transport.Close()
		c.failAllPending(errClientClosed)
		<-c.done
		<-c.writerDone
	})
	return err
}

func (c *Client) currentDiagSeq(normURI string) uint64 {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	return c.diagsByURI[normURI].seq
}

func notification(method string, params any) rpcOutgoing {
	return rpcOutgoing{JSONRPC: "2.0", Method: method, Params: params}
}

func encodeFrame(msg any) ([]byte, error) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal lsp json-rpc: %w", err)
	}
	if len(payload) > maxLSPFrameBytes {
		return nil, fmt.Errorf("lsp frame exceeds %d MiB limit", maxLSPFrameBytes>>20)
	}
	frame := make([]byte, 0, len(payload)+32)
	frame = fmt.Appendf(frame, "Content-Length: %d\r\n\r\n", len(payload))
	return append(frame, payload...), nil
}

// send queues msg for the writer goroutine, giving up when ctx ends or the
// stream is gone.
func (c *Client) send(ctx context.Context, msg any) error {
	frame, err := encodeFrame(msg)
	if err != nil {
		return err
	}
	select {
	case c.writeCh <- frame:
		return nil
	case <-c.writerDone:
		return errClientClosed
	case <-c.done:
		return errClientClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// trySend queues msg only if the queue has room; it never blocks.
func (c *Client) trySend(msg any) {
	frame, err := encodeFrame(msg)
	if err != nil {
		return
	}
	select {
	case c.writeCh <- frame:
	default:
	}
}

func (c *Client) writeLoop() {
	defer crash.Recover()
	defer close(c.writerDone)
	for {
		select {
		case frame := <-c.writeCh:
			if _, err := c.transport.Write(frame); err != nil {
				// A peer that takes no more requests is gone: ending the
				// stream fails every waiting call and marks the client dead.
				_ = c.transport.Close()
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *Client) readLoop() {
	defer crash.Recover()
	defer close(c.done)
	for {
		payload, err := readOneLSPFrame(c.reader)
		if err != nil {
			c.failAllPending(err)
			return
		}
		var env rpcEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			continue
		}

		switch {
		case len(env.ID) > 0 && env.Method == "":
			c.dispatchResponse(env)
		case len(env.ID) > 0 && env.Method != "":
			// Replies go through the write queue; a full queue must not stall reading.
			go c.handleServerRequest(env)
		case env.Method == "textDocument/publishDiagnostics":
			c.handlePublishDiagnostics(env.Params)
		}
	}
}

func (c *Client) dispatchResponse(env rpcEnvelope) {
	var id int64
	if err := json.Unmarshal(env.ID, &id); err != nil {
		return
	}
	c.pendingMu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	if !ok {
		return
	}
	if env.Error != nil {
		ch <- rpcReply{err: env.Error}
		return
	}
	ch <- rpcReply{result: env.Result}
}

// handleServerRequest replies immediately to server-to-client requests such as
// workspace/configuration or client/registerCapability so language servers
// (gopls, pyright, vtsls) never stall waiting on the client.
func (c *Client) handleServerRequest(env rpcEnvelope) {
	defer crash.Recover()
	reply := map[string]any{"jsonrpc": "2.0", "id": env.ID}
	switch env.Method {
	case "workspace/configuration":
		var p struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(env.Params, &p)
		reply["result"] = make([]any, len(p.Items))
	case "client/registerCapability", "client/unregisterCapability", "window/workDoneProgress/create":
		reply["result"] = nil
	default:
		reply["error"] = map[string]any{
			"code":    -32601,
			"message": "method not supported by kode client",
		}
	}
	frame, err := encodeFrame(reply)
	if err != nil {
		return
	}
	select {
	case c.writeCh <- frame:
	case <-c.writerDone:
	case <-c.done:
	}
}

func (c *Client) handlePublishDiagnostics(rawParams json.RawMessage) {
	var p struct {
		URI         string       `json:"uri"`
		Version     int          `json:"version"`
		Diagnostics []Diagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(rawParams, &p); err != nil || p.URI == "" {
		return
	}
	normURI := normalizeURIKey(p.URI)

	c.diagMu.Lock()
	prev := c.diagsByURI[normURI]
	c.diagsByURI[normURI] = diagSnapshot{
		seq:         prev.seq + 1,
		version:     p.Version,
		diagnostics: p.Diagnostics,
	}
	oldCh := c.diagNotify
	c.diagNotify = make(chan struct{})
	c.diagMu.Unlock()

	close(oldCh)
}
func (c *Client) failAllPending(err error) {
	c.pendingMu.Lock()
	c.closed = true
	if c.closeErr == nil {
		c.closeErr = err
	}
	pending := c.pending
	c.pending = make(map[int64]chan rpcReply)
	c.pendingMu.Unlock()

	for _, ch := range pending {
		ch <- rpcReply{err: err}
	}
}

func readOneLSPFrame(r *bufio.Reader) ([]byte, error) {
	contentLen := -1
	terminated := false
	for range maxHeaderLines {
		line, err := r.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				return nil, errors.New("lsp header line exceeds buffer limit")
			}
			return nil, err
		}
		if len(line) > maxHeaderLineLen {
			return nil, errors.New("lsp header line too long")
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			if contentLen >= 0 {
				terminated = true
				break
			}
			continue
		}
		if after, ok := strings.CutPrefix(strings.ToLower(trimmed), "content-length:"); ok {
			n, convErr := strconv.Atoi(strings.TrimSpace(after))
			if convErr != nil || n < 0 || n > maxLSPFrameBytes {
				return nil, fmt.Errorf("invalid lsp Content-Length %q", after)
			}
			contentLen = n
		}
	}
	if contentLen < 0 {
		return nil, errors.New("missing lsp Content-Length header")
	}
	if !terminated {
		return nil, errors.New("lsp header does not end with a blank line")
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func decodeLocationsOrLinks(raw json.RawMessage) ([]Location, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	if trimmed[0] == '{' {
		var single Location
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, err
		}
		if single.URI == "" {
			return nil, nil
		}
		return []Location{single}, nil
	}
	if trimmed[0] != '[' {
		return nil, nil
	}

	var items []struct {
		URI                  string `json:"uri"`
		Range                Range  `json:"range"`
		TargetURI            string `json:"targetUri"`
		TargetSelectionRange *Range `json:"targetSelectionRange"`
		TargetRange          *Range `json:"targetRange"`
	}
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	out := make([]Location, 0, len(items))
	for _, it := range items {
		switch {
		case it.URI != "":
			out = append(out, Location{URI: it.URI, Range: it.Range})
		case it.TargetURI != "":
			rng := Range{}
			if it.TargetSelectionRange != nil {
				rng = *it.TargetSelectionRange
			} else if it.TargetRange != nil {
				rng = *it.TargetRange
			}
			out = append(out, Location{URI: it.TargetURI, Range: rng})
		}
	}
	return out, nil
}

// FileURI converts an absolute filesystem path into an RFC 8089 file:// URI.
func FileURI(absPath string) string {
	u := url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(absPath),
	}
	return u.String()
}

// URIToPath extracts the local OS filesystem path from a file:// URI.
func URIToPath(rawURI string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || !strings.EqualFold(u.Scheme, "file") || u.Path == "" {
		return "", false
	}
	return filepath.FromSlash(u.Path), true
}

func normalizeURIKey(rawURI string) string {
	if p, ok := URIToPath(rawURI); ok {
		return FileURI(filepath.Clean(p))
	}
	return strings.TrimSpace(rawURI)
}
