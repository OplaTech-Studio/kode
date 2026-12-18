// Package browser drives a local headless Chrome or Chromium instance over the
// Chrome DevTools Protocol (CDP) using a loopback-only RFC 6455 WebSocket
// client, isolated temporary profiles, pre-request URL/SSRF/domain guards, and
// untrusted output tagging.
package browser

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// DefaultMaxWSMessageBytes bounds a single reassembled CDP WebSocket message
	// (16 MiB accommodates base64-encoded PNG screenshots while blocking memory bombs).
	DefaultMaxWSMessageBytes = 16 << 20

	defaultWSHandshakeTimeout = 10 * time.Second
	maxWSHandshakeBytes       = 16 << 10
	wsReaderBufSize           = 32 << 10
	wsGUID                    = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	opcodeContinuation byte = 0x0
	// OpcodeText is an RFC 6455 UTF-8 text data frame.
	OpcodeText byte = 0x1
	// OpcodeBinary is an RFC 6455 binary data frame.
	OpcodeBinary byte = 0x2
	opcodeClose  byte = 0x8
	opcodePing   byte = 0x9
	opcodePong   byte = 0xA
)

var (
	// ErrNonLoopbackWS is returned when DialWS is given anything other than
	// ws://127.0.0.1:<port>/... or ws://[::1]:<port>/...
	ErrNonLoopbackWS = errors.New("websocket target must be ws://127.0.0.1:<port> or ws://[::1]:<port>")
	// ErrWSMessageTooLarge is returned before allocation when a frame or
	// fragmented message exceeds MaxMessageBytes.
	ErrWSMessageTooLarge = errors.New("websocket message exceeds size limit")
	// ErrWSProtocol is returned when a peer violates RFC 6455 framing or handshake rules.
	ErrWSProtocol = errors.New("websocket protocol error")
)

// WSDialOptions configures an outbound loopback RFC 6455 WebSocket connection.
type WSDialOptions struct {
	MaxMessageBytes  int
	HandshakeTimeout time.Duration
}

type toggleLimitReader struct {
	r         io.Reader
	remaining int64
	armed     bool
}

func (l *toggleLimitReader) Read(p []byte) (int, error) {
	if !l.armed {
		return l.r.Read(p)
	}
	if l.remaining <= 0 {
		return 0, fmt.Errorf("%w: handshake headers exceeded %d bytes", ErrWSProtocol, maxWSHandshakeBytes)
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// WSConn is a minimal RFC 6455 client connection over a loopback TCP socket.
type WSConn struct {
	conn            net.Conn
	br              *bufio.Reader
	maxMessageBytes int

	readMu     sync.Mutex
	assembling bool
	msgOpcode  byte
	msgBuf     bytes.Buffer

	writeMu   sync.Mutex
	closeOnce sync.Once
	closed    bool
}

// DialWS connects strictly to ws://127.0.0.1:<port>/... or ws://[::1]:<port>/...
// and completes the RFC 6455 opening handshake. Any non-loopback host, DNS
// hostname, wss:// scheme, missing port, or embedded credential fails closed.
func DialWS(ctx context.Context, rawURL string, opts WSDialOptions) (*WSConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hostPort, reqURI, err := validateLoopbackWSURL(rawURL)
	if err != nil {
		return nil, err
	}

	maxBytes := opts.MaxMessageBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxWSMessageBytes
	}
	hsTimeout := opts.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultWSHandshakeTimeout
	}

	dialCtx, cancel := context.WithTimeout(ctx, hsTimeout)
	defer cancel()

	var dialer net.Dialer
	conn, err := dialer.DialContext(dialCtx, "tcp", hostPort)
	if err != nil {
		return nil, fmt.Errorf("dial loopback websocket %s: %w", hostPort, err)
	}

	if dl, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stopAbort := context.AfterFunc(dialCtx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	cleanupAbort := func() {
		if stopAbort() {
			_ = conn.SetDeadline(time.Time{})
		}
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		cleanupAbort()
		_ = conn.Close()
		return nil, fmt.Errorf("websocket nonce: %w", err)
	}
	secKey := base64.StdEncoding.EncodeToString(nonce[:])
	acceptSum := sha1.Sum([]byte(secKey + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(acceptSum[:])

	var reqBuf strings.Builder
	reqBuf.WriteString("GET " + reqURI + " HTTP/1.1\r\n")
	reqBuf.WriteString("Host: " + hostPort + "\r\n")
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	reqBuf.WriteString("Sec-WebSocket-Key: " + secKey + "\r\n")
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		cleanupAbort()
		_ = conn.Close()
		if ctxErr := dialCtx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("write websocket handshake: %w", err)
	}

	lr := &toggleLimitReader{r: conn, remaining: maxWSHandshakeBytes, armed: true}
	br := bufio.NewReaderSize(lr, wsReaderBufSize)
	dummyReq, err := http.NewRequestWithContext(dialCtx, http.MethodGet, "http://"+hostPort+reqURI, nil)
	if err != nil {
		cleanupAbort()
		_ = conn.Close()
		return nil, err
	}
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		cleanupAbort()
		_ = conn.Close()
		if ctxErr := dialCtx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("read websocket handshake: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	lr.armed = false

	if resp.StatusCode != http.StatusSwitchingProtocols {
		cleanupAbort()
		_ = conn.Close()
		return nil, fmt.Errorf("%w: unexpected HTTP status %d", ErrWSProtocol, resp.StatusCode)
	}
	if !headerHasToken(resp.Header, "Upgrade", "websocket") || !headerHasToken(resp.Header, "Connection", "upgrade") {
		cleanupAbort()
		_ = conn.Close()
		return nil, fmt.Errorf("%w: missing Upgrade/Connection headers", ErrWSProtocol)
	}
	gotAccept := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept"))
	if subtle.ConstantTimeCompare([]byte(gotAccept), []byte(wantAccept)) != 1 {
		cleanupAbort()
		_ = conn.Close()
		return nil, fmt.Errorf("%w: invalid Sec-WebSocket-Accept digest", ErrWSProtocol)
	}

	cleanupAbort()
	_ = conn.SetDeadline(time.Time{})

	return &WSConn{
		conn:            conn,
		br:              br,
		maxMessageBytes: maxBytes,
	}, nil
}

func validateLoopbackWSURL(rawURL string) (hostPort, reqURI string, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", "", fmt.Errorf("%w: empty URL", ErrNonLoopbackWS)
	}
	if schemeIdx := strings.Index(trimmed, "://"); schemeIdx >= 0 {
		rest := trimmed[schemeIdx+3:]
		if end := strings.IndexAny(rest, "/?#"); end >= 0 {
			rest = rest[:end]
		}
		if strings.ContainsRune(rest, '@') {
			return "", "", fmt.Errorf("%w: credentials are forbidden", ErrNonLoopbackWS)
		}
	}
	u, parseErr := url.Parse(trimmed)
	if parseErr != nil || u.User != nil {
		return "", "", fmt.Errorf("%w: invalid URL", ErrNonLoopbackWS)
	}
	if !strings.EqualFold(u.Scheme, "ws") {
		return "", "", fmt.Errorf("%w: scheme %q is not ws", ErrNonLoopbackWS, u.Scheme)
	}
	if strings.ContainsRune(u.Host, '%') {
		return "", "", fmt.Errorf("%w: zone-scoped address is forbidden", ErrNonLoopbackWS)
	}
	host, portStr, splitErr := net.SplitHostPort(u.Host)
	if splitErr != nil || host == "" || portStr == "" {
		return "", "", fmt.Errorf("%w: explicit loopback host:port is required", ErrNonLoopbackWS)
	}
	port, portErr := strconv.Atoi(portStr)
	if portErr != nil || port < 1 || port > 65535 {
		return "", "", fmt.Errorf("%w: port out of range", ErrNonLoopbackWS)
	}
	ip, ipErr := netip.ParseAddr(host)
	if ipErr != nil || ip.Is4In6() || ip.Zone() != "" {
		return "", "", fmt.Errorf("%w: literal 127.0.0.1 or ::1 is required", ErrNonLoopbackWS)
	}
	if ip != netip.AddrFrom4([4]byte{127, 0, 0, 1}) && ip != netip.IPv6Loopback() {
		return "", "", fmt.Errorf("%w: %s is not 127.0.0.1 or ::1", ErrNonLoopbackWS, ip)
	}

	uri := u.RequestURI()
	if uri == "" {
		uri = "/"
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(port)), uri, nil
}

func headerHasToken(h http.Header, key, wantLower string) bool {
	for _, val := range h.Values(key) {
		for part := range strings.SplitSeq(val, ",") {
			if strings.EqualFold(strings.TrimSpace(part), wantLower) {
				return true
			}
		}
	}
	return false
}

// ReadMessage reads the next complete data message (text or binary), reassembling
// fragmented frames, automatically answering Ping frames with masked Pong frames,
// and rejecting messages larger than MaxMessageBytes before allocating memory.
func (c *WSConn) ReadMessage(ctx context.Context) (byte, []byte, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}

	c.readMu.Lock()
	defer c.readMu.Unlock()

	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetReadDeadline(dl)
	} else {
		_ = c.conn.SetReadDeadline(time.Time{})
	}
	stopAbort := context.AfterFunc(ctx, func() {
		_ = c.conn.SetReadDeadline(time.Now())
	})
	defer func() {
		if stopAbort() {
			_ = c.conn.SetReadDeadline(time.Time{})
		}
	}()

	for {
		fin, opcode, payload, err := c.readFrameLocked()
		if err != nil {
			if ctxErr := normalizeDeadlineErr(ctx, err); ctxErr != nil {
				_ = c.conn.Close()
				return 0, nil, ctxErr
			}
			return 0, nil, err
		}

		switch opcode {
		case opcodePing:
			if wErr := c.writeFrame(ctx, opcodePong, payload); wErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return 0, nil, ctxErr
				}
				return 0, nil, wErr
			}

		case opcodePong:
			continue

		case opcodeClose:
			c.sendBestEffortClose()
			_ = c.conn.Close()
			return 0, nil, io.EOF

		case OpcodeText, OpcodeBinary:
			if c.assembling {
				_ = c.conn.Close()
				return 0, nil, fmt.Errorf("%w: new data frame before FIN", ErrWSProtocol)
			}
			if fin {
				if opcode == OpcodeText && !utf8.Valid(payload) {
					_ = c.conn.Close()
					return 0, nil, fmt.Errorf("%w: invalid UTF-8 in text frame", ErrWSProtocol)
				}
				return opcode, payload, nil
			}
			c.assembling = true
			c.msgOpcode = opcode
			c.msgBuf.Reset()
			c.msgBuf.Write(payload)

		case opcodeContinuation:
			if !c.assembling {
				_ = c.conn.Close()
				return 0, nil, fmt.Errorf("%w: unexpected continuation frame", ErrWSProtocol)
			}
			c.msgBuf.Write(payload)
			if fin {
				out := bytes.Clone(c.msgBuf.Bytes())
				op := c.msgOpcode
				c.assembling = false
				c.msgBuf.Reset()
				if op == OpcodeText && !utf8.Valid(out) {
					_ = c.conn.Close()
					return 0, nil, fmt.Errorf("%w: invalid UTF-8 in fragmented text message", ErrWSProtocol)
				}
				return op, out, nil
			}

		default:
			_ = c.conn.Close()
			return 0, nil, fmt.Errorf("%w: unsupported opcode 0x%x", ErrWSProtocol, opcode)
		}
	}
}

func (c *WSConn) readFrameLocked() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	if hdr[0]&0x70 != 0 {
		_ = c.conn.Close()
		return false, 0, nil, fmt.Errorf("%w: non-zero RSV bits", ErrWSProtocol)
	}
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7f)

	isControl := opcode >= 0x8
	if isControl {
		if opcode != opcodeClose && opcode != opcodePing && opcode != opcodePong {
			_ = c.conn.Close()
			return false, 0, nil, fmt.Errorf("%w: unknown control opcode 0x%x", ErrWSProtocol, opcode)
		}
		if !fin || length > 125 {
			_ = c.conn.Close()
			return false, 0, nil, fmt.Errorf("%w: fragmented or oversized control frame", ErrWSProtocol)
		}
	} else {
		if opcode != opcodeContinuation && opcode != OpcodeText && opcode != OpcodeBinary {
			_ = c.conn.Close()
			return false, 0, nil, fmt.Errorf("%w: unknown data opcode 0x%x", ErrWSProtocol, opcode)
		}
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return false, 0, nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return false, 0, nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
			if length&(1<<63) != 0 {
				_ = c.conn.Close()
				return false, 0, nil, fmt.Errorf("%w: negative 64-bit frame length", ErrWSProtocol)
			}
		}

		maxBytes := uint64(c.maxMessageBytes)
		assembled := uint64(c.msgBuf.Len())
		if length > maxBytes || assembled+length > maxBytes {
			_ = c.conn.Close()
			return false, 0, nil, fmt.Errorf("%w: frame length %d exceeds %d byte cap", ErrWSMessageTooLarge, length, c.maxMessageBytes)
		}
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}

	if length > 0 {
		payload = make([]byte, int(length))
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return fin, opcode, payload, nil
}

// WriteText sends a single masked UTF-8 text frame to the server.
func (c *WSConn) WriteText(ctx context.Context, payload []byte) error {
	return c.writeFrame(ctx, OpcodeText, payload)
}

// WriteBinary sends a single masked binary frame to the server.
func (c *WSConn) WriteBinary(ctx context.Context, payload []byte) error {
	return c.writeFrame(ctx, OpcodeBinary, payload)
}

// Ping sends a masked Ping control frame (payload <= 125 bytes).
func (c *WSConn) Ping(ctx context.Context, payload []byte) error {
	if len(payload) > 125 {
		return fmt.Errorf("%w: ping payload exceeds 125 bytes", ErrWSProtocol)
	}
	return c.writeFrame(ctx, opcodePing, payload)
}

func (c *WSConn) writeFrame(ctx context.Context, opcode byte, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(payload) > c.maxMessageBytes {
		return fmt.Errorf("%w: outgoing payload %d exceeds %d", ErrWSMessageTooLarge, len(payload), c.maxMessageBytes)
	}

	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return fmt.Errorf("websocket mask key: %w", err)
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetWriteDeadline(dl)
	} else {
		_ = c.conn.SetWriteDeadline(time.Time{})
	}
	stopAbort := context.AfterFunc(ctx, func() {
		_ = c.conn.SetWriteDeadline(time.Now())
	})
	defer func() {
		if stopAbort() {
			_ = c.conn.SetWriteDeadline(time.Time{})
		}
	}()

	frame := buildMaskedClientFrame(opcode, maskKey, payload)
	if _, err := c.conn.Write(frame); err != nil {
		if ctxErr := normalizeDeadlineErr(ctx, err); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	return nil
}

func normalizeDeadlineErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if _, hasDL := ctx.Deadline(); hasDL && errors.Is(err, os.ErrDeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return nil
}

func buildMaskedClientFrame(opcode byte, maskKey [4]byte, payload []byte) []byte {
	n := len(payload)
	var hdrLen int
	switch {
	case n <= 125:
		hdrLen = 2
	case n <= 65535:
		hdrLen = 4
	default:
		hdrLen = 10
	}

	buf := make([]byte, hdrLen+4+n)
	buf[0] = 0x80 | (opcode & 0x0f) // FIN=1
	switch {
	case n <= 125:
		buf[1] = 0x80 | byte(n)
	case n <= 65535:
		buf[1] = 0x80 | 126
		binary.BigEndian.PutUint16(buf[2:4], uint16(n))
	default:
		buf[1] = 0x80 | 127
		binary.BigEndian.PutUint64(buf[2:10], uint64(n))
	}
	copy(buf[hdrLen:hdrLen+4], maskKey[:])
	outPayload := buf[hdrLen+4:]
	for i := range n {
		outPayload[i] = payload[i] ^ maskKey[i%4]
	}
	return buf
}

func (c *WSConn) sendBestEffortClose() {
	var maskKey [4]byte
	_, _ = rand.Read(maskKey[:])
	// 1000 normal closure status code.
	closePayload := []byte{0x03, 0xe8}
	frame := buildMaskedClientFrame(opcodeClose, maskKey, closePayload)

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	_ = c.conn.SetWriteDeadline(time.Now().Add(150 * time.Millisecond))
	_, _ = c.conn.Write(frame)
}

// Close sends a best-effort RFC 6455 Close frame and closes the underlying TCP socket.
func (c *WSConn) Close() error {
	if c == nil {
		return nil
	}
	var err error
	c.closeOnce.Do(func() {
		c.sendBestEffortClose()
		// The reader closes the socket itself when its context ends, so an
		// already closed socket is the expected outcome, not a failure.
		if cerr := c.conn.Close(); !errors.Is(cerr, net.ErrClosed) {
			err = cerr
		}
	})
	return err
}
