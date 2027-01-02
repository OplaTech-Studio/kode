package httpclient

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
)

const (
	// DefaultWebTimeout bounds an entire web fetch or search HTTP call,
	// including redirects and reading the response body.
	DefaultWebTimeout = 20 * time.Second
	// DefaultWebMaxBytes caps untrusted web response bodies at 5 MiB.
	DefaultWebMaxBytes = 5 << 20
	// DefaultMaxRedirects caps redirect hops on web_fetch.
	DefaultMaxRedirects = 5
)

var (
	// ErrDisallowedScheme is returned when a URL does not use https (or http on an allowed loopback target).
	ErrDisallowedScheme = errors.New("disallowed URL scheme")
	// ErrDisallowedAddress is returned when a host resolves to a loopback, private, link-local, or reserved IP.
	ErrDisallowedAddress = errors.New("target address is not a public IP")
	// ErrCredentialsInURL is returned when a URL embeds user:pass@ or user@ credentials.
	ErrCredentialsInURL = errors.New("credentials in URL are not allowed")
	// ErrTooManyRedirects is returned when a request exceeds MaxRedirects hops.
	ErrTooManyRedirects = errors.New("too many redirects")
)

var (
	nonPublicIPv4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
	nonPublicIPv6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("::ffff:0:0:0/96"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("fec0::/10"),
		netip.MustParsePrefix("ff00::/8"),
	}
)

// HopCheck validates a target URL before the client connects to it (both the
// initial URL and each redirect hop).
type HopCheck func(ctx context.Context, target *url.URL, isRedirect bool) error

// WebOptions configures a guarded WebClient for untrusted web requests.
type WebOptions struct {
	Timeout       time.Duration
	HeaderTimeout time.Duration // wait for the response headers; default 10s
	MaxBodyBytes  int64
	MaxRedirects  int
	NoRedirects   bool
	AllowLoopback bool
	AllowPrivate  bool // and loopback, unless NoLoopback
	NoLoopback    bool
	TLSConfig     *tls.Config
	LookupAddr    func(ctx context.Context, host string) ([]netip.Addr, error)
	DialContext   func(ctx context.Context, network, ipPort string) (net.Conn, error)
}

// WebRequest describes one outbound HTTP request through WebClient.
type WebRequest struct {
	Method      string
	URL         string
	Headers     map[string]string
	Body        []byte
	NoRedirects bool
	OnHop       HopCheck
	// OnEventStream, when set, reads the body of a successful text/event-stream
	// response as it arrives, under the same timeout and size limit. The
	// response then has no Body, and Fetch returns the callback's error.
	OnEventStream func(header http.Header, body io.Reader) error
}

// WebResponse holds a bounded HTTP response from WebClient.
type WebResponse struct {
	StatusCode  int
	ContentType string
	FinalURL    string
	Header      http.Header
	Body        []byte
}

type webReqCtxKey struct{}

type pinnedEntry struct {
	addrs           []netip.Addr // all checked, in the resolver's order
	requireLoopback bool
	forbidLoopback  bool
}

type webReqState struct {
	firstWasLoopback bool
	noRedirects      bool
	onHop            HopCheck

	mu     sync.Mutex
	pinned map[string]pinnedEntry
}

// WebClient performs bounded HTTP requests with scheme, redirect, IP-range,
// and per-request DNS-pinning guards.
type WebClient struct {
	timeout       time.Duration
	maxBodyBytes  int64
	maxRedirects  int
	noRedirects   bool
	allowLoopback bool
	allowPrivate  bool
	noLoopback    bool
	lookupAddr    func(ctx context.Context, host string) ([]netip.Addr, error)
	rawDial       func(ctx context.Context, network, ipPort string) (net.Conn, error)
	hc            *http.Client
}

// NewWebClient constructs a WebClient with SSRF, DNS-rebinding, redirect,
// cookie, and body-size guards.
func NewWebClient(opts WebOptions) *WebClient {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultWebTimeout
	}
	maxBytes := opts.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = DefaultWebMaxBytes
	}
	maxRedir := opts.MaxRedirects
	if maxRedir <= 0 {
		maxRedir = DefaultMaxRedirects
	}

	dialTimeout := min(timeout, 5*time.Second)
	rawDial := opts.DialContext
	if rawDial == nil {
		rawDial = dialer(dialTimeout).DialContext
	}
	lookup := opts.LookupAddr
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}

	c := &WebClient{
		timeout:       timeout,
		maxBodyBytes:  maxBytes,
		maxRedirects:  maxRedir,
		noRedirects:   opts.NoRedirects,
		allowLoopback: opts.AllowLoopback,
		allowPrivate:  opts.AllowPrivate,
		noLoopback:    opts.NoLoopback,
		lookupAddr:    lookup,
		rawDial:       rawDial,
	}

	headerTimeout := opts.HeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = 10 * time.Second
	}

	tr := &http.Transport{
		// Never route untrusted web fetches through environment proxies, which
		// could reach internal hosts behind the proxy and bypass DialContext IP checks.
		Proxy:               nil,
		DialContext:         c.guardedDialContext,
		ForceAttemptHTTP2:   true,
		HTTP2:               askWhenQuiet(),
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		// A shorter timeout of the whole hop ends these waits itself, always with
		// the same error.
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if opts.TLSConfig != nil {
		tr.TLSClientConfig = opts.TLSConfig.Clone()
	}

	c.hc = &http.Client{
		Transport:     tr,
		Jar:           nil, // never store or send cookies
		CheckRedirect: c.checkRedirect,
	}
	return c
}

// streamEvents hands the body of a successful event stream to
// req.OnEventStream and leaves resp without one.
func (c *WebClient) streamEvents(req WebRequest, resp *http.Response) error {
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if req.OnEventStream == nil || mediaType != "text/event-stream" || resp.StatusCode/100 != 2 {
		return nil
	}
	body := resp.Body
	defer func() { _ = body.Close() }()
	resp.Body = http.NoBody
	err := req.OnEventStream(resp.Header, http.MaxBytesReader(nil, body, c.maxBodyBytes))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return ErrBodyTooLarge
	}
	if err != nil {
		return fmt.Errorf("read event stream: %w", sanitizeWebError(err))
	}
	return nil
}

// RedactURL removes any user or password component from raw without exposing
// unparseable raw credentials.
func RedactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		u.User = nil
		return u.String()
	}
	if schemeSep := strings.Index(trimmed, "://"); schemeSep >= 0 {
		rest := trimmed[schemeSep+3:]
		authEnd := strings.IndexAny(rest, "/?#")
		if authEnd < 0 {
			authEnd = len(rest)
		}
		if at := strings.LastIndexByte(rest[:authEnd], '@'); at >= 0 {
			return trimmed[:schemeSep+3] + rest[at+1:]
		}
		return trimmed
	}
	if strings.ContainsRune(trimmed, '@') {
		return "(invalid url)"
	}
	return trimmed
}

// Fetch executes req under c's timeout, scheme, redirect, IP-pinning, and
// response-size guards.
func (c *WebClient) Fetch(ctx context.Context, req WebRequest) (WebResponse, error) {
	if err := ctx.Err(); err != nil {
		return WebResponse{}, err
	}

	u, err := ParseWebURL(req.URL)
	if err != nil {
		return WebResponse{}, err
	}

	firstLoopback := isSyntacticLoopbackHost(u.Hostname())
	reqLoopback, err := c.validateHopURL(u, nil, firstLoopback)
	if err != nil {
		return WebResponse{}, err
	}

	// OnHop may ask a person, whose answer has no deadline: the clock starts
	// after the first answer and stands still during a redirect's.
	if req.OnHop != nil {
		if hopErr := req.OnHop(ctx, u, false); hopErr != nil {
			return WebResponse{}, hopErr
		}
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	clock := startFetchClock(c.timeout, cancel)
	defer clock.timer.Stop()

	st := &webReqState{
		firstWasLoopback: firstLoopback,
		noRedirects:      req.NoRedirects,
		onHop:            clock.pausedDuring(req.OnHop),
		pinned:           make(map[string]pinnedEntry, 2),
	}
	if _, pinErr := c.pinAndCheckHost(runCtx, st, u.Hostname(), reqLoopback, false); pinErr != nil {
		return WebResponse{}, pinErr
	}
	runCtx = context.WithValue(runCtx, webReqCtxKey{}, st)

	method := strings.TrimSpace(req.Method)
	if method == "" {
		method = http.MethodGet
	}
	var bodyReader io.Reader
	if len(req.Body) > 0 {
		bodyReader = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(runCtx, method, u.String(), bodyReader)
	if err != nil {
		return WebResponse{}, fmt.Errorf("build request for %s: invalid request", RedactURL(req.URL))
	}
	for k, v := range req.Headers {
		if strings.EqualFold(k, "Cookie") {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	resp, err := c.hc.Do(httpReq)
	if err != nil {
		return WebResponse{}, sanitizeWebError(deadlineCause(runCtx, err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.ContentLength > c.maxBodyBytes {
		return WebResponse{}, ErrBodyTooLarge
	}
	if err := c.streamEvents(req, resp); err != nil {
		return WebResponse{}, deadlineCause(runCtx, err)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBodyBytes+1))
	if err != nil {
		return WebResponse{}, fmt.Errorf("read response: %w", sanitizeWebError(deadlineCause(runCtx, err)))
	}
	if int64(len(data)) > c.maxBodyBytes {
		return WebResponse{}, ErrBodyTooLarge
	}

	finalURL := u.String()
	if resp.Request != nil && resp.Request.URL != nil {
		fu := *resp.Request.URL
		fu.User = nil
		finalURL = fu.String()
	}
	return WebResponse{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		FinalURL:    finalURL,
		Header:      resp.Header.Clone(),
		Body:        data,
	}, nil
}

// deadlineCause returns context.DeadlineExceeded in place of err when the fetch
// ran out of time: Go's HTTP/2 transport reports only that the context was
// canceled.
func deadlineCause(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return err
}

// fetchClock is the time budget of one Fetch: it cancels the fetch with
// context.DeadlineExceeded when the budget is used up.
type fetchClock struct {
	timer    *time.Timer
	deadline time.Time
}

func startFetchClock(budget time.Duration, cancel context.CancelCauseFunc) *fetchClock {
	return &fetchClock{
		timer:    time.AfterFunc(budget, func() { cancel(context.DeadlineExceeded) }),
		deadline: time.Now().Add(budget),
	}
}

// pausedDuring wraps a hop check so that the time it takes does not count, and
// the time left stays what it was. Redirects are checked one after another.
func (k *fetchClock) pausedDuring(onHop func(context.Context, *url.URL, bool) error) func(context.Context, *url.URL, bool) error {
	if onHop == nil {
		return nil
	}
	return func(ctx context.Context, target *url.URL, isRedirect bool) error {
		if !k.timer.Stop() {
			return context.DeadlineExceeded
		}
		left := time.Until(k.deadline)
		err := onHop(ctx, target, isRedirect)
		k.deadline = time.Now().Add(left)
		k.timer.Reset(left)
		return err
	}
}

func (c *WebClient) checkRedirect(nextReq *http.Request, via []*http.Request) error {
	st, _ := nextReq.Context().Value(webReqCtxKey{}).(*webReqState)
	if c.noRedirects || (st != nil && st.noRedirects) {
		return http.ErrUseLastResponse
	}
	if len(via) > c.maxRedirects {
		return fmt.Errorf("%w: exceeded maximum of %d redirects", ErrTooManyRedirects, c.maxRedirects)
	}
	if nextReq.URL == nil {
		return errors.New("redirect target is missing URL")
	}
	if err := encodeURL(nextReq.URL); err != nil {
		return errors.New("redirect target has an invalid host")
	}

	// Never forward cookies or credentials on redirect hops.
	nextReq.Header.Del("Cookie")
	nextReq.Header.Del("Authorization")

	var prevURL *url.URL
	if len(via) > 0 {
		prevURL = via[len(via)-1].URL
	}

	firstWasLoopback := st != nil && st.firstWasLoopback

	reqLoopback, err := c.validateHopURL(nextReq.URL, prevURL, firstWasLoopback)
	if err != nil {
		return err
	}
	if st != nil && st.onHop != nil {
		if hopErr := st.onHop(nextReq.Context(), nextReq.URL, true); hopErr != nil {
			return hopErr
		}
	}
	if st != nil {
		forbidLoopback := !firstWasLoopback
		if _, pinErr := c.pinAndCheckHost(nextReq.Context(), st, nextReq.URL.Hostname(), reqLoopback, forbidLoopback); pinErr != nil {
			return pinErr
		}
	}
	return nil
}

func (c *WebClient) loopbackPermitted() bool {
	return !c.noLoopback && (c.allowLoopback || c.allowPrivate)
}

// DialGuarded opens a TCP connection to addr (host:port) under the same
// resolution and address checks as Fetch: every resolved address must be
// permitted, and the socket goes to the checked IP, so a second DNS answer
// (rebinding) cannot redirect it.
func (c *WebClient) DialGuarded(ctx context.Context, addr string) (net.Conn, error) {
	return c.guardedDialContext(ctx, "tcp", addr)
}

func (c *WebClient) guardedDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("split host/port: %w", err)
	}
	st, _ := ctx.Value(webReqCtxKey{}).(*webReqState)
	direct := st == nil // DialGuarded, not a request of Fetch
	if direct {
		st = &webReqState{pinned: make(map[string]pinnedEntry, 1)}
	}
	forbidLoopback := !st.firstWasLoopback && !c.loopbackPermitted()
	if direct && !c.allowPrivate {
		// As in CheckURL: AllowLoopback is for an address that says it is this
		// machine, not for any name that resolves here.
		forbidLoopback = forbidLoopback || !isSyntacticLoopbackHost(host)
	}
	pinned, err := c.pinAndCheckHost(ctx, st, host, false, forbidLoopback)
	if err != nil {
		return nil, err
	}
	// Re-verify the exact pinned IPs immediately before opening the socket.
	if err := c.checkAddrs(pinned.addrs, pinned.requireLoopback, pinned.forbidLoopback); err != nil {
		return nil, err
	}
	var firstErr error
	for _, ip := range pinned.addrs {
		conn, err := c.rawDial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		firstErr = cmp.Or(firstErr, err)
	}
	return nil, firstErr
}

// checkAddrs applies checkAddr to all of addrs.
func (c *WebClient) checkAddrs(addrs []netip.Addr, requireLoopback, forbidLoopback bool) error {
	for _, ip := range addrs {
		if err := c.checkAddr(ip, requireLoopback, forbidLoopback); err != nil {
			return err
		}
	}
	return nil
}

func (c *WebClient) pinAndCheckHost(
	ctx context.Context,
	st *webReqState,
	rawHost string,
	requireLoopback bool,
	forbidLoopback bool,
) (pinnedEntry, error) {
	if strings.ContainsRune(rawHost, '%') {
		return pinnedEntry{}, fmt.Errorf("%w: zone-scoped address is refused", ErrDisallowedAddress)
	}
	hostKey := normalizeHostKey(rawHost)
	if hostKey == "" {
		return pinnedEntry{}, fmt.Errorf("%w: empty host", ErrDisallowedAddress)
	}

	st.mu.Lock()
	existing, ok := st.pinned[hostKey]
	st.mu.Unlock()
	if ok {
		reqLoop := existing.requireLoopback || requireLoopback
		forbidLoop := existing.forbidLoopback || forbidLoopback
		if err := c.checkAddrs(existing.addrs, reqLoop, forbidLoop); err != nil {
			return pinnedEntry{}, err
		}
		updated := pinnedEntry{addrs: existing.addrs, requireLoopback: reqLoop, forbidLoopback: forbidLoop}
		st.mu.Lock()
		st.pinned[hostKey] = updated
		st.mu.Unlock()
		return updated, nil
	}

	var addrs []netip.Addr
	if literal, err := netip.ParseAddr(hostKey); err == nil {
		if literal.Is4In6() {
			return pinnedEntry{}, fmt.Errorf("%w: IPv4-mapped IPv6 address %s is refused", ErrDisallowedAddress, hostKey)
		}
		addrs = []netip.Addr{literal}
	} else {
		resolved, lookupErr := c.lookupAddr(ctx, hostKey)
		if lookupErr != nil {
			// A resolver reports only its own cancellation; the cause of
			// the context says when that was the timeout.
			return pinnedEntry{}, cmp.Or(context.Cause(ctx), lookupErr)
		}
		addrs = resolved
	}
	if len(addrs) == 0 {
		return pinnedEntry{}, fmt.Errorf("%w: %s resolved to no addresses", ErrDisallowedAddress, hostKey)
	}

	syntacticLoopback := isSyntacticLoopbackHost(hostKey)
	for _, ip := range addrs {
		if !syntacticLoopback && ip.Is4In6() {
			return pinnedEntry{}, fmt.Errorf("%w: IPv4-mapped IPv6 record for %s is refused", ErrDisallowedAddress, hostKey)
		}
	}
	if err := c.checkAddrs(addrs, requireLoopback, forbidLoopback); err != nil {
		return pinnedEntry{}, err
	}

	entry := pinnedEntry{
		addrs:           addrs,
		requireLoopback: requireLoopback,
		forbidLoopback:  forbidLoopback,
	}
	st.mu.Lock()
	if prev, raced := st.pinned[hostKey]; raced {
		entry = prev
	} else {
		st.pinned[hostKey] = entry
	}
	st.mu.Unlock()
	return entry, nil
}

func (c *WebClient) validateHopURL(u *url.URL, prev *url.URL, firstWasLoopback bool) (requireLoopback bool, err error) {
	if u == nil {
		return false, errors.New("missing URL")
	}
	if u.User != nil {
		return false, ErrCredentialsInURL
	}
	if strings.ContainsRune(u.Host, '%') {
		return false, fmt.Errorf("%w: zone-scoped address is refused", ErrDisallowedAddress)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "https" && scheme != "http" {
		return false, fmt.Errorf("%w: %q (only https, or http to a server on this machine)", ErrDisallowedScheme, scheme)
	}
	host := normalizeHostKey(u.Hostname())
	if host == "" {
		return false, errors.New("URL host is required")
	}

	if prev != nil && strings.EqualFold(prev.Scheme, "https") && scheme == "http" {
		return false, fmt.Errorf("%w: redirect from https to http is refused", ErrDisallowedScheme)
	}

	loopbackHost := isSyntacticLoopbackHost(host)
	forbidLoopback := prev != nil && !firstWasLoopback

	if scheme == "http" {
		if !loopbackHost {
			return false, fmt.Errorf("%w: http is allowed only for loopback targets", ErrDisallowedScheme)
		}
		if forbidLoopback || !c.loopbackPermitted() {
			return false, fmt.Errorf("%w: loopback target %s is refused", ErrDisallowedAddress, host)
		}
		return true, nil
	}

	if loopbackHost && (forbidLoopback || !c.loopbackPermitted()) {
		return false, fmt.Errorf("%w: loopback target %s is refused", ErrDisallowedAddress, host)
	}
	if ip, pErr := netip.ParseAddr(host); pErr == nil {
		if ip.Is4In6() {
			return false, fmt.Errorf("%w: IPv4-mapped IPv6 address %s is refused", ErrDisallowedAddress, host)
		}
		if err := c.checkAddr(ip, false, forbidLoopback); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (c *WebClient) checkAddr(raw netip.Addr, requireLoopback, forbidLoopback bool) error {
	isLoopback, isNonPublic := classifyAddr(raw)
	if requireLoopback && !isLoopback {
		return fmt.Errorf("%w: http loopback target resolved to non-loopback address %s", ErrDisallowedAddress, raw)
	}
	if isLoopback {
		if forbidLoopback || !c.loopbackPermitted() {
			return fmt.Errorf("%w: loopback address %s is refused", ErrDisallowedAddress, raw)
		}
		return nil
	}
	if isNonPublic && !c.allowPrivate {
		return fmt.Errorf("%w: private or reserved address %s is refused", ErrDisallowedAddress, raw)
	}
	return nil
}

func classifyAddr(raw netip.Addr) (isLoopback, isNonPublic bool) {
	if !raw.IsValid() || raw.Zone() != "" {
		return false, true
	}
	addr := raw.Unmap()
	if addr.IsLoopback() {
		return true, true
	}
	if addr.IsUnspecified() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || !addr.IsGlobalUnicast() {
		return false, true
	}
	if addr.Is4() {
		for _, pfx := range nonPublicIPv4Prefixes {
			if pfx.Contains(addr) {
				return false, true
			}
		}
		return false, false
	}
	for _, pfx := range nonPublicIPv6Prefixes {
		if pfx.Contains(addr) {
			return false, true
		}
	}
	return false, false
}

func normalizeHostKey(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func isSyntacticLoopbackHost(rawHost string) bool {
	h := normalizeHostKey(rawHost)
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && !ip.Is4In6() && ip.Zone() == "" && ip.IsLoopback()
}

// ParseWebURL reads the address of a web page as a person writes it, or a page that is not careful: a
// letter or a space that may not go over the wire as it is comes back encoded, as a browser has it.
func ParseWebURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("URL is required")
	}
	if hasRawAuthorityAt(trimmed) {
		return nil, ErrCredentialsInURL
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid URL %q", RedactURL(trimmed))
	}
	if u.User != nil {
		return nil, ErrCredentialsInURL
	}
	if s := strings.ToLower(u.Scheme); s != "" && s != "https" && s != "http" {
		return nil, fmt.Errorf("%w: %q (only https, or http to a server on this machine)", ErrDisallowedScheme, s)
	}
	if u.Scheme == "" || u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("URL %q must be an absolute URL with a host", RedactURL(trimmed))
	}
	if err := encodeURL(u); err != nil {
		return nil, fmt.Errorf("invalid host in URL %q", RedactURL(trimmed))
	}
	return u, nil
}

// encodeURL encodes what net/url leaves as it is and no request may hold. Any check of the host comes
// after it: some letters only look different from the digits of an address, and are read as these.
func encodeURL(u *url.URL) (err error) {
	u.RawQuery = encodeQuery(u.RawQuery)
	u.Host, err = asciiHost(u.Host)
	return err
}

// encodeQuery encodes the letters and spaces of a query, as a browser does: with a space in its
// first line, servers answer a request with 400 or hang up.
func encodeQuery(query string) string {
	var b strings.Builder
	for i := range len(query) {
		if c := query[i]; c <= ' ' || c >= 0x7f || strings.IndexByte(`"<>`, c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// asciiHost returns a host in the letters that DNS knows, as xn--hu-gia for one written with
// accents. net/http can do that, and shows it only in the Host line of a request.
func asciiHost(host string) (string, error) {
	host = norm.NFKC.String(host)
	if strings.ContainsAny(host, `/\?#@`) { // from wide ones: whoever reads the address anew finds another host
		return "", errors.New("host holds a delimiter")
	}
	if strings.IndexFunc(host, func(r rune) bool { return r >= 0x80 }) < 0 {
		return host, nil
	}
	var sent bytes.Buffer
	if err := (&http.Request{Host: strings.ToLower(host), URL: &url.URL{Path: "/"}}).Write(&sent); err != nil {
		return "", err
	}
	req, err := http.ReadRequest(bufio.NewReader(&sent))
	if err != nil {
		return "", err
	}
	return req.Host, nil
}

func hasRawAuthorityAt(raw string) bool {
	schemeSep := strings.Index(raw, "://")
	if schemeSep < 0 {
		return false
	}
	rest := raw[schemeSep+3:]
	authEnd := strings.IndexAny(rest, "/?#")
	if authEnd < 0 {
		authEnd = len(rest)
	}
	return strings.IndexByte(rest[:authEnd], '@') >= 0
}

func sanitizeWebError(err error) error {
	if err == nil {
		return nil
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		cp := *urlErr
		cp.URL = RedactURL(cp.URL)
		return &cp
	}
	return err
}

// IsLoopbackHost reports whether rawHost is syntactically localhost,
// *.localhost, or an unmapped loopback IP literal without a zone.
func IsLoopbackHost(rawHost string) bool {
	return isSyntacticLoopbackHost(rawHost)
}

// ValidateWebTargetURL validates rawURL under WebClient's scheme, credential,
// loopback, DNS-resolution, and non-public IP guards without issuing an HTTP
// request. When lookup is nil, net.DefaultResolver.LookupNetIP is used.
func ValidateWebTargetURL(
	ctx context.Context,
	rawURL string,
	allowLoopback bool,
	allowPrivate bool,
	lookup func(ctx context.Context, host string) ([]netip.Addr, error),
) (*url.URL, error) {
	wc := &WebClient{
		allowLoopback: allowLoopback,
		allowPrivate:  allowPrivate,
		lookupAddr:    lookup,
	}
	if wc.lookupAddr == nil {
		wc.lookupAddr = func(c context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(c, "ip", host)
		}
	}
	return wc.CheckURL(ctx, rawURL)
}

// ParseWebTargetURL makes those checks of ValidateWebTargetURL that need no DNS:
// the scheme, credentials, and an IP address given as the host.
func ParseWebTargetURL(rawURL string, allowLoopback, allowPrivate bool) (*url.URL, error) {
	u, _, err := (&WebClient{allowLoopback: allowLoopback, allowPrivate: allowPrivate}).parseTarget(rawURL)
	return u, err
}

func (c *WebClient) parseTarget(rawURL string) (u *url.URL, requireLoopback bool, err error) {
	if u, err = ParseWebURL(rawURL); err != nil {
		return nil, false, err
	}
	if requireLoopback, err = c.validateHopURL(u, nil, isSyntacticLoopbackHost(u.Hostname())); err != nil {
		return nil, false, err
	}
	return u, requireLoopback, nil
}

// CheckURL applies the checks that Fetch makes before it connects to rawURL.
func (c *WebClient) CheckURL(ctx context.Context, rawURL string) (*url.URL, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	u, reqLoopback, err := c.parseTarget(rawURL)
	if err != nil {
		return nil, err
	}
	firstLoopback := isSyntacticLoopbackHost(u.Hostname())
	st := &webReqState{
		firstWasLoopback: firstLoopback,
		pinned:           make(map[string]pinnedEntry, 1),
	}
	forbidLoopback := !firstLoopback && !c.allowPrivate
	if _, err := c.pinAndCheckHost(ctx, st, u.Hostname(), reqLoopback, forbidLoopback); err != nil {
		return nil, err
	}
	return u, nil
}
