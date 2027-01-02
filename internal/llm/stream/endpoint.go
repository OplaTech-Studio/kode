// Package stream is what every model protocol shares: it sends the request,
// tries again while nothing of the answer was seen, watches and bounds the
// stream, and turns a refusal into an *llm.APIError. A protocol's package adds
// how its requests are built and how its answers are read.
package stream

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/logging"
)

const (
	// MaxFrameBytes is the most one event of a stream may hold.
	MaxFrameBytes = 4 << 20

	// A provider that answers "not now" is asked up to ten times, for about a
	// minute in all: a gateway may shut it out for half a minute after an error.
	chatAttempts  = 10
	chatBaseDelay = 500 * time.Millisecond
	chatMaxDelay  = 32 * time.Second
	// Three times is enough where another model takes over, where no server
	// has answered yet, for embeddings, and for an answer that breaks off, which
	// costs its tokens each time.
	fewAttempts = 3
	// maxPauseBeside is the longest wait a provider may ask for where another model
	// takes over. A short one is better than a prompt cache lost.
	maxPauseBeside = 10 * time.Second
	// maxSilenceBeside is how long one may say nothing there before the first word. A
	// long prompt that is not cached takes a while.
	maxSilenceBeside = 90 * time.Second
	// maxOutage is how long a provider that has answered before is waited for: the
	// network comes back, and a run may last all night.
	maxOutage = 2 * time.Hour
	// The same for one that has not answered yet, see outage.
	noNetwork = 10 * time.Minute
	wakingUp  = 20 * time.Second
	// maxQuotaWait is how long a used-up quota is waited for when nobody is there,
	// asking every quotaPause: the windows of plans are often five hours.
	maxQuotaWait       = 6 * time.Hour
	quotaPause         = 5 * time.Minute
	defaultIdleTimeout = 300 * time.Second
	maxErrorBodyBytes  = 64 * 1024
	maxEmbeddingBytes  = 32 << 20
	// minRedactedKey keeps a placeholder key such as "x", as local servers
	// take, from cutting every message to pieces.
	minRedactedKey = 8

	getTimeout = 5 * time.Second
	// listTimeout is for a list of models, which can have 2 MB. Nobody waits for it but who looks at it.
	listTimeout = 20 * time.Second
	// OpenRouter's full list, descriptions included, is a few MiB.
	maxGetBytes = 16 << 20
)

// Endpoint is one provider's HTTP endpoint. Make it with New.
type Endpoint struct {
	Protocol       string // as in the config; marks the state of its answers
	BaseURL        string
	APIKey         config.Secret
	AlsoSecret     []config.Secret // kept out of errors and the log, as APIKey is
	APIKeyEnv      string          // named in the error when the key is missing
	HTTPClient     *httpclient.Client
	IdleTimeout    time.Duration
	RetryBaseDelay time.Duration
	RetryMaxDelay  time.Duration
	QuotaPause     time.Duration
	MaxSilence     time.Duration // beside a model that takes over

	answered *atomic.Bool // the provider took a request before
}

// awayStatuses are the answers for a provider that is not there: another try
// costs nothing, and what is asked is not the reason.
var awayStatuses = []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529}

// New returns e with the defaults for what it leaves out.
func New(e Endpoint) *Endpoint {
	e.BaseURL = strings.TrimRight(strings.TrimSpace(e.BaseURL), "/")
	if e.HTTPClient == nil {
		e.HTTPClient = httpclient.New()
	}
	if e.IdleTimeout <= 0 {
		e.IdleTimeout = defaultIdleTimeout
	}
	e.answered = new(atomic.Bool)
	return &e
}

// Post returns a request with a JSON body. accept is the media type of the
// answer. The key goes into header, never into url, which errors print.
func Post(ctx context.Context, url, accept string, header http.Header, payload []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)
	return req, nil
}

// takeNone are the protocols in which a model can be told not to reason.
var takeNone = []string{config.ProtocolOpenAI, config.ProtocolAzure, config.ProtocolResponses, config.ProtocolDeepSeek}

// Chat streams one answer. build makes the request of each attempt, and the
// answer must have the media type it accepts. decode reads the stream into the
// reply and returns nil only when it came to its proper end. A message has a
// State in build only when this protocol and model made it. A provider that
// refuses the response schema is asked again without it.
func (e *Endpoint) Chat(
	ctx context.Context,
	req llm.ChatRequest,
	onEvent func(llm.StreamEvent) error,
	build func(context.Context, llm.ChatRequest) (*http.Request, error),
	decode func(io.Reader, *Reply) error,
) (llm.ChatResponse, error) {
	if err := e.checkAPIKey(); err != nil {
		return llm.ChatResponse{}, err
	}
	req.Messages = e.ownState(req.Messages, req.Model)
	if req.ReasoningEffort == "none" && !slices.Contains(takeNone, e.Protocol) {
		req.ReasoningEffort = "minimal" // the least the others know
	}
	var resp llm.ChatResponse
	var reply *Reply
	tries := patience{endpoint: e, hasFallback: req.HasFallback, patient: req.Patient}
	err := httpclient.Retry(ctx, func(attemptCtx context.Context) error {
		reply = &Reply{onEvent: onEvent, redact: e.redact, again: onEvent == nil || llm.RetryNoticeFromContext(ctx) != nil}
		err := e.streamOnce(attemptCtx, req, reply, build, decode)
		cut := errors.Is(err, errLoops)
		if reply.ended = err == nil; reply.ended || cut {
			resp, err = reply.response(e.Protocol, req.Model)
		}
		if err == nil && cut {
			resp.Usage, resp.HasUsage = reply.spent(nil)
		}
		if err == nil {
			return nil
		}
		if usage, known := reply.spent(err); known {
			if stop := llm.CountFailedAnswer(ctx, usage); stop != nil && ctx.Err() == nil {
				return fmt.Errorf("%w (the last answer failed: %s)", stop, apiError(ctx, err, req.Model).Error())
			}
		}
		return err
	}, append(e.retryOptions(math.MaxInt, chatBaseDelay, chatMaxDelay),
		httpclient.WithRetryIf(func(err error) bool { return tries.again(reply, err, llm.WaitsForQuota(ctx)) }),
		httpclient.WithPause(tries.pause),
		httpclient.WithOnRetry(func(_, _ int, delay time.Duration, err error) {
			if notice := llm.RetryNoticeFromContext(ctx); notice != nil {
				notice(tries.next(delay, err))
			}
		}),
	)...)
	if err != nil {
		err = apiError(ctx, err, req.Model)
		if len(req.ResponseSchema) > 0 && refusesRequest(err) {
			req.ResponseSchema = nil
			return e.Chat(ctx, req, onEvent, build, decode)
		}
		return llm.ChatResponse{}, err
	}
	return resp, nil
}

// patience counts the failures of one request and says how often it is sent.
type patience struct {
	endpoint      *Endpoint
	hasFallback   bool
	patient       bool
	tries, costly int
	away          time.Time // since when the provider is out of reach
	quota         time.Time // since when its quota is waited for
}

func (p *patience) most() int {
	if p.hasFallback {
		return fewAttempts
	}
	return chatAttempts
}

// again reports whether the request that ended with err is worth another try.
// quotaWait allows it to wait for a used-up quota.
func (p *patience) again(reply *Reply, err error, quotaWait bool) bool {
	if reply.begun || errors.Is(err, llm.ErrSilent) || !httpclient.IsRetryableError(err) && !p.spoiled(err) {
		return false
	}
	if p.waits(reply, err) {
		if p.away.IsZero() {
			p.away = time.Now()
		}
		return time.Since(p.away) < p.outage(err)
	}
	p.away = time.Time{}
	p.tries++
	status, notNow := errors.AsType[*httpclient.StatusError](err)
	if notNow && quotaWait && p.patient && p.usedUp(status) {
		if p.quota.IsZero() {
			p.quota = time.Now()
		}
		return time.Since(p.quota) < maxQuotaWait
	}
	if !notNow || status.StatusCode == http.StatusBadRequest || reply.received > 0 || reply.Usage != nil {
		p.costly++
	}
	return p.tries < p.most() && p.costly < fewAttempts
}

// spoiled reports whether err is about one answer of a provider that has given good ones: it
// stopped in the middle, or cannot be read. Hours of work must not end there. A model that
// takes over does so when the answer stopped.
func (p *patience) spoiled(err error) bool {
	_, broken := errors.AsType[*json.SyntaxError](err)
	return p.patient && p.endpoint.answered.Load() &&
		(broken || errors.Is(err, llm.ErrGarbled) || errors.Is(err, llm.ErrInvalidStreamContentType) || errors.Is(err, llm.ErrStreamIdleTimeout) && !p.hasFallback)
}

// waits reports whether the provider will be back. Without a connection there is
// no other model either, so a fallback, which would stay in its place, does not
// take over then.
func (p *patience) waits(reply *Reply, err error) bool {
	_, answered := errors.AsType[*httpclient.StatusError](err)
	return p.patient && p.outage(err) > 0 && reply.neverReached(err) && (!answered || !p.hasFallback)
}

// outage is how long err is waited out. For a provider that has never answered, only
// what the network does: a name server that is silent has nothing to do with the
// address, and a laptop that has just woken up knows no name for some seconds.
func (p *patience) outage(err error) time.Duration {
	if p.endpoint.answered.Load() {
		return maxOutage
	}
	name, ok := errors.AsType[*net.DNSError](err)
	switch {
	case !ok:
		return 0
	case name.IsNotFound:
		return wakingUp
	}
	return noNetwork
}

// usedUp reports whether a refusal is about a quota that comes back, and not
// about too many requests at once or an account without credit.
func (p *patience) usedUp(status *httpclient.StatusError) bool {
	_, soon := httpclient.PauseFor(0, status)
	return status.StatusCode == http.StatusTooManyRequests && (!soon || p.tries >= p.most()) &&
		!p.hasFallback && !llm.BillingBlocked(status.Body)
}

// pause is how long to wait before the next try.
func (p *patience) pause(delay time.Duration, err error) (time.Duration, bool) {
	asked, ok := httpclient.PauseFor(delay, err)
	if status, refused := errors.AsType[*httpclient.StatusError](err); refused && p.hasFallback {
		return asked, ok && status.RetryAfter <= maxPauseBeside
	}
	if p.quota.IsZero() {
		return asked, ok || !p.away.IsZero() && asked < maxOutage // it says how long it will be away
	}
	return max(asked, p.shortest()), asked < maxQuotaWait
}

func (p *patience) shortest() time.Duration { return cmp.Or(p.endpoint.QuotaPause, quotaPause) }

// next describes the try that comes after delay.
func (p *patience) next(delay time.Duration, err error) llm.Retry {
	next := llm.Retry{Delay: delay, Err: err}
	switch {
	case !p.away.IsZero():
		next.Left = p.outage(err) - time.Since(p.away)
	case !p.quota.IsZero():
		next.Left = maxQuotaWait - time.Since(p.quota)
	default:
		next.Attempt, next.Most, next.Left = p.tries+1, p.most(), delay
		if p.costly > 0 {
			next.Most = min(next.Most, p.tries+fewAttempts-p.costly)
		}
		e := p.endpoint
		for failed := p.tries; failed < next.Most-1; failed++ {
			longest := httpclient.LongestBackoff(failed, cmp.Or(e.RetryBaseDelay, chatBaseDelay), cmp.Or(e.RetryMaxDelay, chatMaxDelay))
			asked, _ := httpclient.PauseFor(longest, err)
			next.Left += asked
		}
	}
	next.Left = max(next.Left, delay)
	return next
}

// ownState returns messages without the state that another protocol or model
// made.
func (e *Endpoint) ownState(messages []llm.Message, model string) []llm.Message {
	out := slices.Clone(messages)
	for i, m := range out {
		if s := m.State; s != nil && (s.Protocol != e.Protocol || s.Model != model) {
			out[i].State = nil
		}
	}
	return out
}

func (e *Endpoint) streamOnce(
	ctx context.Context,
	req llm.ChatRequest,
	reply *Reply,
	build func(context.Context, llm.ChatRequest) (*http.Request, error),
	decode func(io.Reader, *Reply) error,
) error {
	reqCtx, cancelReq := context.WithCancelCause(ctx)
	defer cancelReq(nil)
	reqCtx = httptrace.WithClientTrace(reqCtx, &httptrace.ClientTrace{WroteHeaders: func() { reply.sent.Store(true) }})

	httpReq, err := build(reqCtx, req)
	if err != nil {
		return err
	}
	heard := func() bool { return true }
	if req.HasFallback {
		silence := time.AfterFunc(cmp.Or(e.MaxSilence, maxSilenceBeside), func() { cancelReq(llm.ErrSilent) })
		defer silence.Stop()
		heard = silence.Stop
	}
	resp, err := e.HTTPClient.Do(httpReq)
	if err != nil {
		if errors.Is(context.Cause(reqCtx), llm.ErrSilent) {
			return llm.ErrSilent
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	watchdog := newIdleWatchdogReader(ctx, reqCtx, cancelReq, &firstWord{Reader: resp.Body, heard: heard, lineStart: true}, e.IdleTimeout)
	defer watchdog.Stop()
	if !isSuccess(resp) {
		// The whole bounded body: apiError parses the message out of it and
		// logs it; a cut body is no longer valid JSON.
		body, _ := io.ReadAll(io.LimitReader(watchdog, maxErrorBodyBytes))
		return e.statusError(resp, body)
	}
	if err := verifyContentType(resp, httpReq.Header.Get("Accept")); err != nil {
		// Some providers refuse with a 200, and only the body says why.
		if kind := resp.Header.Get("Content-Type"); strings.HasPrefix(kind, "application/json") || strings.HasPrefix(kind, "text/html") {
			body, _ := io.ReadAll(io.LimitReader(watchdog, maxErrorBodyBytes))
			said, _, _ := llm.ParseAPIErrorBody(e.redact(string(body)))
			err = fmt.Errorf("%w: %s", err, cmp.Or(said, "nothing in it"))
		}
		return err
	}
	reply.taken = true
	e.answered.Store(true)
	return decode(watchdog, reply)
}

// Embed sends an embeddings request and decodes the JSON answer into out.
func (e *Endpoint) Embed(ctx context.Context, model string, out any, build func(context.Context) (*http.Request, error)) error {
	if err := e.checkAPIKey(); err != nil {
		return err
	}
	err := httpclient.Retry(ctx, func(attemptCtx context.Context) error {
		reqCtx, cancelReq := context.WithCancelCause(attemptCtx)
		defer cancelReq(nil)
		req, err := build(reqCtx)
		if err != nil {
			return err
		}
		resp, err := e.HTTPClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		watchdog := newIdleWatchdogReader(attemptCtx, reqCtx, cancelReq, resp.Body, e.IdleTimeout)
		defer watchdog.Stop()
		data, err := io.ReadAll(io.LimitReader(watchdog, maxEmbeddingBytes))
		if err != nil {
			return fmt.Errorf("read embeddings response: %w", err)
		}
		if !isSuccess(resp) {
			return e.statusError(resp, data[:min(len(data), maxErrorBodyBytes)])
		}
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode embeddings response: %w", err)
		}
		return nil
	}, e.retryOptions(fewAttempts, 0, 0)...)
	return apiError(ctx, err, model)
}

// GetStatusError is the HTTP status of an answer to Get that is no success.
type GetStatusError struct {
	Path   string
	Status int
}

func (e GetStatusError) Error() string {
	return fmt.Sprintf("GET %s answered HTTP %d", e.Path, e.Status)
}

// ListModels returns the body of the provider's model list.
func (e *Endpoint) ListModels(ctx context.Context, address string, header http.Header) ([]byte, error) {
	return e.ask(ctx, listTimeout, http.MethodGet, "/models", address, header, "")
}

// Get returns what the provider tells at address, which errors call path. The
// header (the key) is sent only where config.CheckBaseURL lets kode send it
// (https, or http to this machine). Redirects are never followed and the body
// is bounded.
func (e *Endpoint) Get(ctx context.Context, path, address string, header http.Header) ([]byte, error) {
	return e.ask(ctx, getTimeout, http.MethodGet, path, address, header, "")
}

// Post is Get for an address that takes its question as JSON.
func (e *Endpoint) Post(ctx context.Context, path, address string, header http.Header, question string) ([]byte, error) {
	return e.ask(ctx, getTimeout, http.MethodPost, path, address, header, question)
}

func (e *Endpoint) ask(ctx context.Context, wait time.Duration, method, path, address string, header http.Header, body string) ([]byte, error) {
	if err := config.CheckBaseURL(address); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	what := method + " " + path
	req, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", what, err)
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Accept", "application/json")
	resp, err := e.HTTPClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%s timed out", what)
		}
		if at, ok := errors.AsType[*url.Error](err); ok {
			err = at.Err // without the method and the address again
		}
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if !isSuccess(resp) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, GetStatusError{Path: path, Status: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", what, err)
	}
	if len(data) > maxGetBytes {
		return nil, fmt.Errorf("%s answered more than %d MiB", what, maxGetBytes>>20)
	}
	return data, nil
}

func (e *Endpoint) retryOptions(attempts int, base, longest time.Duration) []httpclient.RetryOption {
	return []httpclient.RetryOption{
		httpclient.WithMaxAttempts(attempts),
		httpclient.WithBaseDelay(cmp.Or(e.RetryBaseDelay, base)),
		httpclient.WithMaxDelay(cmp.Or(e.RetryMaxDelay, longest)),
	}
}

// checkAPIKey refuses to call a remote provider without a key: it would answer
// 401 anyway, after the prompt (and the code in it) has already been sent.
// Local servers such as Ollama on localhost need no key.
func (e *Endpoint) checkAPIKey() error {
	if !e.APIKey.IsEmpty() || config.IsLoopbackURL(e.BaseURL) {
		return nil
	}
	env := e.APIKeyEnv
	if env == "" {
		env = "the provider's api_key_env"
	}
	return fmt.Errorf("%w: run kode init (or /setup), or set %s in your environment or ~/.kode/.env (run /doctor to check)", llm.ErrNoAPIKey, env)
}

// redact takes the secrets of e out of a text of the provider, which may repeat them.
func (e *Endpoint) redact(s string) string {
	return Redact(Redact(s, e.APIKey), e.AlsoSecret...)
}

// Redact is s without the secrets in it.
func Redact(s string, secrets ...config.Secret) string {
	for _, secret := range secrets {
		if v := secret.Value(); len(v) >= minRedactedKey {
			s = strings.ReplaceAll(s, v, secret.String())
		}
	}
	return s
}

func (e *Endpoint) statusError(resp *http.Response, body []byte) error {
	status := httpclient.NewStatusError(resp, e.redact(strings.TrimSpace(string(body))))
	status.RetryAfter = cmp.Or(status.RetryAfter, namedPause(resp.StatusCode, status.Body))
	if llm.OverTheRate(status.Body) || resp.StatusCode == http.StatusTooManyRequests && llm.BillingBlocked(status.Body) {
		status.ShouldRetry = new(false)
	}
	if status.ShouldRetry == nil && resp.StatusCode == http.StatusBadRequest && strings.Contains(status.Body, `"bad_response_status_code"`) {
		// So a relay (one-api, new-api) reports a failure of the provider behind it
		// that it does not understand. The request may be fine and go through now.
		again := true
		status.ShouldRetry = &again
	}
	return status
}

func isSuccess(resp *http.Response) bool {
	return resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
}

// apiError turns a non-2xx answer into an *llm.APIError that prints only the
// provider's message, and writes the full body to the log file.
func apiError(ctx context.Context, err error, model string) error {
	status, ok := errors.AsType[*httpclient.StatusError](err)
	if !ok {
		return err
	}
	logging.FromContext(ctx).Warn("model API error",
		zap.Int("status", status.StatusCode),
		zap.String("model", model),
		zap.String("body", status.Body),
	)
	return llm.NewAPIError(status, model)
}

// refusesRequest reports whether err may be a provider's refusal of the
// response schema, which not every provider or model knows. Each words it its
// own way, so any refusal of the request is worth one more without it.
func refusesRequest(err error) bool {
	api, ok := errors.AsType[*llm.APIError](err)
	if !ok {
		return false
	}
	switch api.StatusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusNotImplemented:
		return true
	}
	return false
}

func verifyContentType(resp *http.Response, want string) error {
	rawHeader := resp.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(rawHeader)
	if err != nil || !strings.EqualFold(mediaType, want) {
		return fmt.Errorf("%w %s: got %q", llm.ErrInvalidStreamContentType, want, rawHeader)
	}
	return nil
}

type idleWatchdogReader struct {
	body    io.Reader
	timeout time.Duration
	// explain finds what a read error came from.
	explain func(error) error
	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

// firstWord is a body that calls heard when something of it has come. A comment, with
// which a gateway keeps the connection open, is none.
type firstWord struct {
	io.Reader
	heard                    func() bool
	lineStart, comment, done bool
}

func (r *firstWord) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	for _, b := range p[:n] {
		switch {
		case r.done:
			return n, err
		case b == '\n' || b == '\r':
			r.lineStart, r.comment = true, false
		case r.lineStart && b == ':':
			r.lineStart, r.comment = false, true
		case !r.comment:
			r.done = true
			r.heard()
		}
	}
	return n, err
}

// newIdleWatchdogReader ends the request of reqCtx, which was made from ctx, with
// cancel when its body has brought nothing for timeout.
func newIdleWatchdogReader(ctx, reqCtx context.Context, cancel context.CancelCauseFunc, body io.Reader, timeout time.Duration) *idleWatchdogReader {
	return &idleWatchdogReader{
		body:    body,
		timeout: timeout,
		timer:   time.AfterFunc(timeout, func() { cancel(llm.ErrStreamIdleTimeout) }),
		explain: func(readErr error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if cause := context.Cause(reqCtx); errors.Is(cause, llm.ErrStreamIdleTimeout) || errors.Is(cause, llm.ErrSilent) {
				return cause
			}
			return readErr
		},
	}
}

func (r *idleWatchdogReader) Read(p []byte) (int, error) {
	r.touch()
	n, err := r.body.Read(p)
	if n > 0 {
		r.touch()
	}
	if err != nil {
		err = r.explain(err)
	}
	return n, err
}

func (r *idleWatchdogReader) touch() {
	r.mu.Lock()
	if !r.stopped && r.timer != nil {
		r.timer.Reset(r.timeout)
	}
	r.mu.Unlock()
}

func (r *idleWatchdogReader) Stop() {
	r.mu.Lock()
	if !r.stopped {
		r.stopped = true
		if r.timer != nil {
			r.timer.Stop()
		}
	}
	r.mu.Unlock()
}
