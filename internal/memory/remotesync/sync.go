package remotesync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	defaultSyncTimeout = 3 * time.Second
	maxSyncBodyBytes   = 4 << 20
	// A fact has up to 17 KB of text, and an answer up to maxSyncBodyBytes.
	snapshotPageLimit = 200
	feedPageLimit     = 200
	outboxBatchLimit  = 64
	maxPagesPerSync   = 32
	defaultRetryBase  = 2 * time.Second
	maxRetryBackoff   = 5 * time.Minute
	maxFactsBackoff   = time.Minute
)

// errMissingAPIKey marks a configuration problem that retrying cannot fix.
var errMissingAPIKey = errors.New("remotesync: missing API key")

// ConfirmRequest describes a pending remote_repo_key association requiring user trust.
type ConfirmRequest struct {
	WorktreeRoot  string
	RemoteURL     string
	RemoteRepoKey string
	PreviousKey   string
	// PendingForPreviousKey counts queued memory writes bound to another key;
	// they are never sent to RemoteRepoKey.
	PendingForPreviousKey int
	// ServerFacts counts the facts that the project of PreviousKey has, those of
	// this machine included.
	ServerFacts int
}

// ConfirmDecision is the user's answer to a ConfirmRequest.
type ConfirmDecision struct {
	Trust bool
	// Renamed says that PreviousKey is the same project under its old name: what
	// it knew goes along.
	Renamed bool
	// DropPrevious deletes the PendingForPreviousKey rows; otherwise they stay
	// queued for their own key.
	DropPrevious bool
}

// CodeUploadRequest describes the first upload of the workspace's source code
// to kode server for RemoteRepoKey.
type CodeUploadRequest struct {
	WorktreeRoot  string
	RemoteURL     string
	RemoteRepoKey string
}

// errNewDatabase is a server that was made anew or restored under its address.
var errNewDatabase = errors.New("the memory server has another database than before; starting anew")

// ErrCodeUploadNotConsented is returned when source code upload has not been
// consented for the workspace key and server (declined, or no one can answer).
var ErrCodeUploadNotConsented = errors.New("source code upload to kode server is not confirmed for this workspace")

// Confirmer asks the user whether to link the workspace to a remote_repo_key on
// kode server, and separately whether its source code may be uploaded there.
type Confirmer interface {
	CanAnswer() bool
	ConfirmRemoteRepo(ctx context.Context, req ConfirmRequest) (ConfirmDecision, error)
	// ConfirmCodeUpload asks about the code and the conversations of a repository.
	ConfirmCodeUpload(ctx context.Context, req CodeUploadRequest) (bool, error)
	// ShareUnasked reports whether conversations may go to the server at remoteURL
	// without a question, and tells the user when they do.
	ShareUnasked(remoteURL string) bool
}

// Client speaks the kode_rest_v1 HTTP/JSON protocol exposed by memory-zone.
type Client struct {
	baseURL    string
	apiKey     config.Secret
	apiKeyEnv  string
	httpClient *httpclient.Client
	timeout    time.Duration
	maxBody    int // of an answer; 0 is maxSyncBodyBytes
}

// ClientOptions configures a kode_rest_v1 HTTP client.
type ClientOptions struct {
	BaseURL    string
	APIKey     config.Secret
	APIKeyEnv  string
	HTTPClient *httpclient.Client
	Timeout    time.Duration // of each request, 0 for what the context allows
}

// NewClient constructs a kode_rest_v1 REST client.
func NewClient(opts ClientOptions) *Client {
	hc := opts.HTTPClient
	if hc == nil {
		hc = httpclient.New()
	}
	return &Client{
		baseURL:    strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/"),
		apiKey:     opts.APIKey,
		apiKeyEnv:  opts.APIKeyEnv,
		httpClient: hc,
		timeout:    opts.Timeout,
	}
}

// ServerInfo is what a server says of itself. Older ones say nothing.
type ServerInfo struct {
	// Instance is the id of its database.
	Instance string `json:"instance"`
	// Features names what it can do besides the first version of the protocol.
	Features []string `json:"features"`
}

// EnsureProject provisions or verifies projectID on kode server (POST /projects).
func (c *Client) EnsureProject(ctx context.Context, projectID, name string) (ServerInfo, error) {
	reqBody := map[string]any{
		"id":   projectID,
		"name": name,
	}
	var info ServerInfo
	err := c.DoJSON(ctx, http.MethodPost, "/projects", reqBody, &info)
	return info, err
}

// AddEpisode queues an outbox episode with caller-supplied UUIDv7 job_id (POST /memory/add).
func (c *Client) AddEpisode(ctx context.Context, projectID string, entry memory.OutboxEntry) error {
	ts := entry.CreatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	reqBody := map[string]any{
		"project_id": projectID,
		"message":    entry.Message,
		"role":       "assistant",
		"timestamp":  ts.UTC().Format(time.RFC3339),
		"job_id":     entry.JobID,
	}
	if entry.SessionID != "" {
		reqBody["session_id"] = entry.SessionID
	}
	return c.DoJSON(ctx, http.MethodPost, "/memory/add", reqBody, nil)
}

// InvalidateEdge requests temporal invalidation of a server edge UUID
// (POST /edges/{uuid}/invalidate). One that is gone needs none.
func (c *Client) InvalidateEdge(ctx context.Context, edgeUUID, reason string) error {
	escaped := url.PathEscape(strings.TrimSpace(edgeUUID))
	if escaped == "" {
		return errors.New("edge uuid is required")
	}
	var body any
	if reason != "" {
		body = map[string]string{"reason": reason}
	}
	err := c.DoJSON(ctx, http.MethodPost, "/edges/"+escaped+"/invalidate", body, nil)
	if statusCode(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// SnapshotPage holds one page from GET /projects/{id}/facts/snapshot.
type SnapshotPage struct {
	FeedAfter  *int64
	NextCursor string
	Facts      []memory.ServerFact
}

// FetchSnapshotPage reads a page of current project facts from kode server.
func (c *Client) FetchSnapshotPage(ctx context.Context, projectID, cursor string, limit int) (SnapshotPage, error) {
	if limit <= 0 {
		limit = snapshotPageLimit
	}
	q := url.Values{}
	q.Set("limit", strconv.Itoa(limit))
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	route := "/projects/" + url.PathEscape(projectID) + "/facts/snapshot?" + q.Encode()

	var wire struct {
		FeedAfter  *int64        `json:"feed_after"`
		NextCursor *string       `json:"next_cursor"`
		Facts      []wireEdgeDTO `json:"facts"`
	}
	if err := c.DoJSON(ctx, http.MethodGet, route, nil, &wire); err != nil {
		return SnapshotPage{}, err
	}

	next := ""
	if wire.NextCursor != nil {
		next = strings.TrimSpace(*wire.NextCursor)
	}
	facts := make([]memory.ServerFact, 0, len(wire.Facts))
	for _, wf := range wire.Facts {
		if converted, ok := wf.toServerFact(); ok {
			facts = append(facts, converted)
		}
	}
	return SnapshotPage{
		FeedAfter:  wire.FeedAfter,
		NextCursor: next,
		Facts:      facts,
	}, nil
}

// FeedPage holds one batch from GET /projects/{id}/facts/feed?after=<seq>.
type FeedPage struct {
	Instance  string // see ServerInfo
	NextAfter int64
	HasMore   bool
	Changes   []memory.FeedChange
}

// FetchFeedPage reads ordered fact changes committed after afterSeq.
func (c *Client) FetchFeedPage(ctx context.Context, projectID string, afterSeq int64, limit int) (FeedPage, error) {
	if limit <= 0 {
		limit = feedPageLimit
	}
	q := url.Values{}
	q.Set("after", strconv.FormatInt(max(0, afterSeq), 10))
	q.Set("limit", strconv.Itoa(limit))
	route := "/projects/" + url.PathEscape(projectID) + "/facts/feed?" + q.Encode()

	var wire struct {
		Instance  string `json:"instance"`
		NextAfter int64  `json:"next_after"`
		HasMore   bool   `json:"has_more"`
		Changes   []struct {
			Seq  int64        `json:"seq"`
			Op   string       `json:"op"`
			UUID *string      `json:"uuid"`
			Fact *wireEdgeDTO `json:"fact"`
		} `json:"changes"`
	}
	if err := c.DoJSON(ctx, http.MethodGet, route, nil, &wire); err != nil {
		return FeedPage{}, err
	}

	changes := make([]memory.FeedChange, 0, len(wire.Changes))
	for _, ch := range wire.Changes {
		fc := memory.FeedChange{
			Seq: ch.Seq,
			Op:  ch.Op,
		}
		if ch.UUID != nil {
			fc.UUID = strings.TrimSpace(*ch.UUID)
		}
		if ch.Fact != nil {
			if converted, ok := ch.Fact.toServerFact(); ok {
				fc.Fact = &converted
			}
		}
		changes = append(changes, fc)
	}
	return FeedPage{
		Instance:  wire.Instance,
		NextAfter: wire.NextAfter,
		HasMore:   wire.HasMore,
		Changes:   changes,
	}, nil
}

type wireEdgeDTO struct {
	UUID      string  `json:"uuid"`
	Name      string  `json:"name"`
	Fact      string  `json:"fact"`
	Source    string  `json:"source"`
	Target    string  `json:"target"`
	CreatedAt *string `json:"created_at"`
	ValidAt   *string `json:"valid_at"`
	InvalidAt *string `json:"invalid_at"`
	ExpiredAt *string `json:"expired_at"`
}

func (w wireEdgeDTO) toServerFact() (memory.ServerFact, bool) {
	if strings.TrimSpace(w.UUID) == "" || strings.TrimSpace(w.Source) == "" || strings.TrimSpace(w.Target) == "" {
		return memory.ServerFact{}, false
	}
	validAt := parseWireTime(w.ValidAt)
	if validAt.IsZero() {
		validAt = parseWireTime(w.CreatedAt)
	}
	var invalidAt *time.Time
	if t := parseWireTime(w.InvalidAt); !t.IsZero() {
		invalidAt = &t
	} else if t := parseWireTime(w.ExpiredAt); !t.IsZero() {
		invalidAt = &t
	}
	return memory.ServerFact{
		UUID:      strings.TrimSpace(w.UUID),
		Source:    strings.TrimSpace(w.Source),
		Relation:  strings.TrimSpace(w.Name),
		Target:    strings.TrimSpace(w.Target),
		Fact:      strings.TrimSpace(w.Fact),
		ValidAt:   validAt,
		InvalidAt: invalidAt,
	}, true
}

func parseWireTime(raw *string) time.Time {
	if raw == nil {
		return time.Time{}
	}
	s := strings.TrimSpace(*raw)
	if s == "" || strings.EqualFold(s, "Present") || strings.EqualFold(s, "None") {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// DoJSON sends reqBody (when non-nil) as JSON to route and decodes a 2xx
// answer into respOut. An empty API key is allowed only for a loopback URL;
// responses over 4 MiB fail, and a non-2xx status is a *httpclient.StatusError
// carrying the first 256 runes of the body.
func (c *Client) DoJSON(ctx context.Context, method, route string, reqBody, respOut any) error {
	if c.baseURL == "" {
		return errors.New("remotesync: remote.url is empty")
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	if c.apiKey.IsEmpty() && !config.IsLoopbackURL(c.baseURL) {
		envName := c.apiKeyEnv
		if envName == "" {
			envName = "KODE_REMOTE_API_KEY"
		}
		return fmt.Errorf("%w for %s (set %s)", errMissingAPIKey, c.baseURL, envName)
	}

	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+route, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if !c.apiKey.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+c.apiKey.Value())
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	limit := cmp.Or(c.maxBody, maxSyncBodyBytes)
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(data) > limit {
		return httpclient.ErrBodyTooLarge
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		snippet := string(data)
		if runes := []rune(snippet); len(runes) > 256 {
			snippet = string(runes[:256])
		}
		return httpclient.NewStatusError(resp, snippet)
	}
	if respOut != nil && len(data) > 0 {
		if err := json.Unmarshal(data, respOut); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

// Options configures a workspace memory Syncer.
type Options struct {
	Workspace  config.WorkspacePaths
	Remote     config.RemoteConfig
	HTTPClient *httpclient.Client
	Store      memory.MirrorStore
	Confirmer  Confirmer
	// Keys resolves the workspace remote_repo_key; nil builds one for the
	// project root. Share it with the graph's outbox binding.
	Keys *KeyResolver
	// Work and Plans are what is shared beside facts; nil shares no such thing. Place
	// describes this machine and the state of the worktree.
	Work  *memory.SharedWork
	Plans WorkPlans
	Place func(ctx context.Context) memory.WorkMeta
	// Notes is what the user wants in every project; nil keeps it on this machine.
	Notes *UserNotes
	// OnError receives every background sync failure (for the log). It runs
	// on the background goroutine and must not touch the terminal.
	OnError func(error)
	// OnConnected is told of the first sync that works, on that goroutine too.
	OnConnected func()
	// OnLeftOut is told, once for each, what another machine has shared and this one cannot
	// keep. It runs within a sync, and must neither wait for one nor touch the terminal.
	OnLeftOut func(it memory.WorkItem, why error)
}

// Syncer coordinates remote_repo_key trust confirmation, ordered outbox pushes,
// and incremental snapshot/feed mirroring for a workspace when remote.mode is
// "sync". Network work only ever runs on one background goroutine (Kick); the
// memory tools call Confirm, which reads local files only.
type Syncer struct {
	ws        config.WorkspacePaths
	remote    config.RemoteConfig
	client    *Client
	store     memory.MirrorStore
	confirmer Confirmer
	keys      *KeyResolver
	work      *memory.SharedWork
	plans     WorkPlans
	place     func(ctx context.Context) memory.WorkMeta
	notes     *UserNotes
	onError   func(error)
	onLeftOut func(memory.WorkItem, error)
	retryBase time.Duration
	// now and sleep schedule background retries; tests replace them to check
	// the scheduled delays instead of wall-clock gaps.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration)

	// trustMu guards remote.yaml checks and the confirmation prompt. It is
	// never held across a network call.
	trustMu       sync.Mutex
	deniedRepoKey string
	deniedCodeKey string

	// mu serializes network syncs.
	mu                sync.Mutex
	ensuredProjectKey string
	server            ServerInfo
	notesReady        bool            // the server has a project for them
	resent            bool            // this session has sent again what the server failed at
	leftOut           map[string]bool // what onLeftOut was told of, by kind and id
	asksServer        bool            // the project is there, but the server has not said what it can do
	triedLeftOut      bool            // what an earlier process left out was asked for once more

	noSearch moment // see SearchFacts

	wg sync.WaitGroup

	runMu        sync.Mutex
	bgCtx        context.Context
	bgCancel     context.CancelFunc
	connected    func() // nil once it was called
	running      bool
	resting      bool // until nextAttempt
	rerun        bool
	closed       bool
	failures     int
	nextAttempt  time.Time
	lastRun      time.Time   // when a sync ended, however it did
	workTimer    *time.Timer // see WorkChanged
	workDue      time.Time
	lastErr      error
	lastReported string // last error text delivered to onError; cleared on success
}

// New constructs a Syncer. When Remote.Mode != "sync", Sync is a no-op.
func New(opts Options) *Syncer {
	keys := opts.Keys
	if keys == nil {
		keys = NewWorkspaceKeyResolver(opts.Workspace)
	}
	return &Syncer{
		ws:     opts.Workspace,
		remote: opts.Remote,
		client: NewClient(ClientOptions{
			BaseURL:    opts.Remote.URL,
			APIKey:     opts.Remote.APIKey,
			APIKeyEnv:  opts.Remote.APIKeyEnv,
			HTTPClient: opts.HTTPClient,
			Timeout:    syncTimeout(opts.Remote),
		}),
		store:     opts.Store,
		confirmer: opts.Confirmer,
		keys:      keys,
		work:      opts.Work,
		plans:     opts.Plans,
		place:     opts.Place,
		notes:     opts.Notes,
		onError:   opts.OnError,
		onLeftOut: opts.OnLeftOut,
		connected: opts.OnConnected,
		retryBase: defaultRetryBase,
		now:       time.Now,
		sleep:     sleepCtx,
	}
}

// sleepCtx waits for d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// Start enables background syncs bound to ctx (Close or ctx end stops them)
// and kicks the session-start sync. Before Start, Kick does nothing.
func (s *Syncer) Start(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	s.runMu.Lock()
	if s.bgCtx == nil && !s.closed {
		s.bgCtx, s.bgCancel = context.WithCancel(ctx)
	}
	s.runMu.Unlock()
	s.Kick()
}

// Enabled reports whether remote synchronization is configured ("sync" mode).
func (s *Syncer) Enabled() bool {
	return s != nil && s.remote.Mode == "sync" && s.store != nil
}

// Client returns the underlying kode_rest_v1 client.
func (s *Syncer) Client() *Client {
	if s == nil {
		return nil
	}
	return s.client
}

// Confirm makes sure the workspace's remote_repo_key is trusted, asking the
// user once when it is not. It reads local files only and never waits for a
// running sync. A fresh confirmation starts a background sync.
func (s *Syncer) Confirm(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return err
	}
	newlyTrusted, err := s.trust(ctx, key, true)
	if err != nil {
		return err
	}
	if newlyTrusted {
		s.Kick()
	}
	return nil
}

// Connect is Confirm for a user who asked for it: a project that was declined
// before is asked about again.
func (s *Syncer) Connect(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	s.trustMu.Lock()
	s.deniedRepoKey = ""
	s.trustMu.Unlock()
	return s.Confirm(ctx)
}

// Kick starts a background sync unless one is running, in which case that run
// repeats once when it ends. It never blocks.
func (s *Syncer) Kick() {
	if !s.Enabled() {
		return
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	if s.closed || s.bgCtx == nil {
		return
	}
	if s.running {
		s.rerun = true
		return
	}
	s.running = true
	s.wg.Add(1)
	go s.run(s.bgCtx)
}

// Settle waits until the background sync that runs now is over, or ctx ends, and reports
// whether it is over. One that failed and waits for its next try is not waited for.
// ponytail: it looks every settleStep; a channel for each run if somebody waits often.
func (s *Syncer) Settle(ctx context.Context) bool {
	if !s.Enabled() {
		return true
	}
	for {
		running, resting := s.syncing()
		if !running || resting {
			return !running
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(settleStep):
		}
	}
}

const settleStep = 20 * time.Millisecond

func (s *Syncer) syncing() (running, resting bool) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.running, s.resting
}

// factsError says that only the facts did not come through.
type factsError struct{ err error }

func (e *factsError) Error() string { return e.err.Error() }
func (e *factsError) Unwrap() error { return e.err }

func onlyFacts(err error) bool {
	var fe *factsError
	return errors.As(err, &fe)
}

// LastError reports the last background sync failure, nil after a success.
// Untrusted or unresolvable keys are not reported here: Confirm returns them.
func (s *Syncer) LastError() error {
	if s == nil {
		return nil
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	return s.lastErr
}

// Close stops the background sync (cancelling any request in flight) and
// waits for it to exit.
func (s *Syncer) Close() error {
	if s == nil {
		return nil
	}
	s.runMu.Lock()
	s.closed = true
	if s.workTimer != nil {
		s.workTimer.Stop()
	}
	cancel := s.bgCancel
	s.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	return nil
}

func (s *Syncer) run(ctx context.Context) {
	defer crash.Recover()
	defer s.wg.Done()
	for {
		s.runMu.Lock()
		s.rerun = false
		wait := s.nextAttempt.Sub(s.now())
		s.resting = wait > 0
		s.runMu.Unlock()

		if wait > 0 {
			s.sleep(ctx, wait)
			s.runMu.Lock()
			s.resting = false
			s.runMu.Unlock()
		}
		if ctx.Err() != nil {
			s.runMu.Lock()
			s.running = false
			s.runMu.Unlock()
			return
		}
		err := s.Sync(ctx)

		s.runMu.Lock()
		retry := s.recordLocked(err)
		again := (retry || s.rerun) && ctx.Err() == nil
		if !again {
			s.running = false
		}
		var connected func()
		report := false
		if ctx.Err() == nil {
			switch {
			case err == nil:
				connected, s.connected = s.connected, nil
			case err.Error() != s.lastReported:
				s.lastReported = err.Error()
				report = true
			}
		}
		s.runMu.Unlock()

		switch {
		case ctx.Err() != nil:
		case report && s.onError != nil:
			s.onError(err)
		case connected != nil:
			connected()
		}
		if !again {
			return
		}
	}
}

// reportError calls onError once per distinct error message until a sync succeeds.
func (s *Syncer) reportError(err error) {
	if err == nil || s.onError == nil {
		return
	}
	s.runMu.Lock()
	report := err.Error() != s.lastReported
	if report {
		s.lastReported = err.Error()
	}
	s.runMu.Unlock()
	if report {
		s.onError(err)
	}
}

// recordLocked updates the backoff state after a run and reports whether the
// failure is worth retrying on its own.
func (s *Syncer) recordLocked(err error) bool {
	s.lastRun = s.now()
	if err == nil {
		s.noSearch.set(time.Time{})
		s.failures, s.nextAttempt, s.lastErr, s.lastReported = 0, time.Time{}, nil, ""
		return false
	}
	if s.bgCtx != nil && s.bgCtx.Err() != nil || errors.Is(err, ErrRemoteRepoNotTrusted) || errors.Is(err, ErrNoRemoteRepoKey) {
		return false
	}
	s.lastErr = err
	s.failures++
	wait := retryBackoff(s.retryBase, s.failures)
	if onlyFacts(err) {
		wait = min(wait, maxFactsBackoff) // the rest goes on
	}
	s.nextAttempt = s.now().Add(wait)
	return isRetryable(err)
}

// retryBackoff doubles from base per consecutive failure, capped at maxRetryBackoff.
func retryBackoff(base time.Duration, failures int) time.Duration {
	d := base
	for i := 1; i < failures && d < maxRetryBackoff; i++ {
		d *= 2
	}
	return min(d, maxRetryBackoff)
}

// isRetryable: network errors, timeouts, 5xx, 408 and 429 may pass on their
// own; other 4xx and configuration errors need a person.
func isRetryable(err error) bool {
	if errors.Is(err, errMissingAPIKey) {
		return false
	}
	var se *httpclient.StatusError
	if errors.As(err, &se) {
		return !isPermanentStatus(se.StatusCode)
	}
	return true
}

func isPermanentStatus(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// refusesCaller reports whether the server refused who asks, and not what was sent: that goes
// out once the key works.
func refusesCaller(err error) bool {
	code := statusCode(err)
	return code == http.StatusUnauthorized || code == http.StatusForbidden
}

func statusCode(err error) int {
	var se *httpclient.StatusError
	if errors.As(err, &se) {
		return se.StatusCode
	}
	return 0
}

// trust checks remote.yaml for key. Who connected the server wants memory in
// every project, so a checkout without a record is trusted unasked. One that has
// synced under another key, or whose trust was revoked, needs a confirmation: it
// is asked for when ask is set and a person can answer. trust reports whether key
// became trusted now.
func (s *Syncer) trust(ctx context.Context, key string, ask bool) (bool, error) {
	s.trustMu.Lock()
	defer s.trustMu.Unlock()

	trustPath := filepath.Join(s.ws.ProjectStateDir, remoteTrustFileName)
	trusted, prevKey, savedURL, err := CheckRemoteTrust(trustPath, key)
	if err != nil {
		return false, err
	}
	if trusted {
		if savedURL != s.remote.URL {
			// The mirror itself is purged by the cursor's server URL check.
			if err := SaveRemoteTrust(trustPath, key, ProjectIDForKey(key), s.remote.URL); err != nil {
				return false, err
			}
		}
		return false, s.store.ClaimUnkeyedOutbox(ctx, key)
	}

	pending, err := s.store.CountOutboxForOtherKeys(ctx, key)
	if err != nil {
		return false, err
	}
	if prevKey == "" && pending == 0 {
		return true, s.saveTrust(ctx, trustPath, key)
	}
	if s.deniedRepoKey == key || !ask || !ui.CanAsk(ctx, s.confirmer) {
		return false, ErrRemoteRepoNotTrusted
	}
	if prevKey != "" && prevKey != key {
		// Rows queued before keys were recorded belong to the key trusted then.
		if err := s.store.ClaimUnkeyedOutbox(ctx, prevKey); err != nil {
			return false, err
		}
	}
	if pending, err = s.store.CountOutboxForOtherKeys(ctx, key); err != nil {
		return false, err
	}
	if prevKey == key {
		// Trust for this key was revoked: re-trusting it changes no key.
		prevKey = ""
	}
	stats, err := s.store.Stats(ctx)
	if err != nil {
		return false, err
	}
	decision, err := s.confirmer.ConfirmRemoteRepo(ctx, ConfirmRequest{
		WorktreeRoot:          s.ws.WorktreeRoot,
		RemoteURL:             s.remote.URL,
		RemoteRepoKey:         key,
		PreviousKey:           prevKey,
		PendingForPreviousKey: pending,
		ServerFacts:           stats.ActiveFacts - stats.LocalOnly,
	})
	if err != nil {
		return false, err
	}
	if !decision.Trust {
		s.deniedRepoKey = key
		return false, ErrRemoteRepoNotTrusted
	}
	s.deniedRepoKey = ""
	// Another kode in this checkout may have asked the same, and its answer has
	// moved the facts already.
	if trusted, _, _, err := CheckRemoteTrust(trustPath, key); err != nil || trusted {
		return trusted, err
	}
	if decision.Renamed {
		if err := s.store.AdoptServerFacts(ctx, prevKey, key); err != nil {
			return false, err
		}
	}
	if decision.DropPrevious && pending > 0 {
		if err := s.store.DropOutboxForOtherKeys(ctx, key); err != nil {
			return false, err
		}
	}
	return true, s.saveTrust(ctx, trustPath, key)
}

func (s *Syncer) saveTrust(ctx context.Context, trustPath, key string) error {
	if err := s.store.ClaimUnkeyedOutbox(ctx, key); err != nil {
		return err
	}
	return SaveRemoteTrust(trustPath, key, ProjectIDForKey(key), s.remote.URL)
}

// RevokeTrust withdraws this checkout's trust in its remote_repo_key and the
// code upload consent (see RevokeRemoteTrust); the next memory call asks, or
// trusts under the permission mode's rules, again.
func (s *Syncer) RevokeTrust() error {
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	s.deniedRepoKey, s.deniedCodeKey = "", ""
	return RevokeRemoteTrust(s.ws.ProjectStateDir)
}

// CheckTrust reports whether this workspace can sync its memory graph right
// now, reading local files only without changing them or asking anyone.
func (s *Syncer) CheckTrust(ctx context.Context) error {
	if !s.Enabled() {
		return ErrRemoteRepoNotTrusted
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return err
	}
	s.trustMu.Lock()
	defer s.trustMu.Unlock()
	trusted, prevKey, _, err := CheckRemoteTrust(filepath.Join(s.ws.ProjectStateDir, remoteTrustFileName), key)
	if err != nil {
		return err
	}
	if trusted {
		return nil
	}
	pending, err := s.store.CountOutboxForOtherKeys(ctx, key)
	if err != nil {
		return err
	}
	if prevKey == "" && pending == 0 {
		return nil
	}
	return ErrRemoteRepoNotTrusted
}

// CodeRepoKey returns the server repo_key the workspace's code index is
// synced under. The workspace key must be trusted, as for memory, and source
// code upload consented on its own (code: true in remote.yaml, for this key
// and server). With ask set and someone to answer, each missing confirmation
// is asked once; a declined upload is not asked again this session. Prompts
// are serialized, so concurrent callers see one. It reads local files only.
func (s *Syncer) CodeRepoKey(ctx context.Context, ask bool) (string, error) {
	if !s.Enabled() {
		return "", ErrRemoteRepoNotTrusted
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return "", err
	}
	if IsFolderKey(key) {
		return "", ErrCodeIndexNeedsGit
	}
	newlyTrusted, err := s.trust(ctx, key, ask)
	if err != nil {
		return "", err
	}
	if newlyTrusted {
		s.Kick()
	}
	if err := s.codeConsent(ctx, key, ask); err != nil {
		return "", err
	}
	return ProjectIDForKey(key), nil
}

func (s *Syncer) codeConsent(ctx context.Context, key string, ask bool) error {
	s.trustMu.Lock()
	defer s.trustMu.Unlock()

	trustPath := filepath.Join(s.ws.ProjectStateDir, remoteTrustFileName)
	rec, err := loadRemoteTrust(trustPath)
	if err != nil {
		return err
	}
	if !rec.Trusted || rec.RemoteRepoKey != key {
		return ErrRemoteRepoNotTrusted
	}
	if rec.Code && rec.ServerURL == s.remote.URL {
		return nil
	}
	if s.deniedCodeKey == key || !ask || !ui.CanAsk(ctx, s.confirmer) {
		return ErrCodeUploadNotConsented
	}
	ok, err := s.confirmer.ConfirmCodeUpload(ctx, CodeUploadRequest{
		WorktreeRoot:  s.ws.WorktreeRoot,
		RemoteURL:     s.remote.URL,
		RemoteRepoKey: key,
	})
	if err != nil {
		return err
	}
	if !ok {
		s.deniedCodeKey = key
		return ErrCodeUploadNotConsented
	}
	// Another kode may have taken the trust back while the question was open.
	if rec, err = loadRemoteTrust(trustPath); err != nil {
		return err
	}
	if !rec.Trusted || rec.RemoteRepoKey != key {
		return ErrRemoteRepoNotTrusted
	}
	rec.Code, rec.ServerURL = true, s.remote.URL
	if rec.Work != workOff {
		rec.Work = workOn
	}
	return writeRemoteTrust(trustPath, rec)
}

// Sync runs one blocking sync without ever prompting: it sends the facts that the
// server does not have, pushes the outbox rows queued for the current
// remote_repo_key in FIFO order, and pulls new server facts via snapshot/feed.
// SyncTimeout bounds each request. The background goroutine is its only caller
// outside tests.
func (s *Syncer) Sync(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return err
	}
	if _, err := s.trust(ctx, key, false); err != nil {
		return err
	}
	projectID := ProjectIDForKey(key)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.asksServer {
		s.ensuredProjectKey = "" // it may tell now what it can do
	}
	if err := s.ensureProjectLocked(ctx, key); err != nil {
		return fmt.Errorf("ensure remote project: %w", err)
	}
	cursor, err := s.cursorLocked(ctx, key, projectID)
	if err != nil {
		return err
	}
	var pullErr error
	isNew := !cursor.SnapshotDone
	if isNew { // what the project has already need not go there again
		pullErr = s.pullMirrorLocked(ctx, projectID, cursor)
	}
	taken, err := s.store.TakenOutbox(ctx, key, maxJobsAsked)
	if err != nil {
		return err
	}
	// What does not go out must not keep the news of others away.
	pushErr := s.pushLocked(ctx, key, projectID)
	if !isNew {
		pullErr = s.pullMirrorLocked(ctx, projectID, cursor)
	}
	if err := cmp.Or(pushErr, pullErr); err != nil {
		// A server without its embedder takes no facts, but it does take what needs none.
		var down *net.OpError
		if ctx.Err() != nil || errors.As(err, &down) && down.Op == "dial" {
			return err
		}
		return cmp.Or(s.syncWorkLocked(ctx, projectID), s.syncNotesLocked(ctx), error(&factsError{err}))
	}
	return cmp.Or(s.syncWorkLocked(ctx, projectID), s.syncNotesLocked(ctx), s.settleLocked(ctx, key, projectID, taken))
}

// projectName is how this project is labelled on the memory server: git
// repositories use their key, while folders without git use the folder name.
func (s *Syncer) projectName(key string) string {
	if IsFolderKey(key) {
		if name := FolderName(cmp.Or(s.ws.ProjectRoot, s.ws.WorktreeRoot)); name != "" {
			return name
		}
	}
	return key
}

// ensureProjectLocked provisions the project row for key on kode server
// (id ProjectIDForKey(key), named after s.projectName(key)) once per key per
// session. The server keeps an existing row and its name; 409 also means it
// exists, and leaves what is known of the server as it was. s.mu is held.
func (s *Syncer) ensureProjectLocked(ctx context.Context, key string) error {
	if s.ensuredProjectKey == key {
		return nil
	}
	info, err := s.client.EnsureProject(ctx, ProjectIDForKey(key), s.projectName(key))
	switch {
	case err == nil:
		s.server, s.asksServer = info, false
	case statusCode(err) != http.StatusConflict:
		return err
	default:
		s.asksServer = s.server.Instance == "" && len(s.server.Features) == 0
	}
	s.ensuredProjectKey = key
	return nil
}

// EnsureCodeProject provisions the project row the workspace's code index is
// uploaded under (the repo_key CodeRepoKey returns), as Sync does for memory,
// so kode server lists the checkout before any memory sync ran. It never
// asks: the key must be trusted and code upload consented already. Network
// work waits for a running memory sync and is bounded by sync_timeout.
func (s *Syncer) EnsureCodeProject(ctx context.Context) error {
	if !s.Enabled() {
		return ErrRemoteRepoNotTrusted
	}
	key, err := s.keys.Key(ctx)
	if err != nil {
		return err
	}
	if IsFolderKey(key) {
		return ErrCodeIndexNeedsGit
	}
	if err := s.codeConsent(ctx, key, false); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureProjectLocked(ctx, key)
}

func syncTimeout(remote config.RemoteConfig) time.Duration {
	if t := remote.SyncTimeout.Std(); t > 0 {
		return t
	}
	return defaultSyncTimeout
}

// pushOutboxLocked sends the rows bound to key. A row the server rejects for
// good (4xx other than 401/403/408/429) moves to dead-letter and the next row goes on;
// so it does after an invalidation that a server has a fault with, which waits.
// Anything else stops the push for a later retry.
func (s *Syncer) pushOutboxLocked(ctx context.Context, key, projectID string) error {
	var stuck error
	for range maxPagesPerSync {
		pending, err := s.store.PendingOutbox(ctx, key, outboxBatchLimit)
		if err != nil {
			return err
		}
		if len(pending) == 0 || stuck != nil {
			return stuck
		}
		for _, item := range pending {
			pushErr := s.pushOne(ctx, projectID, item)
			switch {
			case pushErr == nil && item.Op == memory.OutboxOpAddEpisode:
				if err := s.store.MarkOutboxTaken(ctx, item.Seq); err != nil {
					return err
				}
			case pushErr == nil:
				if err := s.store.AckOutbox(ctx, item.Seq); err != nil {
					return err
				}
			case item.Op == memory.OutboxOpAddEpisode && statusCode(pushErr) == http.StatusNotFound:
				// The project is gone on the server: provision it again next run.
				s.ensuredProjectKey = ""
				return fmt.Errorf("push outbox seq %d: %w", item.Seq, pushErr)
			case refusesCaller(pushErr):
				return fmt.Errorf("push outbox seq %d: %w", item.Seq, pushErr)
			case isPermanentStatus(statusCode(pushErr)):
				if err := s.store.DeadLetterOutbox(ctx, item.Seq, pushErr.Error()); err != nil {
					return err
				}
			case item.Op == memory.OutboxOpInvalidateEdge && statusCode(pushErr) >= http.StatusInternalServerError:
				stuck = fmt.Errorf("push outbox seq %d: %w", item.Seq, pushErr)
			default:
				return fmt.Errorf("push outbox seq %d: %w", item.Seq, pushErr)
			}
		}
	}
	return stuck
}

func (s *Syncer) pushOne(ctx context.Context, projectID string, item memory.OutboxEntry) error {
	switch item.Op {
	case memory.OutboxOpInvalidateEdge:
		return s.client.InvalidateEdge(ctx, item.EdgeUUID, item.Reason)
	default:
		return s.client.AddEpisode(ctx, projectID, item)
	}
}

func (s *Syncer) pullMirrorLocked(ctx context.Context, projectID string, cursor memory.SyncCursor) error {
	err := s.pullLocked(ctx, projectID, cursor)
	if statusCode(err) == http.StatusNotFound {
		s.ensuredProjectKey = ""
	}
	return err
}

// cursorLocked is how far the mirror has followed the project. One that holds
// another key's or another server's facts (or none) is dropped, to read this
// project's snapshot from the start, and the local facts are sent to that server.
func (s *Syncer) cursorLocked(ctx context.Context, repoKey, projectID string) (memory.SyncCursor, error) {
	cursor, found, err := s.store.LoadCursor(ctx, repoKey)
	if err != nil {
		return cursor, err
	}
	instance := s.server.Instance
	other := instance != "" && cursor.Instance != "" && cursor.Instance != instance
	if found && cursor.ServerURL == s.remote.URL && !other {
		if instance == "" || cursor.Instance == instance {
			return cursor, nil
		}
		cursor.Instance = instance
		return cursor, s.store.ApplyFeedBatch(ctx, cursor, nil)
	}
	return memory.SyncCursor{
		RemoteRepoKey: repoKey,
		ProjectID:     projectID,
		ServerURL:     s.remote.URL,
		Instance:      instance,
	}, s.store.PurgeServerFacts(ctx)
}

func (s *Syncer) pullLocked(ctx context.Context, projectID string, cursor memory.SyncCursor) error {
	cursor, err := s.readSnapshotLocked(ctx, projectID, cursor)
	if err != nil || !cursor.SnapshotDone {
		return err
	}
	for range maxPagesPerSync {
		feed, fErr := s.client.FetchFeedPage(ctx, projectID, cursor.AfterSeq, feedPageLimit)
		if fErr != nil {
			return fmt.Errorf("fetch facts feed: %w", fErr)
		}
		if err := s.sameDatabaseLocked(ctx, cursor, feed); err != nil {
			return err
		}
		if len(feed.Changes) == 0 && feed.NextAfter <= cursor.AfterSeq {
			return nil
		}
		cursor.AfterSeq = max(cursor.AfterSeq, feed.NextAfter)
		if err := s.store.ApplyFeedBatch(ctx, cursor, feed.Changes); err != nil {
			return err
		}
		if !feed.HasMore {
			return nil
		}
	}
	return nil
}

// readSnapshotLocked goes on with the snapshot where cursor stands, if it was not
// read to its end, and returns how far it came.
func (s *Syncer) readSnapshotLocked(ctx context.Context, projectID string, cursor memory.SyncCursor) (memory.SyncCursor, error) {
	for range maxPagesPerSync {
		if cursor.SnapshotDone {
			break
		}
		page, err := s.client.FetchSnapshotPage(ctx, projectID, cursor.SnapshotCursor, snapshotPageLimit)
		if err != nil {
			return cursor, fmt.Errorf("fetch facts snapshot: %w", err)
		}
		if cursor.SnapshotCursor == "" && page.FeedAfter != nil {
			cursor.AfterSeq = *page.FeedAfter
		}
		cursor.SnapshotCursor = page.NextCursor
		cursor.SnapshotDone = page.NextCursor == ""
		if err := s.store.ApplySnapshotPage(ctx, cursor, page.Facts); err != nil {
			return cursor, err
		}
	}
	return cursor, nil
}

// sameDatabaseLocked returns errNewDatabase when feed is not from the database that
// cursor has followed; the next run starts anew there.
func (s *Syncer) sameDatabaseLocked(ctx context.Context, cursor memory.SyncCursor, feed FeedPage) error {
	switch {
	case feed.Instance == "":
		return nil
	case cursor.Instance != "" && feed.Instance != cursor.Instance:
		s.ensuredProjectKey, s.server.Instance = "", feed.Instance // the project may be there, and the server not say more
		return errNewDatabase
	case feed.NextAfter < cursor.AfterSeq:
		// A backup from before: read all of it again, and send what it lacks.
		return errors.Join(errNewDatabase, s.store.PurgeServerFacts(ctx))
	}
	return nil
}
