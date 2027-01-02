package browser

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

const (
	maxProxyConns       = 64
	maxProxyHeaderBytes = 64 << 10
	proxyHeaderTimeout  = 10 * time.Second
	proxyDialTimeout    = 10 * time.Second
)

// egressProxy is Chrome's only route to the network: --proxy-server points
// every HTTP request and every CONNECT tunnel (HTTPS, WebSocket) of every
// frame, worker and service worker here, loopback included. kode resolves the
// host itself, refuses non-public addresses and dials the checked IP. Chrome
// never resolves a proxied host, so DNS rebinding cannot swap the address
// after the check, and requests the Fetch interceptor never sees (WebSocket,
// worker traffic) still meet the domain and SSRF policy.
type egressProxy struct {
	ln        net.Listener
	dialer    *httpclient.WebClient
	allow     func(addr string) error
	onBlocked func(host string, err error)
	own       func(*http.Request) *http.Response // answers what kode answers itself
	ctx       context.Context
	cancel    context.CancelFunc
	slots     chan struct{}

	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

// startEgressProxy listens on a random loopback port. The proxy outlives the
// tool call that starts it, so only ctx's values are kept, not its deadline.
func startEgressProxy(ctx context.Context, dialer *httpclient.WebClient, allow func(addr string) error, onBlocked func(host string, err error), own func(*http.Request) *http.Response) (*egressProxy, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p := &egressProxy{
		ln:        ln,
		dialer:    dialer,
		allow:     allow,
		onBlocked: onBlocked,
		own:       own,
		ctx:       ctx,
		cancel:    cancel,
		slots:     make(chan struct{}, maxProxyConns),
		conns:     make(map[net.Conn]struct{}),
	}
	p.wg.Add(1)
	go p.serve()
	return p, nil
}

// reservedLoopback refuses tunnels to the proxy's own loopback port, so a page
// or the model cannot loop through the proxy even with allow_private.
func (p *egressProxy) reservedLoopback(addr net.Addr) bool {
	ta, ok := addr.(*net.TCPAddr)
	return ok && ta.IP.IsLoopback() && ta.Port == p.ln.Addr().(*net.TCPAddr).Port
}

// Addr returns the loopback host:port Chrome is pointed at.
func (p *egressProxy) Addr() string { return p.ln.Addr().String() }

// Close stops accepting, tears down every open tunnel and waits for the
// handlers to return.
func (p *egressProxy) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()

	p.cancel()
	_ = p.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
}

// track registers c for Close; it reports false (and adds nothing to the
// wait group) once the proxy is closed.
func (p *egressProxy) track(c net.Conn, addWorker bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	if addWorker {
		p.wg.Add(1)
	}
	return true
}

func (p *egressProxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *egressProxy) serve() {
	defer p.wg.Done()
	defer crash.Recover()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || p.ctx.Err() != nil {
				return
			}
			// Transient accept failure (descriptor exhaustion): back off briefly.
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}
		select {
		case p.slots <- struct{}{}:
		default:
			_ = c.Close()
			continue
		}
		if !p.track(c, true) {
			<-p.slots
			_ = c.Close()
			return
		}
		go func() {
			defer p.wg.Done()
			defer crash.Recover()
			defer func() { <-p.slots }()
			defer p.untrack(c)
			defer func() { _ = c.Close() }()
			p.handle(c)
		}()
	}
}

// toggleLimitReader caps the request header bytes; handle disarms it once the
// headers are read so a CONNECT tunnel streams through the same reader.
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
		return 0, errors.New("proxy request headers exceed the size limit")
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func (p *egressProxy) handle(client net.Conn) {
	_ = client.SetDeadline(time.Now().Add(proxyHeaderTimeout))
	lr := &toggleLimitReader{r: client, remaining: maxProxyHeaderBytes, armed: true}
	br := bufio.NewReader(lr)
	req, err := http.ReadRequest(br)
	if err != nil {
		writeProxyStatus(client, http.StatusBadRequest)
		return
	}
	lr.armed = false
	if req.Method == http.MethodConnect {
		p.tunnel(client, br, req)
		return
	}
	p.forward(client, req)
}

// dial applies the domain policy, then the SSRF guard with a pinned address.
func (p *egressProxy) dial(host, addr string) (net.Conn, error) {
	if err := p.allow(addr); err != nil {
		p.blocked(host, err)
		return nil, err
	}
	ctx, cancel := context.WithTimeout(p.ctx, proxyDialTimeout)
	defer cancel()
	conn, err := p.dialer.DialGuarded(ctx, addr)
	if err != nil {
		conn, err = p.dialOtherLoopback(ctx, host, addr, err)
	}
	if err != nil {
		p.blocked(host, err)
		return nil, err
	}
	if p.reservedLoopback(conn.RemoteAddr()) {
		_ = conn.Close()
		err := errors.New("kode's own proxy port is not reachable from the browser")
		p.blocked(host, err)
		return nil, err
	}
	if !p.track(conn, false) {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	return conn, nil
}

// dialOtherLoopback retries a localhost name on each loopback address, under
// the same guard: the guarded dialer tries only the first one the resolver
// names, and a local server often listens on one family. It returns cause when
// host is no such name or neither address answers.
func (p *egressProxy) dialOtherLoopback(ctx context.Context, host, addr string, cause error) (net.Conn, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) != nil || !httpclient.IsLoopbackHost(host) {
		return nil, cause
	}
	for _, ip := range []string{"127.0.0.1", "::1"} {
		if conn, dialErr := p.dialer.DialGuarded(ctx, net.JoinHostPort(ip, port)); dialErr == nil {
			return conn, nil
		}
	}
	return nil, cause
}

func (p *egressProxy) blocked(host string, err error) {
	if p.onBlocked != nil {
		p.onBlocked(host, err)
	}
}

func (p *egressProxy) closeUpstream(c net.Conn) {
	p.untrack(c)
	_ = c.Close()
}

func (p *egressProxy) tunnel(client net.Conn, br *bufio.Reader, req *http.Request) {
	host, port, err := net.SplitHostPort(req.Host)
	if err != nil || host == "" || port == "" {
		writeProxyStatus(client, http.StatusBadRequest)
		return
	}
	upstream, err := p.dial(host, req.Host)
	if err != nil {
		writeProxyStatus(client, http.StatusForbidden)
		return
	}
	defer p.closeUpstream(upstream)
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	_ = client.SetDeadline(time.Time{})
	if n := br.Buffered(); n > 0 {
		early, _ := br.Peek(n)
		if _, err := upstream.Write(early); err != nil {
			return
		}
	}
	splice(client, upstream)
}

// forward relays one plain-HTTP request. Like web_fetch, plain HTTP is
// limited to loopback targets, of which allow has the last word.
func (p *egressProxy) forward(client net.Conn, req *http.Request) {
	u := req.URL
	if u == nil || !strings.EqualFold(u.Scheme, "http") || u.Host == "" || u.User != nil {
		writeProxyStatus(client, http.StatusBadRequest)
		return
	}
	if p.own != nil {
		if resp := p.own(req); resp != nil {
			defer func() { _ = resp.Body.Close() }()
			_ = client.SetDeadline(time.Time{})
			_ = resp.Write(client)
			return
		}
	}
	host := u.Hostname()
	if !httpclient.IsLoopbackHost(host) {
		p.blocked(host, httpclient.ErrDisallowedScheme)
		return
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(host, "80")
	}
	// Where no server answers, neither does the proxy: a page is to see the failed
	// connection that it would see without kode, not an answer that no server gave.
	upstream, err := p.dial(host, addr)
	if err != nil {
		return
	}
	defer p.closeUpstream(upstream)

	// A server at work may take minutes, to compile a page or to ask a model. Chrome
	// knows how long it waits, and hangs up.
	_ = client.SetDeadline(time.Time{})
	req.Header.Del("Proxy-Connection")
	req.Header.Del("Proxy-Authorization")
	req.Close = true
	if err := req.Write(upstream); err != nil {
		return
	}
	go func() {
		defer crash.Recover()
		_, _ = io.Copy(io.Discard, client)
		_ = upstream.Close()
	}()
	resp, err := http.ReadResponse(bufio.NewReader(upstream), req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	resp.Close = true
	_ = resp.Write(client)
}

// splice copies both directions until either side ends, then closes both so
// no goroutine waits on a silent peer.
func splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	for _, way := range [][2]net.Conn{{a, b}, {b, a}} {
		go func() {
			defer crash.Recover()
			_, _ = io.Copy(way[0], way[1])
			done <- struct{}{}
		}()
	}
	<-done
	_ = a.Close()
	_ = b.Close()
	<-done
}

func writeProxyStatus(w io.Writer, code int) {
	_, _ = io.WriteString(w, "HTTP/1.1 "+strconv.Itoa(code)+" "+http.StatusText(code)+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
}
