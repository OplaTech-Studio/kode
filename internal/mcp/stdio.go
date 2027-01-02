package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/jsonrpc"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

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
	transport io.ReadWriteCloser
	reader    *bufio.Reader
	onChanged func()
	scrub     func(string) string
	// Conn owns the write queue and the calls waiting for an answer.
	*jsonrpc.Conn[rpcReply]
	nextID atomic.Int64
	noise  atomic.Pointer[string] // the first line that was no message
	heard  atomic.Bool            // a message came

	closeOnce sync.Once
}

// noisePatience is how long a server that has printed other text may take until its first
// message: some greet on stdout before they answer, others never speak MCP at all.
const noisePatience = 5 * time.Second

var errOnlyNoise = errors.New("the server prints text that is no MCP message")

// newStdioClient speaks with the server behind transport. When its first line is no message,
// it is given up after patience, or never when that is 0.
func newStdioClient(transport io.ReadWriteCloser, onChanged func(), scrub func(string) string, patience time.Duration) *stdioClient {
	c := &stdioClient{
		transport: transport,
		reader:    bufio.NewReaderSize(transport, 32*1024),
		onChanged: onChanged,
		scrub:     scrub,
		Conn: jsonrpc.NewConn[rpcReply](transport, encodeStdioLine, errClientClosed,
			func(err error) rpcReply { return rpcReply{err: err} }),
	}
	go c.readLoop(patience)
	go func() {
		defer crash.Recover()
		c.WriteLoop()
	}()
	return c
}

func (c *stdioClient) Dead() bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

func (c *stdioClient) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	replyCh, err := c.Await(id)
	if err != nil {
		return err
	}
	defer c.Forget(id)

	if err := c.Send(ctx, rpcOutgoing{JSONRPC: "2.0", ID: id, Method: method, Params: params}); err != nil {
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
		c.TrySend(cancelNotice(id))
		return ctx.Err()
	}
}

func (c *stdioClient) notify(ctx context.Context, method string, params any) error {
	return c.Send(ctx, rpcOutgoing{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *stdioClient) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.transport.Close()
		c.FailAll(errClientClosed)
		<-c.Done()
		<-c.WriterDone()
	})
	return err
}

func (c *stdioClient) scrubText(s string) string {
	return applyScrub(c.scrub, s)
}

func (c *stdioClient) scrubErr(err error) error {
	if err == nil || c.scrub == nil {
		return err
	}
	clean := c.scrubText(err.Error())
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

func (c *stdioClient) readLoop(patience time.Duration) {
	defer crash.Recover()
	defer c.FinishRead()
	for {
		line, err := readBoundedJSONLine(c.reader, MaxMCPFrameBytes)
		if errors.Is(err, errFrameTooLarge) && c.failOne(line, err) {
			continue
		}
		if err != nil {
			c.FailAll(err)
			return
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		msgs, err := decodeMessages(trimmed)
		if err != nil {
			line := string(trimmed)
			if c.noise.CompareAndSwap(nil, &line) && patience > 0 {
				time.AfterFunc(patience, c.giveUpUnheard)
			}
			continue
		}
		c.heard.Store(true)
		for _, env := range msgs {
			c.handleMessage(env)
		}
	}
}

func (c *stdioClient) giveUpUnheard() {
	if !c.heard.Load() {
		c.FailAll(errOnlyNoise)
	}
}

func (c *stdioClient) handleMessage(env rpcEnvelope) {
	switch {
	case len(env.ID) > 0 && env.Method == "":
		c.dispatchResponse(env)
	case len(env.ID) > 0 && env.Method != "":
		// Never block the read loop: a server that floods requests while
		// not reading its stdin gets its excess replies dropped.
		c.TrySend(serverRequestReply(env))
	case isOfferChange(env.Method):
		if c.onChanged != nil {
			c.onChanged()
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
	ch, found := c.Take(id)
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
			"code":    codeMethodNotFound,
			"message": "method not supported by kode MCP client",
		}
	}
	return reply
}

// frameHead finds what a message is for at its start: the call that it answers, or
// that it is a notification.
var frameHead = regexp.MustCompile(`^\s*\{(?:\s*"jsonrpc"\s*:\s*"2\.0"\s*,)?\s*"(?:id"\s*:\s*(\d+)|method"\s*:)`)

// failOne ends the call that a message too long to read belongs to, and reports
// false when nobody can tell which one that is.
func (c *stdioClient) failOne(start []byte, err error) bool {
	m := frameHead.FindSubmatch(start)
	if m == nil {
		return false
	}
	id, _ := strconv.ParseInt(string(m[1]), 10, 64) // 0 for a notification, which nobody waits for
	if ch, ok := c.Take(id); ok {
		ch <- rpcReply{err: err}
	}
	return true
}

// readBoundedJSONLine reads one line. Of one over maxBytes it returns the start and
// errFrameTooLarge, and the next line is read after it.
func readBoundedJSONLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	tooLarge := false
	for {
		frag, err := r.ReadSlice('\n')
		if tooLarge = tooLarge || buf.Len()+len(frag) > maxBytes; !tooLarge {
			buf.Write(frag)
		}
		if err == nil && tooLarge {
			return buf.Bytes(), errFrameTooLarge
		}
		if err == nil {
			return buf.Bytes(), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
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
	ending     atomic.Bool // nothing more comes from it
	exitCode   int
	said       jsonrpc.LastWords
	saidAll    chan struct{} // closed at the end of its stderr
}

// lastWords is how the program ended and what it said last, for after Close.
func (p *stdioProcTransport) lastWords(scrub func(string) string) string {
	out := ""
	if p.exitCode >= 0 {
		out = fmt.Sprintf(" (exit code %d)", p.exitCode)
	}
	if line := p.said.Line(); line != "" {
		out += ": " + ui.ClipOneLine(applyScrub(scrub, line), maxShownWords)
	}
	return out
}

func (p *stdioProcTransport) Read(b []byte) (int, error) {
	n, err := p.proc.Stdout().Read(b)
	if errors.Is(err, io.EOF) {
		p.ending.Store(true)
	}
	return n, err
}

func (p *stdioProcTransport) Write(b []byte) (int, error) { return p.proc.Stdin().Write(b) }

// endsAlone is how long a program that has closed its output gets to end, so that its own
// exit code is known and not that of being killed.
const endsAlone = 500 * time.Millisecond

func (p *stdioProcTransport) Close() error {
	p.closeOnce.Do(func() {
		_ = p.proc.Stdin().Close()
		if p.ending.Load() {
			kill := time.AfterFunc(endsAlone, p.cancelProc)
			defer kill.Stop()
		} else {
			p.cancelProc()
		}
		_ = p.proc.Stdout().Close()
		code, err := p.proc.Wait()
		p.exitCode = code
		p.cancelProc()
		select {
		case <-p.saidAll:
		case <-time.After(time.Second): // what it left running may hold it open
		}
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
	scrub func(string) string,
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
		wrapped, err := sandbox.Wrap(ctx, selfExe, runSpec, *spec.Policy)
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
	p := &stdioProcTransport{
		proc:       proc,
		cancelProc: cancelProc,
		said:       jsonrpc.LastWords{Scrub: scrub},
		saidAll:    make(chan struct{}),
	}
	go func() {
		defer crash.Recover()
		defer close(p.saidAll)
		_, _ = io.Copy(&p.said, proc.Stderr())
	}()
	return p, nil
}
