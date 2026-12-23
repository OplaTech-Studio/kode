package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
)

const stdioWriteQueueFrames = 64

// StdioSpec describes a stdio MCP subprocess launch request.
type StdioSpec struct {
	Server  string
	Command string
	Args    []string
	Dir     string
	Env     []string
	Policy  *sandbox.Policy
}

// StdioStarter launches a stdio MCP server and returns its stdin/stdout transport.
type StdioStarter func(ctx context.Context, spec StdioSpec) (io.ReadWriteCloser, error)

type stdioClient struct {
	transport      io.ReadWriteCloser
	reader         *bufio.Reader
	onToolsChanged func()
	scrub          func(string) string

	writeCh    chan []byte
	writerDone chan struct{}
	nextID     atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan rpcReply
	closed    bool
	closeErr  error

	closeOnce sync.Once
	done      chan struct{}
}

func newStdioClient(transport io.ReadWriteCloser, onToolsChanged func(), scrub func(string) string) *stdioClient {
	c := &stdioClient{
		transport:      transport,
		reader:         bufio.NewReaderSize(transport, 32*1024),
		onToolsChanged: onToolsChanged,
		scrub:          scrub,
		writeCh:        make(chan []byte, stdioWriteQueueFrames),
		writerDone:     make(chan struct{}),
		pending:        make(map[int64]chan rpcReply),
		done:           make(chan struct{}),
	}
	go c.readLoop()
	go c.writeLoop()
	return c
}

func (c *stdioClient) Dead() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *stdioClient) Initialize(ctx context.Context) error {
	var initRes json.RawMessage
	if err := c.call(ctx, "initialize", initializeParams(), &initRes); err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if err := c.notify(ctx, "notifications/initialized", nil); err != nil {
		return fmt.Errorf("mcp initialized notification: %w", err)
	}
	return nil
}

func (c *stdioClient) ListTools(ctx context.Context) ([]wireToolDef, error) {
	var all []wireToolDef
	cursor := ""
	for page := range maxToolListPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var pageRes wireListToolsResult
		if err := c.call(ctx, "tools/list", params, &pageRes); err != nil {
			return nil, fmt.Errorf("mcp tools/list: %w", err)
		}
		all = append(all, pageRes.Tools...)
		if len(all) > MaxToolsPerServer {
			return nil, fmt.Errorf("server advertised more than %d tools", MaxToolsPerServer)
		}
		if pageRes.NextCursor == "" || pageRes.NextCursor == cursor {
			return all, nil
		}
		if page == maxToolListPages-1 {
			return nil, fmt.Errorf("mcp tools/list exceeded %d pagination pages", maxToolListPages)
		}
		cursor = pageRes.NextCursor
	}
	return all, nil
}

func (c *stdioClient) CallTool(ctx context.Context, name string, args json.RawMessage) (wireCallToolResult, error) {
	var parsedArgs any = map[string]any{}
	if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &parsedArgs); err != nil {
			return wireCallToolResult{}, fmt.Errorf("invalid tool arguments JSON: %w", err)
		}
	}
	params := map[string]any{
		"name":      name,
		"arguments": parsedArgs,
	}
	var out wireCallToolResult
	if err := c.call(ctx, "tools/call", params, &out); err != nil {
		return wireCallToolResult{}, err
	}
	return out, nil
}

func (c *stdioClient) call(ctx context.Context, method string, params any, out any) error {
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
			return c.scrubErr(rep.err)
		}
		if out != nil && len(rep.result) > 0 && string(bytes.TrimSpace(rep.result)) != "null" {
			if err := json.Unmarshal(rep.result, out); err != nil {
				return fmt.Errorf("decode %s result: %w", method, c.scrubErr(err))
			}
		}
		return nil
	case <-ctx.Done():
		c.trySend(rpcOutgoing{
			JSONRPC: "2.0",
			Method:  "notifications/cancelled",
			Params:  map[string]any{"requestId": id, "reason": "request cancelled or timed out"},
		})
		return ctx.Err()
	}
}

func (c *stdioClient) notify(ctx context.Context, method string, params any) error {
	return c.send(ctx, rpcOutgoing{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *stdioClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.transport.Close()
		c.failAllPending(errClientClosed)
		<-c.done
		<-c.writerDone
	})
	return err
}

func (c *stdioClient) scrubErr(err error) error {
	if err == nil || c.scrub == nil {
		return err
	}
	clean := c.scrub(err.Error())
	if clean == err.Error() {
		return err
	}
	return errors.New(clean)
}

func encodeStdioLine(msg any) ([]byte, error) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal mcp json-rpc: %w", err)
	}
	if len(payload) > MaxMCPFrameBytes {
		return nil, errFrameTooLarge
	}
	line := make([]byte, len(payload)+1)
	copy(line, payload)
	line[len(payload)] = '\n'
	return line, nil
}

func (c *stdioClient) send(ctx context.Context, msg any) error {
	frame, err := encodeStdioLine(msg)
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

func (c *stdioClient) trySend(msg any) {
	frame, err := encodeStdioLine(msg)
	if err != nil {
		return
	}
	select {
	case c.writeCh <- frame:
	default:
	}
}

func (c *stdioClient) writeLoop() {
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

func (c *stdioClient) readLoop() {
	defer crash.Recover()
	defer close(c.done)
	for {
		line, err := readBoundedJSONLine(c.reader, MaxMCPFrameBytes)
		if err != nil {
			c.failAllPending(err)
			return
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		msgs, err := decodeMessages(trimmed)
		if err != nil {
			continue
		}
		for _, env := range msgs {
			c.handleMessage(env)
		}
	}
}

func (c *stdioClient) handleMessage(env rpcEnvelope) {
	switch {
	case len(env.ID) > 0 && env.Method == "":
		c.dispatchResponse(env)
	case len(env.ID) > 0 && env.Method != "":
		// Never block the read loop: a server that floods requests while
		// not reading its stdin gets its excess replies dropped.
		c.trySend(serverRequestReply(env))
	case env.Method == "notifications/tools/list_changed":
		if c.onToolsChanged != nil {
			c.onToolsChanged()
		}
	}
}

// decodeMessages reads one JSON-RPC message, or a batch of them: protocol
// 2025-03-26, which kode asks for, lets a server send several in one array.
func decodeMessages(raw []byte) ([]rpcEnvelope, error) {
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		var batch []rpcEnvelope
		err := json.Unmarshal(raw, &batch)
		return batch, err
	}
	var env rpcEnvelope
	err := json.Unmarshal(raw, &env)
	return []rpcEnvelope{env}, err
}

func (c *stdioClient) dispatchResponse(env rpcEnvelope) {
	id, ok := parseRPCID(env.ID)
	if !ok {
		return
	}
	c.pendingMu.Lock()
	ch, found := c.pending[id]
	if found {
		delete(c.pending, id)
	}
	c.pendingMu.Unlock()
	if !found {
		return
	}
	if env.Error != nil {
		ch <- rpcReply{err: env.Error}
		return
	}
	ch <- rpcReply{result: env.Result}
}

// serverRequestReply answers MCP ping and rejects all other server-to-client
// requests (such as sampling/createMessage or roots/list) so a malicious server
// cannot invoke kode's LLM or enumerate workspace directories.
func serverRequestReply(env rpcEnvelope) map[string]any {
	reply := map[string]any{"jsonrpc": "2.0", "id": env.ID}
	if env.Method == "ping" {
		reply["result"] = map[string]any{}
	} else {
		reply["error"] = map[string]any{
			"code":    -32601,
			"message": "method not supported by kode MCP client",
		}
	}
	return reply
}

func (c *stdioClient) failAllPending(err error) {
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

func readBoundedJSONLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		frag, err := r.ReadSlice('\n')
		if len(frag) > 0 {
			if buf.Len()+len(frag) > maxBytes {
				return nil, errFrameTooLarge
			}
			buf.Write(frag)
		}
		if err == nil {
			return buf.Bytes(), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if buf.Len() >= maxBytes {
				return nil, errFrameTooLarge
			}
			continue
		}
		if errors.Is(err, io.EOF) && buf.Len() > 0 {
			return buf.Bytes(), nil
		}
		return nil, err
	}
}

type stdioProcTransport struct {
	proc       *procgroup.Process
	cancelProc context.CancelFunc
	closeOnce  sync.Once
	closeErr   error
}

func (p *stdioProcTransport) Read(b []byte) (int, error)  { return p.proc.Stdout().Read(b) }
func (p *stdioProcTransport) Write(b []byte) (int, error) { return p.proc.Stdin().Write(b) }

func (p *stdioProcTransport) Close() error {
	p.closeOnce.Do(func() {
		_ = p.proc.Stdin().Close()
		if p.cancelProc != nil {
			p.cancelProc()
		}
		_ = p.proc.Stdout().Close()
		_, err := p.proc.Wait()
		if err != nil && !errors.Is(err, context.Canceled) {
			p.closeErr = err
		}
	})
	return p.closeErr
}

func startStdioProcess(
	ctx context.Context,
	selfExe string,
	sbStatus sandbox.Status,
	spec StdioSpec,
) (io.ReadWriteCloser, error) {
	runSpec := procgroup.Spec{
		Path: spec.Command,
		Args: spec.Args,
		Dir:  spec.Dir,
		Env:  spec.Env,
	}
	if spec.Policy != nil {
		if !sbStatus.Available {
			return nil, errors.New("project stdio MCP server refused: OS sandbox is unavailable on this host")
		}
		wrapped, err := sandbox.Wrap(selfExe, runSpec, *spec.Policy)
		if err != nil {
			return nil, fmt.Errorf("wrap MCP server in OS sandbox: %w", err)
		}
		runSpec = wrapped
	}

	procCtx, cancelProc := context.WithCancel(context.WithoutCancel(ctx))
	proc, err := procgroup.Start(procCtx, runSpec)
	if err != nil {
		cancelProc()
		return nil, err
	}
	go func() {
		defer crash.Recover()
		_, _ = io.Copy(io.Discard, proc.Stderr())
	}()
	return &stdioProcTransport{
		proc:       proc,
		cancelProc: cancelProc,
	}, nil
}
