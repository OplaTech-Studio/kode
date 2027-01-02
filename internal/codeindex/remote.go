package codeindex

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	defaultRemoteSyncTimeout = 3 * time.Second
	// /code/search embeds the query on the server before it searches.
	defaultRemoteSearchTimeout = 10 * time.Second
	maxRemoteFilesPerBatch     = 50
	// maxRemoteChunksPerBatch bounds the embedding work of one /code/sync, so
	// a batch of large files still answers well within
	// RemoteUploadRequestTimeout. A file is never split: one with more chunks
	// goes in a batch of its own.
	maxRemoteChunksPerBatch = 300
	// maxRemoteBatchBytes bounds each /code/sync and /code/diff body well
	// under the server's 8 MiB limit; deletions and the diff manifest are
	// batched by it too, since the server does not count them.
	maxRemoteBatchBytes = 2 << 20
	// A search sends changed files itself only up to this size; a larger
	// change goes to the background upload and the search stays local.
	maxRemoteForegroundBytes = 256 << 10
	maxRemoteChunksPerFile   = 2000
	maxRemoteChunkBytes      = 64 << 10
	maxRemoteSymbolBytes     = 512
	maxRemotePathBytes       = 1024
	maxRemoteChannels        = 4
	maxRemoteChannelBytes    = 32
	maxRemoteReasonBytes     = 200
	maxRemoteQueryBytes      = 4096
	remoteRetryBase          = 2 * time.Second
	maxRemoteRetryBackoff    = 5 * time.Minute
	// remoteFailuresToReport consecutive failed background passes replace the
	// "uploading" note with the cause.
	remoteFailuresToReport = 3
	// maxEmbeddingRetries passes in a row, about ten minutes with the backoff,
	// wait for a server that has the files but no vectors for all of them.
	maxEmbeddingRetries = 9
)

// RemoteUploadRequestTimeout bounds each background upload request: the
// server embeds a batch before it answers, so the upload client's response
// header timeout must be at least this long.
const RemoteUploadRequestTimeout = 2 * time.Minute

var (
	// ErrRemoteUnsupported is returned by RemoteKeyProvider when the workspace
	// has no git repository for the remote code index. Searches stay local
	// without warning or logging.
	ErrRemoteUnsupported    = errors.New("remote code index needs git")
	errRemoteNoAPIKey       = errors.New("remote API key is unset")
	errRemoteCatchingUp     = errors.New("remote code index is uploading in the background")
	errRemoteNotConverging  = errors.New("remote code index does not converge with kode server")
	errRemoteNoVectors      = errors.New("kode server has every file but no embeddings for some of them")
	errRemoteKeyUnavailable = errors.New("remote code index is not confirmed")
)

// RemoteClient sends one JSON request to kode server and decodes the answer
// (satisfied by *remotesync.Client, so key rules and errors match memory sync).
type RemoteClient interface {
	DoJSON(ctx context.Context, method, route string, reqBody, respOut any) error
}

// RemoteKeyProvider returns the server repo_key once the workspace key is
// trusted and source code upload consented. ask allows a prompt; the background
// upload never asks.
type RemoteKeyProvider func(ctx context.Context, ask bool) (string, error)

// RemoteOptions configures incremental remote code-index syncing with kode server.
type RemoteOptions struct {
	Remote  config.RemoteConfig
	Client  RemoteClient
	RepoKey RemoteKeyProvider
	// Scrub redacts credentials in chunk text before upload
	// (memory.ScrubCode). Required: without it nothing is uploaded.
	Scrub func(string) string
	// OnError receives background upload failures, once per distinct
	// message, for the log. It runs on the background goroutine and must not
	// touch the terminal.
	OnError func(error)
	// EnsureProject, when set, makes sure kode server has a project row for
	// the repo_key before the background upload sends code, so the dashboard
	// lists the checkout. It must be idempotent and keep an existing row.
	EnsureProject func(ctx context.Context) error
}

// RemoteSyncer keeps this checkout's code index on kode server, keyed by
// (repo_key, tree_id), and runs /code/search against it. A search uses the
// server only while the tree is in sync, sending at most a small delta itself;
// the initial upload and every reconcile run on one background goroutine,
// and the search answers from the local index meanwhile.
type RemoteSyncer struct {
	baseURL     string
	apiKey      config.Secret
	apiKeyEnv   string
	syncTimeout time.Duration
	// searchTimeout bounds the /code/search request alone; syncTimeout
	// bounds the delta sync before it.
	searchTimeout time.Duration
	client        RemoteClient
	repoKeyFn     RemoteKeyProvider
	scrub         func(string) string
	onError       func(error)
	ensureProject func(context.Context) error
	retryBase     time.Duration
	batchBytes    int
	batchChunks   int
	uploadTimeout time.Duration

	// store and worktreeRoot are bound by NewIndexer.
	store        *Store
	worktreeRoot string
	authorizer   *agent.Authorizer
	private      tools.HomePlaces // what of the worktree is private in the home of the user

	// rejectedSeen is set once the server rejects a path; rejectNoticed
	// makes the user notice about it appear once per session.
	rejectedSeen  atomic.Bool
	rejectNoticed atomic.Bool

	// mu serializes every push and guards the fields below. A search only
	// tries it: while the background upload holds it, the search goes local.
	mu             sync.Mutex
	cachedKey      string
	cachedRoot     string
	cachedWriteGen int64
	cachedDataVer  int64
	diffedPairs    map[string]bool
	// needDiff is set when a background pass failed after it may have sent
	// a request: the server can have committed a batch kode gave up on, so
	// the next pass asks /code/diff what it holds before sending anything.
	needDiff bool
	// lookedForGone: see dropGoneTrees.
	lookedForGone bool

	runMu       sync.Mutex
	bgCtx       context.Context
	bgCancel    context.CancelFunc
	wg          sync.WaitGroup
	running     bool
	rerun       bool
	closed      bool
	failures    int
	lastErr     error
	nextAttempt time.Time
	lastLogged  string
	resumed     bool
}

// NewRemoteSyncer constructs a RemoteSyncer when cfg.Remote.Mode == "sync",
// the URL is set and Client, RepoKey and Scrub are given; otherwise nil.
func NewRemoteSyncer(opts RemoteOptions) *RemoteSyncer {
	if opts.Remote.Mode != "sync" || strings.TrimSpace(opts.Remote.URL) == "" ||
		opts.Client == nil || opts.RepoKey == nil || opts.Scrub == nil {
		return nil
	}
	timeout := opts.Remote.SyncTimeout.Std()
	if timeout <= 0 {
		timeout = defaultRemoteSyncTimeout
	}
	searchTimeout := opts.Remote.SearchTimeout.Std()
	if searchTimeout <= 0 {
		searchTimeout = defaultRemoteSearchTimeout
	}
	return &RemoteSyncer{
		baseURL:        strings.TrimRight(strings.TrimSpace(opts.Remote.URL), "/"),
		apiKey:         opts.Remote.APIKey,
		apiKeyEnv:      opts.Remote.APIKeyEnv,
		syncTimeout:    timeout,
		searchTimeout:  searchTimeout,
		client:         opts.Client,
		repoKeyFn:      opts.RepoKey,
		scrub:          opts.Scrub,
		onError:        opts.OnError,
		ensureProject:  opts.EnsureProject,
		retryBase:      remoteRetryBase,
		batchBytes:     maxRemoteBatchBytes,
		batchChunks:    maxRemoteChunksPerBatch,
		uploadTimeout:  RemoteUploadRequestTimeout,
		cachedWriteGen: -1,
		diffedPairs:    make(map[string]bool),
	}
}

// redactionRules names the rules chunk text is redacted with before upload.
// The server compares file hashes, not chunk text, so this is part of every
// hash it is sent: changing it is what makes the server take each file again,
// however many requests fail on the way. Bump it when redaction takes out more.
const redactionRules = "redaction 2"

// remoteHash is the file hash kode server holds for a file with fileSHA256.
func remoteHash(fileSHA256 string) string {
	sum := sha256.Sum256([]byte(redactionRules + "\x00" + fileSHA256))
	return hex.EncodeToString(sum[:])
}

// ComputeRootHash computes the canonical SHA-256 hex digest over sorted (rel_path, sha256)
// entries, matching memory-zone's compute_root_hash byte-for-byte.
func ComputeRootHash(files map[string]string) string {
	if len(files) == 0 {
		return ""
	}
	keys := slices.Sorted(maps.Keys(files))
	h := sha256.New()
	for _, rel := range keys {
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(files[rel]))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

type remoteChunkWire struct {
	ChunkIndex int    `json:"chunk_index"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	SymbolName string `json:"symbol_name"`
	SymbolKind string `json:"symbol_kind"`
	Content    string `json:"content"`
	// ContentSHA256 hashes the scrubbed Content; the server recomputes it.
	ContentSHA256 string `json:"content_sha256"`
}

type remoteFileWire struct {
	RelPath  string            `json:"rel_path"`
	SHA256   string            `json:"sha256"`
	Language string            `json:"language"`
	Chunks   []remoteChunkWire `json:"chunks"`
}

type remoteSyncRequest struct {
	RepoKey        string           `json:"repo_key"`
	TreeID         string           `json:"tree_id"`
	ClientRootHash string           `json:"client_root_hash"`
	Upserts        []remoteFileWire `json:"upserts"`
	DeletedPaths   []string         `json:"deleted_paths"`
}

type remoteRejectedPath struct {
	RelPath string `json:"rel_path"`
	Reason  string `json:"reason"`
}

type remoteSyncResponse struct {
	InSync            bool                 `json:"in_sync"`
	ServerRootHash    string               `json:"server_root_hash"`
	IndexedFiles      int                  `json:"indexed_files"`
	RejectedPaths     []remoteRejectedPath `json:"rejected_paths"`
	PendingEmbeddings int                  `json:"pending_embeddings"`
}

type remoteManifestEntry struct {
	RelPath string `json:"rel_path"`
	SHA256  string `json:"sha256"`
}

type remoteDiffRequest struct {
	RepoKey string                `json:"repo_key"`
	TreeID  string                `json:"tree_id"`
	Files   []remoteManifestEntry `json:"files"`
}

type remoteDiffResponse struct {
	MissingOrChanged []string             `json:"missing_or_changed"`
	ExtraOnServer    []string             `json:"extra_on_server"`
	RejectedPaths    []remoteRejectedPath `json:"rejected_paths"`
}

type remoteSearchRequest struct {
	RepoKey    string `json:"repo_key"`
	TreeID     string `json:"tree_id"`
	Query      string `json:"query"`
	Limit      int    `json:"limit"`
	PathPrefix string `json:"path_prefix"`
}

type remoteSearchResponse struct {
	Hits []struct {
		RelPath    string   `json:"rel_path"`
		SymbolName string   `json:"symbol_name"`
		SymbolKind string   `json:"symbol_kind"`
		StartLine  int      `json:"start_line"`
		EndLine    int      `json:"end_line"`
		Content    string   `json:"content"`
		Score      float64  `json:"score"`
		Channels   []string `json:"channels"`
	} `json:"hits"`
}

// search returns kode server's hits when this tree is in sync with it.
// Otherwise it starts (or keeps) the background upload and fails at once, so
// the caller answers from the local index without waiting.
func (r *RemoteSyncer) search(ctx context.Context, query, pathPrefix string, limit int) ([]SearchHit, error) {
	if r.apiKey.IsEmpty() && !config.IsLoopbackURL(r.baseURL) {
		return nil, fmt.Errorf("%w (%s)", errRemoteNoAPIKey, r.apiKeyEnv)
	}
	repoKey, err := r.repoKeyFn(ctx, true)
	if err != nil {
		return nil, err
	}
	if !r.mu.TryLock() {
		r.kick(ctx)
		return nil, errRemoteCatchingUp
	}
	// The budgets start after any prompt above.
	syncCtx, cancelSync := context.WithTimeout(ctx, r.syncTimeout)
	treeID, err := r.syncForSearch(syncCtx, repoKey)
	// What did not fit in a search's budget goes to the background upload,
	// which has its own: otherwise every later search would fail on it again.
	outOfTime := errors.Is(syncCtx.Err(), context.DeadlineExceeded)
	cancelSync()
	r.mu.Unlock()
	if errors.Is(err, errRemoteCatchingUp) || err != nil && outOfTime {
		r.kick(ctx)
	}
	if err != nil {
		return nil, err
	}

	searchCtx, cancelSearch := context.WithTimeout(ctx, r.searchTimeout)
	defer cancelSearch()
	var wire remoteSearchResponse
	if err := r.do(searchCtx, "/code/search", remoteSearchRequest{
		RepoKey:    repoKey,
		TreeID:     treeID,
		Query:      textutil.TruncateUTF8(query, maxRemoteQueryBytes),
		Limit:      limit,
		PathPrefix: pathPrefix,
	}, &wire); err != nil {
		return nil, err
	}
	hits := make([]SearchHit, 0, min(len(wire.Hits), limit))
	for _, h := range wire.Hits {
		if len(hits) == limit {
			break
		}
		if !remotePathOK(h.RelPath) || r.excluded(h.RelPath) || h.StartLine < 1 || h.EndLine < h.StartLine {
			continue
		}
		channels := make([]string, 0, min(len(h.Channels), maxRemoteChannels))
		for _, c := range h.Channels[:min(len(h.Channels), maxRemoteChannels)] {
			if c = oneLineField(c, maxRemoteChannelBytes); c != "" {
				channels = append(channels, c)
			}
		}
		hits = append(hits, SearchHit{
			ChunkID:    int64(len(hits) + 1),
			RelPath:    h.RelPath,
			SymbolName: oneLineField(h.SymbolName, maxRemoteSymbolBytes),
			SymbolKind: oneLineField(h.SymbolKind, maxRemoteSymbolBytes),
			StartLine:  h.StartLine,
			EndLine:    h.EndLine,
			Content:    textutil.TruncateUTF8(h.Content, maxRemoteChunkBytes),
			Score:      h.Score,
			Channels:   channels,
			Remote:     true,
		})
	}
	return hits, nil
}

// takeNotice returns, once per session, a note that kode server rejected
// some paths.
func (r *RemoteSyncer) takeNotice() string {
	if r.rejectedSeen.Load() && r.rejectNoticed.CompareAndSwap(false, true) {
		return "kode server rejected some paths (invalid name or secret by its rules); they are searched locally only"
	}
	return ""
}

// syncForSearch sends the local delta when the tree is in sync and the delta
// is small, and reports errRemoteCatchingUp when the background upload must
// run first. r.mu is held.
func (r *RemoteSyncer) syncForSearch(ctx context.Context, repoKey string) (string, error) {
	tree, err := r.store.remoteTree(ctx, r.worktreeRoot, r.baseURL, repoKey)
	if err != nil {
		return "", err
	}
	if !tree.inSync {
		return "", errRemoteCatchingUp
	}
	writeGen := localDBWrites.Load()
	dataVer, err := r.store.dataVersion(ctx)
	if err != nil {
		return "", err
	}
	p := &remotePass{r: r, repoKey: repoKey, treeID: tree.id}
	var changed, deleted []string
	if r.cachedKey == repoKey && r.cachedWriteGen == writeGen && r.cachedDataVer == dataVer {
		// Nothing changed in state.db since the server last confirmed this root:
		// confirm it again without reading every local hash.
		p.root = r.cachedRoot
	} else {
		if p, err = r.newPass(ctx, repoKey, tree.id, 0); err != nil {
			return "", err
		}
		synced, err := r.store.remoteSyncedHashes(ctx, r.worktreeRoot, r.baseURL, repoKey)
		if err != nil {
			return "", err
		}
		changed, deleted = diffHashes(p.local, synced)
	}
	if len(changed) > maxRemoteFilesPerBatch {
		return "", errRemoteCatchingUp
	}
	upserts := make([]remoteFileWire, 0, len(changed))
	size, chunks := 0, 0
	for _, rel := range changed {
		f, ok, err := r.loadUpsert(ctx, rel)
		if err != nil {
			return "", err
		}
		if !p.trackLoaded(rel, f, ok, &deleted) {
			continue
		}
		upserts = append(upserts, f)
		size += wireSize(f)
		chunks += len(f.Chunks)
		// Scrubbing is slow: stop as soon as this is too much for a search.
		if size > maxRemoteForegroundBytes || chunks > r.batchChunks {
			return "", errRemoteCatchingUp
		}
	}
	for _, rel := range deleted {
		size += len(rel) + 8
	}
	if size > maxRemoteForegroundBytes {
		return "", errRemoteCatchingUp
	}
	if p.rerooted {
		p.rerooted = false
		p.root = ComputeRootHash(p.local)
	}
	resp, err := p.sendBatch(ctx, upserts, deleted)
	if err == nil {
		resp, err = p.finish(ctx, resp)
	}
	if err != nil {
		return "", err
	}
	if !resp.InSync {
		r.cachedWriteGen = -1
		return "", errors.Join(errRemoteCatchingUp, r.store.setRemoteInSync(ctx, r.worktreeRoot, r.baseURL, repoKey, false))
	}
	r.cachedKey, r.cachedRoot, r.cachedWriteGen, r.cachedDataVer = repoKey, p.root, writeGen, dataVer
	return tree.id, nil
}

// catchUp uploads every change since the last confirmed sync and, when the
// root hashes still differ, reconciles with one /code/diff per distinct
// (client root, server root) pair per session. It runs on the background
// goroutine only.
func (r *RemoteSyncer) catchUp(ctx context.Context) error {
	if r.apiKey.IsEmpty() && !config.IsLoopbackURL(r.baseURL) {
		return fmt.Errorf("%w: %w (%s)", errRemoteKeyUnavailable, errRemoteNoAPIKey, r.apiKeyEnv)
	}
	repoKey, err := r.repoKeyFn(ctx, false)
	if err != nil {
		return fmt.Errorf("%w: %w", errRemoteKeyUnavailable, err)
	}
	if r.ensureProject != nil {
		if err := r.ensureProject(ctx); err != nil {
			return fmt.Errorf("ensure remote project: %w", err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	tree, err := r.store.remoteTree(ctx, r.worktreeRoot, r.baseURL, repoKey)
	if err != nil {
		return err
	}
	writeGen := localDBWrites.Load()
	dataVer, err := r.store.dataVersion(ctx)
	if err != nil {
		return err
	}
	p, err := r.newPass(ctx, repoKey, tree.id, r.uploadTimeout)
	if err != nil {
		return err
	}
	resp, err := r.pushPass(ctx, p, repoKey)
	// Any failure may have come after the server committed a batch.
	r.needDiff = err != nil
	if err != nil {
		return err
	}
	if !resp.InSync && resp.ServerRootHash == p.root && resp.PendingEmbeddings > 0 {
		// The server's embedder failed on these files: only sending them again
		// gets them their vectors, and /code/diff names them.
		r.needDiff = true
		return fmt.Errorf("%w (%d files)", errRemoteNoVectors, resp.PendingEmbeddings)
	}
	if !resp.InSync {
		return fmt.Errorf("%w (client root %.12s, server root %.12s, %d files waiting for embeddings)",
			errRemoteNotConverging, p.root, resp.ServerRootHash, resp.PendingEmbeddings)
	}
	r.cachedKey, r.cachedRoot, r.cachedWriteGen, r.cachedDataVer = repoKey, p.root, writeGen, dataVer
	if err := r.store.setRemoteInSync(ctx, r.worktreeRoot, r.baseURL, repoKey, true); err != nil {
		return err
	}
	return r.dropGoneTrees(ctx, repoKey)
}

// pushPass sends the changes since the last confirmed sync, or, after a
// failed pass, only what /code/diff reports missing. A root mismatch is
// reconciled once per (client root, server root) pair. r.mu is held.
func (r *RemoteSyncer) pushPass(ctx context.Context, p *remotePass, repoKey string) (remoteSyncResponse, error) {
	if r.needDiff {
		return p.reconcile(ctx)
	}
	synced, err := r.store.remoteSyncedHashes(ctx, r.worktreeRoot, r.baseURL, repoKey)
	if err != nil {
		return remoteSyncResponse{}, err
	}
	changed, deleted := diffHashes(p.local, synced)
	resp, err := p.push(ctx, changed, deleted)
	if err != nil || resp.InSync {
		return resp, err
	}
	pair := p.root + " " + resp.ServerRootHash
	if r.diffedPairs[pair] {
		return resp, nil
	}
	r.diffedPairs[pair] = true
	return p.reconcile(ctx)
}

// remotePass is one sync of a tree: the uploadable local files and their root.
type remotePass struct {
	r          *RemoteSyncer
	repoKey    string
	treeID     string
	reqTimeout time.Duration // per request; 0 leaves it to ctx
	local      map[string]string
	root       string
	// rerooted is set when a rejected path left local after root was sent.
	rerooted bool
}

// excluded reports paths that must not be on kode server, whatever the local
// index still holds: credential files, what is private in the home of the user and files the
// read rules deny.
func (r *RemoteSyncer) excluded(rel string) bool {
	return isSecretFile(path.Base(rel)) || r.private.Holds(rel) || denyFunc(r.authorizer)(rel)
}

// newPass loads the local files that may be uploaded: excluded files, names
// the server's path rules reject, and paths it rejected at their current hash
// are left out of the upload and the root hash.
func (r *RemoteSyncer) newPass(ctx context.Context, repoKey, treeID string, reqTimeout time.Duration) (*remotePass, error) {
	raw, err := r.store.FileHashes(ctx, r.worktreeRoot)
	if err != nil {
		return nil, err
	}
	rejected, err := r.store.remoteRejected(ctx, r.worktreeRoot, r.baseURL, repoKey)
	if err != nil {
		return nil, err
	}
	local := make(map[string]string, len(raw))
	for rel, fileSHA := range raw {
		sha := remoteHash(fileSHA)
		if !remotePathOK(rel) || r.excluded(rel) || rejected[rel] == sha {
			continue
		}
		local[rel] = sha
	}
	return &remotePass{r: r, repoKey: repoKey, treeID: treeID, reqTimeout: reqTimeout, local: local, root: ComputeRootHash(local)}, nil
}

// trackLoaded keeps p.local aligned with what loadUpsert actually read when
// another sync updated or deleted rel after newPass built the manifest.
func (p *remotePass) trackLoaded(rel string, f remoteFileWire, ok bool, deleted *[]string) bool {
	if !ok {
		if _, had := p.local[rel]; had {
			delete(p.local, rel)
			p.rerooted = true
			*deleted = append(*deleted, rel)
		}
		return false
	}
	if f.SHA256 != p.local[rel] {
		p.local[rel] = f.SHA256
		p.rerooted = true
	}
	return true
}

// push sends changed files, then deleted paths, in batches bounded by file
// count, chunk count and bytes, and returns the last answer.
func (p *remotePass) push(ctx context.Context, changed, deleted []string) (remoteSyncResponse, error) {
	limit := p.r.batchBytes
	i, j := 0, 0
	for {
		batch, size, nextI, err := p.nextUpsertBatch(ctx, changed, i, &deleted)
		if err != nil {
			return remoteSyncResponse{}, err
		}
		i = nextI
		var dels []string
		for i == len(changed) && j < len(deleted) {
			sz := len(deleted[j]) + 8
			if (len(batch) > 0 || len(dels) > 0) && size+sz > limit {
				break
			}
			dels = append(dels, deleted[j])
			size += sz
			j++
		}
		if i == len(changed) && j == len(deleted) && p.rerooted {
			p.rerooted = false
			p.root = ComputeRootHash(p.local)
		}
		resp, err := p.sendBatch(ctx, batch, dels)
		if err != nil {
			return remoteSyncResponse{}, err
		}
		if i == len(changed) && j == len(deleted) {
			return p.finish(ctx, resp)
		}
	}
}

func (p *remotePass) nextUpsertBatch(ctx context.Context, changed []string, i int, deleted *[]string) ([]remoteFileWire, int, int, error) {
	limit := p.r.batchBytes
	batch := make([]remoteFileWire, 0, min(len(changed)-i, maxRemoteFilesPerBatch))
	size, chunks := 0, 0
	for i < len(changed) && len(batch) < maxRemoteFilesPerBatch {
		rel := changed[i]
		f, ok, err := p.r.loadUpsert(ctx, rel)
		if err != nil {
			return nil, 0, i, err
		}
		if !p.trackLoaded(rel, f, ok, deleted) {
			i++
			continue
		}
		sz := wireSize(f)
		if len(batch) > 0 && (size+sz > limit || chunks+len(f.Chunks) > p.r.batchChunks) {
			break
		}
		batch = append(batch, f)
		size += sz
		chunks += len(f.Chunks)
		i++
	}
	return batch, size, i, nil
}

// sendBatch posts one /code/sync and records what the server now holds: the
// accepted upserts and the deletions. Rejected paths are recorded and leave
// p.local until their content changes.
func (p *remotePass) sendBatch(ctx context.Context, upserts []remoteFileWire, deleted []string) (remoteSyncResponse, error) {
	// kode server rejects null lists, so every list goes out as [].
	if upserts == nil {
		upserts = []remoteFileWire{}
	}
	if deleted == nil {
		deleted = []string{}
	}
	var resp remoteSyncResponse
	if err := p.do(ctx, "/code/sync", remoteSyncRequest{
		RepoKey:        p.repoKey,
		TreeID:         p.treeID,
		ClientRootHash: p.root,
		Upserts:        upserts,
		DeletedPaths:   deleted,
	}, &resp); err != nil {
		return remoteSyncResponse{}, err
	}
	rejected, err := p.recordRejected(ctx, resp.RejectedPaths)
	if err != nil {
		return remoteSyncResponse{}, err
	}
	pushed := make(map[string]string, len(upserts))
	for _, f := range upserts {
		if !rejected[f.RelPath] {
			pushed[f.RelPath] = f.SHA256
		}
	}
	gone := append(slices.Clone(deleted), slices.Collect(maps.Keys(rejected))...)
	return resp, p.r.store.saveRemoteSyncedDelta(ctx, p.r.worktreeRoot, p.r.baseURL, p.repoKey, pushed, gone)
}

// finish confirms a root that rejected paths changed after it was sent.
func (p *remotePass) finish(ctx context.Context, resp remoteSyncResponse) (remoteSyncResponse, error) {
	if !p.rerooted || resp.InSync {
		return resp, nil
	}
	p.rerooted = false
	p.root = ComputeRootHash(p.local)
	return p.sendBatch(ctx, nil, nil)
}

// reconcile sends the flat manifest once, in batches, and repairs what the
// server reports missing, changed or extra. A server file is extra only when
// no batch holds it, so extra is the intersection of the batches' answers.
func (p *remotePass) reconcile(ctx context.Context) (remoteSyncResponse, error) {
	var missing []string
	var extra map[string]bool
	rels := slices.Sorted(maps.Keys(p.local))
	for start := 0; start == 0 || start < len(rels); {
		manifest := make([]remoteManifestEntry, 0)
		size := 0
		for ; start < len(rels); start++ {
			sz := len(rels[start]) + len(p.local[rels[start]]) + 32
			if len(manifest) > 0 && size+sz > p.r.batchBytes {
				break
			}
			manifest = append(manifest, remoteManifestEntry{RelPath: rels[start], SHA256: p.local[rels[start]]})
			size += sz
		}
		var diff remoteDiffResponse
		if err := p.do(ctx, "/code/diff", remoteDiffRequest{RepoKey: p.repoKey, TreeID: p.treeID, Files: manifest}, &diff); err != nil {
			return remoteSyncResponse{}, err
		}
		if _, err := p.recordRejected(ctx, diff.RejectedPaths); err != nil {
			return remoteSyncResponse{}, err
		}
		missing = append(missing, diff.MissingOrChanged...)
		batchExtra := make(map[string]bool, len(diff.ExtraOnServer))
		for _, rel := range diff.ExtraOnServer {
			if extra == nil || extra[rel] {
				batchExtra[rel] = true
			}
		}
		extra = batchExtra
		if len(rels) == 0 {
			break
		}
	}
	if p.rerooted {
		p.rerooted = false
		p.root = ComputeRootHash(p.local)
	}
	missing = slices.DeleteFunc(missing, func(rel string) bool {
		_, ok := p.local[rel]
		return !ok
	})
	slices.Sort(missing)
	resp, err := p.push(ctx, slices.Compact(missing), slices.Sorted(maps.Keys(extra)))
	if err != nil || !resp.InSync {
		return resp, err
	}
	return resp, p.r.store.replaceRemoteSyncedHashes(ctx, p.r.worktreeRoot, p.r.baseURL, p.repoKey, p.local)
}

// recordRejected stores the rejected paths that are part of this pass with
// their current hash and drops them from p.local.
func (p *remotePass) recordRejected(ctx context.Context, rejected []remoteRejectedPath) (map[string]bool, error) {
	out := make(map[string]bool, len(rejected))
	for _, rj := range rejected {
		sha, ok := p.local[rj.RelPath]
		if !ok {
			continue
		}
		if err := p.r.store.saveRemoteRejected(ctx, p.r.worktreeRoot, p.r.baseURL, p.repoKey,
			rj.RelPath, sha, oneLineField(rj.Reason, maxRemoteReasonBytes)); err != nil {
			return nil, err
		}
		out[rj.RelPath] = true
		delete(p.local, rj.RelPath)
		p.rerooted = true
		p.r.rejectedSeen.Store(true)
	}
	return out, nil
}

func (p *remotePass) do(ctx context.Context, route string, reqBody, respOut any) error {
	if p.reqTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.reqTimeout)
		defer cancel()
	}
	return p.r.do(ctx, route, reqBody, respOut)
}

// do posts to route, naming the statuses kode server uses for an oversized
// body and for a search no channel could answer.
func (r *RemoteSyncer) do(ctx context.Context, route string, reqBody, respOut any) error {
	err := r.client.DoJSON(ctx, http.MethodPost, route, reqBody, respOut)
	var se *httpclient.StatusError
	if errors.As(err, &se) {
		switch se.StatusCode {
		case http.StatusRequestEntityTooLarge:
			return fmt.Errorf("%s: kode server refused the request as too large (413): %w", route, err)
		case http.StatusServiceUnavailable:
			return fmt.Errorf("%s: kode server is unavailable (503): %w", route, err)
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", route, err)
	}
	return nil
}

// kick starts the background upload unless it runs, in which case it repeats
// once when it ends. It never blocks.
func (r *RemoteSyncer) kick(ctx context.Context) {
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if r.closed {
		return
	}
	r.openLocked(ctx)
	if r.running {
		r.rerun = true
		return
	}
	r.running = true
	r.wg.Add(1)
	go r.run()
}

// openLocked makes the context that every background upload runs in.
func (r *RemoteSyncer) openLocked(ctx context.Context) {
	if r.bgCtx == nil {
		r.bgCtx, r.bgCancel = context.WithCancel(context.WithoutCancel(ctx))
	}
}

// resume brings a checkout that is on kode server already up to date in the
// background, once per syncer: scan reads what changed here, then the upload
// starts. A checkout that never went there waits for its first search, which
// is what asks for the consent.
func (r *RemoteSyncer) resume(ctx context.Context, scan func(context.Context) error) {
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if r.closed || r.resumed || r.running {
		return
	}
	r.resumed, r.running = true, true
	r.openLocked(ctx)
	r.wg.Add(1)
	go func() {
		defer crash.Recover()
		if !r.sentBefore(r.bgCtx) || scan(r.bgCtx) != nil {
			r.runMu.Lock()
			asked := r.rerun // by a search meanwhile
			r.running = asked
			r.runMu.Unlock()
			if !asked {
				r.wg.Done()
				return
			}
		}
		r.run()
	}()
}

// sentBefore reports whether this checkout has a tree on kode server.
func (r *RemoteSyncer) sentBefore(ctx context.Context) bool {
	repoKey, err := r.repoKeyFn(ctx, false)
	if err != nil {
		return false
	}
	trees, err := r.store.remoteTrees(ctx, r.baseURL, repoKey)
	return err == nil && trees[r.worktreeRoot] != ""
}

func (r *RemoteSyncer) run() {
	defer crash.Recover()
	defer r.wg.Done()
	for {
		r.runMu.Lock()
		r.rerun = false
		wait := time.Until(r.nextAttempt)
		r.runMu.Unlock()

		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-r.bgCtx.Done():
				timer.Stop()
			}
		}
		var err error
		if r.bgCtx.Err() == nil {
			err = r.catchUp(r.bgCtx)
		}

		r.runMu.Lock()
		retry := r.recordLocked(err)
		again := (retry || r.rerun) && r.bgCtx.Err() == nil
		if !again {
			r.running = false
		}
		logIt := err != nil && r.bgCtx.Err() == nil && !errors.Is(err, errRemoteKeyUnavailable) && err.Error() != r.lastLogged
		if logIt {
			r.lastLogged = err.Error()
		}
		r.runMu.Unlock()

		if logIt && r.onError != nil {
			r.onError(err)
		}
		if !again {
			return
		}
	}
}

// recordLocked updates the backoff after a run and reports whether the
// failure is worth retrying on its own.
func (r *RemoteSyncer) recordLocked(err error) bool {
	if err == nil {
		r.failures, r.lastErr, r.nextAttempt, r.lastLogged = 0, nil, time.Time{}, ""
		return false
	}
	if r.bgCtx.Err() != nil || errors.Is(err, errRemoteKeyUnavailable) {
		return false
	}
	r.failures++
	r.lastErr = err
	backoff := r.retryBase
	for i := 1; i < r.failures && backoff < maxRemoteRetryBackoff; i++ {
		backoff *= 2
	}
	r.nextAttempt = time.Now().Add(min(backoff, maxRemoteRetryBackoff))
	if errors.Is(err, errRemoteNotConverging) {
		return false
	}
	if errors.Is(err, errRemoteNoVectors) {
		return r.failures < maxEmbeddingRetries
	}
	// Network errors, timeouts, 5xx, 408 and 429 may pass on their own.
	var se *httpclient.StatusError
	if errors.As(err, &se) {
		return se.StatusCode >= 500 || se.StatusCode == http.StatusRequestTimeout || se.StatusCode == http.StatusTooManyRequests
	}
	return true
}

// uploadProblem describes the background upload's failure once
// remoteFailuresToReport passes in a row failed, "" otherwise. The detail is
// one line, without the API key or request URLs.
func (r *RemoteSyncer) uploadProblem() string {
	r.runMu.Lock()
	failures, err := r.failures, r.lastErr
	r.runMu.Unlock()
	if failures < remoteFailuresToReport || err == nil {
		return ""
	}
	// net/http prefixes transport errors with the method and URL: keep the cause.
	msg := err.Error()
	if ue, ok := errors.AsType[*url.Error](err); ok {
		msg = strings.Replace(msg, ue.Error(), ue.Err.Error(), 1)
	}
	if key := r.apiKey.Value(); key != "" {
		msg = strings.ReplaceAll(msg, key, "[redacted]")
	}
	msg = oneLineField(r.scrub(msg), maxRemoteReasonBytes)
	return fmt.Sprintf("remote code index upload failed %d times in a row: %s (%s)", failures, r.uploadCause(err), msg)
}

// uploadCause names the kind of failure a person acts on.
func (r *RemoteSyncer) uploadCause(err error) string {
	var se *httpclient.StatusError
	var ne net.Error
	var certErr *tls.CertificateVerificationError
	var recErr tls.RecordHeaderError
	switch {
	case errors.As(err, &se) && (se.StatusCode == http.StatusUnauthorized || se.StatusCode == http.StatusForbidden):
		if r.apiKeyEnv != "" {
			return fmt.Sprintf("kode server refused the API key (HTTP %d); check %s", se.StatusCode, r.apiKeyEnv)
		}
		return fmt.Sprintf("kode server refused the API key (HTTP %d)", se.StatusCode)
	case errors.As(err, &se) && se.StatusCode >= 500:
		return fmt.Sprintf("kode server error (HTTP %d)", se.StatusCode)
	case errors.As(err, &se):
		return fmt.Sprintf("kode server answered HTTP %d", se.StatusCode)
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return "timed out waiting for kode server"
	case errors.As(err, &certErr) || errors.As(err, &recErr):
		return "TLS error talking to kode server"
	case errors.Is(err, errRemoteNotConverging):
		return "the server's index does not match this checkout"
	case errors.Is(err, errRemoteNoVectors):
		return "kode server's embedding service fails"
	case errors.As(err, &ne):
		return "cannot reach kode server"
	}
	return "upload error"
}

// close stops the background upload, cancelling any request in flight, and
// waits for it to exit.
func (r *RemoteSyncer) close() {
	r.runMu.Lock()
	r.closed = true
	cancel := r.bgCancel
	r.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

// diffHashes lists, sorted, the local files the server lacks at their hash
// and the synced files gone locally.
func diffHashes(local, synced map[string]string) (changed, deleted []string) {
	changed, deleted = []string{}, []string{}
	for rel, sha := range local {
		if synced[rel] != sha {
			changed = append(changed, rel)
		}
	}
	for rel := range synced {
		if _, ok := local[rel]; !ok {
			deleted = append(deleted, rel)
		}
	}
	slices.Sort(changed)
	slices.Sort(deleted)
	return changed, deleted
}

func wireSize(f remoteFileWire) int {
	sz := len(f.RelPath) + len(f.SHA256) + len(f.Language) + 64
	for _, c := range f.Chunks {
		sz += len(c.Content) + len(c.SymbolName) + len(c.SymbolKind) + len(c.ContentSHA256) + 96
	}
	return sz
}

// remotePathOK applies kode server's path rules: a non-empty relative path of
// valid UTF-8, at most 1024 bytes, without backslashes, "." or ".." segments,
// control or other non-printing characters, or segments with leading or
// trailing white space. Other paths stay in the local index only.
func remotePathOK(rel string) bool {
	if rel == "" || len(rel) > maxRemotePathBytes || !utf8.ValidString(rel) ||
		strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, '\\') || unprintablePath(rel) {
		return false
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.TrimSpace(seg) != seg {
			return false
		}
	}
	return true
}

// oneLineField collapses untrusted server text to one line, as memory facts
// are, drops non-printing characters and cuts it to maxBytes, so a field
// cannot fake another search result.
func oneLineField(s string, maxBytes int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s)
	return textutil.TruncateUTF8(strings.Join(strings.Fields(s), " "), maxBytes)
}

// loadUpsert builds the upload of one indexed file: chunk text and symbol names
// are scrubbed of credentials and cut to the server's limits, and content_sha256 hashes the
// text actually sent. ok is false for files no longer indexed or not uploadable.
func (r *RemoteSyncer) loadUpsert(ctx context.Context, rel string) (remoteFileWire, bool, error) {
	if !remotePathOK(rel) || r.excluded(rel) {
		return remoteFileWire{}, false, nil
	}
	db, err := r.store.dbProv.DB(ctx)
	if err != nil {
		return remoteFileWire{}, false, err
	}
	var content int64
	var sha, lang string
	err = db.QueryRowContext(ctx,
		`SELECT c.id, c.sha256, c.language FROM code_files f JOIN code_contents c ON c.id = f.content_id
		WHERE f.worktree_root = ? AND f.rel_path = ?;`,
		r.worktreeRoot, rel,
	).Scan(&content, &sha, &lang)
	if errors.Is(err, sql.ErrNoRows) {
		return remoteFileWire{}, false, nil
	}
	if err != nil {
		return remoteFileWire{}, false, fmt.Errorf("load code_files %s: %w", rel, err)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT chunk_index, symbol_name, symbol_kind, start_line, end_line, content
		FROM code_chunks
		WHERE content_id = ?
		ORDER BY chunk_index ASC
		LIMIT ?;`,
		content, maxRemoteChunksPerFile,
	)
	if err != nil {
		return remoteFileWire{}, false, fmt.Errorf("load code_chunks %s: %w", rel, err)
	}
	defer func() { _ = rows.Close() }()

	chunks := make([]remoteChunkWire, 0)
	for rows.Next() {
		var c remoteChunkWire
		if err := rows.Scan(&c.ChunkIndex, &c.SymbolName, &c.SymbolKind, &c.StartLine, &c.EndLine, &c.Content); err != nil {
			return remoteFileWire{}, false, fmt.Errorf("scan code_chunks %s: %w", rel, err)
		}
		c.SymbolName = textutil.TruncateUTF8(r.scrub(strings.ToValidUTF8(c.SymbolName, "�")), maxRemoteSymbolBytes)
		c.SymbolKind = textutil.TruncateUTF8(strings.ToValidUTF8(c.SymbolKind, "�"), maxRemoteSymbolBytes)
		c.Content = textutil.TruncateUTF8(r.scrub(strings.ToValidUTF8(c.Content, "�")), maxRemoteChunkBytes)
		sum := sha256.Sum256([]byte(c.Content))
		c.ContentSHA256 = hex.EncodeToString(sum[:])
		c.StartLine = max(c.StartLine, 1)
		c.EndLine = max(c.EndLine, c.StartLine)
		chunks = append(chunks, c)
	}
	if err := rows.Err(); err != nil {
		return remoteFileWire{}, false, fmt.Errorf("iterate code_chunks %s: %w", rel, err)
	}
	return remoteFileWire{RelPath: rel, SHA256: remoteHash(sha), Language: lang, Chunks: chunks}, true, nil
}

// remoteTree is this checkout's identity on one server for one repo_key.
type remoteTree struct {
	id     string
	inSync bool
}

// remoteTree returns the tree of (worktreeRoot, remoteURL, repoKey), creating
// it with a random 128-bit id the first time.
func (s *Store) remoteTree(ctx context.Context, worktreeRoot, remoteURL, repoKey string) (remoteTree, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return remoteTree{}, err
	}
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	if _, err := db.ExecContext(ctx, `
		INSERT INTO codeindex_remote_trees (worktree_root, remote_url, repo_key, tree_id, in_sync)
		VALUES (?, ?, ?, ?, 0)
		ON CONFLICT (worktree_root, remote_url, repo_key) DO NOTHING;`,
		worktreeRoot, remoteURL, repoKey, hex.EncodeToString(raw[:]),
	); err != nil {
		return remoteTree{}, fmt.Errorf("create codeindex_remote_trees: %w", err)
	}
	var t remoteTree
	if err := db.QueryRowContext(ctx,
		`SELECT tree_id, in_sync FROM codeindex_remote_trees WHERE worktree_root = ? AND remote_url = ? AND repo_key = ?;`,
		worktreeRoot, remoteURL, repoKey,
	).Scan(&t.id, &t.inSync); err != nil {
		return remoteTree{}, fmt.Errorf("query codeindex_remote_trees: %w", err)
	}
	return t, nil
}

func (s *Store) setRemoteInSync(ctx context.Context, worktreeRoot, remoteURL, repoKey string, inSync bool) error {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE codeindex_remote_trees SET in_sync = ? WHERE worktree_root = ? AND remote_url = ? AND repo_key = ?;`,
		inSync, worktreeRoot, remoteURL, repoKey,
	); err != nil {
		return fmt.Errorf("update codeindex_remote_trees: %w", err)
	}
	return nil
}

func (s *Store) remoteRejected(ctx context.Context, worktreeRoot, remoteURL, repoKey string) (map[string]string, error) {
	return s.remotePathHashes(ctx, "codeindex_remote_rejected", worktreeRoot, remoteURL, repoKey)
}

func (s *Store) remoteSyncedHashes(ctx context.Context, worktreeRoot, remoteURL, repoKey string) (map[string]string, error) {
	return s.remotePathHashes(ctx, "codeindex_remote_files", worktreeRoot, remoteURL, repoKey)
}

func (s *Store) remotePathHashes(ctx context.Context, table, worktreeRoot, remoteURL, repoKey string) (map[string]string, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT rel_path, sha256 FROM `+table+` WHERE worktree_root = ? AND remote_url = ? AND repo_key = ?;`,
		worktreeRoot, remoteURL, repoKey,
	)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]string)
	for rows.Next() {
		var rel, sha string
		if err := rows.Scan(&rel, &sha); err != nil {
			return nil, fmt.Errorf("scan %s: %w", table, err)
		}
		out[rel] = sha
	}
	return out, rows.Err()
}

func (s *Store) saveRemoteRejected(ctx context.Context, worktreeRoot, remoteURL, repoKey, rel, sha, reason string) error {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO codeindex_remote_rejected (worktree_root, remote_url, repo_key, rel_path, sha256, reason)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (worktree_root, remote_url, repo_key, rel_path)
		DO UPDATE SET sha256 = excluded.sha256, reason = excluded.reason;`,
		worktreeRoot, remoteURL, repoKey, rel, sha, reason,
	); err != nil {
		return fmt.Errorf("save codeindex_remote_rejected: %w", err)
	}
	return nil
}

func (s *Store) saveRemoteSyncedDelta(
	ctx context.Context,
	worktreeRoot, remoteURL, repoKey string,
	upserts map[string]string,
	deleted []string,
) error {
	if len(upserts) == 0 && len(deleted) == 0 {
		return nil
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(upserts) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO codeindex_remote_files (worktree_root, remote_url, repo_key, rel_path, sha256)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (worktree_root, remote_url, repo_key, rel_path)
			DO UPDATE SET sha256 = excluded.sha256;`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for rel, sha := range upserts {
			if _, err := stmt.ExecContext(ctx, worktreeRoot, remoteURL, repoKey, rel, sha); err != nil {
				return err
			}
		}
	}
	if len(deleted) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			DELETE FROM codeindex_remote_files
			WHERE worktree_root = ? AND remote_url = ? AND repo_key = ? AND rel_path = ?;`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, rel := range deleted {
			if _, err := stmt.ExecContext(ctx, worktreeRoot, remoteURL, repoKey, rel); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) replaceRemoteSyncedHashes(ctx context.Context, worktreeRoot, remoteURL, repoKey string, files map[string]string) error {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM codeindex_remote_files WHERE worktree_root = ? AND remote_url = ? AND repo_key = ?;`,
		worktreeRoot, remoteURL, repoKey,
	); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO codeindex_remote_files (worktree_root, remote_url, repo_key, rel_path, sha256)
		VALUES (?, ?, ?, ?, ?);`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for rel, sha := range files {
		if _, err := stmt.ExecContext(ctx, worktreeRoot, remoteURL, repoKey, rel, sha); err != nil {
			return err
		}
	}
	return tx.Commit()
}
