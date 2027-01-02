package codeindex

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/gitignore"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	rrfConstant         = 60.0
	symbolChannelWeight = 1.25
	bm25ChannelWeight   = 1.00
	vectorChannelWeight = 1.15
	defaultSearchLimit  = 8
	maxSearchLimit      = 20
	embeddingBatchSize  = 32
	maxEmbedInputBytes  = 8 << 10
	syncBatchFiles      = 200
	racyMtimeWindow     = 2 * time.Second
	parseWorkers        = 4
)

// Embedder abstracts optional vector embedding generation (1 method).
type Embedder interface {
	Embed(ctx context.Context, inputs []string) (model string, vectors [][]float32, configured bool, err error)
}

// SyncStats summarizes one incremental synchronization run.
type SyncStats struct {
	TotalFiles   int
	ParsedFiles  int
	DeletedFiles int
	// EmbedWarning is the last error of background embedding, if any.
	EmbedWarning string
	// TruncatedAt is the file cap when the scan stopped there (files past it
	// are not indexed); 0 when every file fit.
	TruncatedAt int
	unseen      []unseenPath
}

// IndexStatus describes the index of one worktree, for /doctor.
type IndexStatus struct {
	Files             int
	Chunks            int
	EmbeddedChunks    int
	PendingEmbeddings int
	EmbeddingModel    string // "" when embeddings are not configured
	LastSync          time.Time
	// RemoteUpload describes a failing background upload to kode server
	// (see RemoteSyncer); "" while it works or is off.
	RemoteUpload string
}

// SearchRequest specifies a hybrid RRF codebase search query.
type SearchRequest struct {
	Query      string
	PathPrefix string
	Limit      int
	// Exclude reports the paths the caller may not read; nil excludes none.
	// They are left out before the best Limit hits are picked.
	Exclude func(relPath string) bool
}

// SearchHit represents one ranked AST chunk returned by Hybrid RRF Search.
type SearchHit struct {
	ChunkID    int64
	RelPath    string
	SymbolName string
	SymbolKind string
	StartLine  int
	EndLine    int
	Content    string
	Score      float64
	Channels   []string
	// Remote marks a hit returned by kode server.
	Remote bool
}

// SearchResponse holds ranked RRF search hits and sync diagnostics.
type SearchResponse struct {
	Hits         []SearchHit
	IndexedFiles int
	Warning      string
	// TruncatedAt is SyncStats.TruncatedAt of the sync behind this search.
	TruncatedAt int
	// LeftOut counts the indexed files SearchRequest.Exclude refused.
	LeftOut int
	unseen  string // a note about what the index does not hold
}

// IndexerOptions configures a worktree-scoped Indexer.
type IndexerOptions struct {
	Workspace     config.WorkspacePaths
	WorkspaceRoot *os.Root
	Store         *Store
	Embedder      Embedder
	Remote        *RemoteSyncer
	OnFileParsed  func(relPath string)
	SubdirRules   func(ctx context.Context, relDir string) string
	// Authorizer holds the session's deny_paths and read deny rules: denied
	// files are neither indexed, embedded nor uploaded, and leave the index at
	// the next sync. Tools also apply the calling agent's narrower rules.
	Authorizer *agent.Authorizer
	// OnProgress reports the progress of a sync: done of total
	// changed files. It may be called often; keep it cheap.
	OnProgress func(done, total int)
	// OnEmbeddingStart is called once per Indexer, just before file content is
	// first sent to the embeddings endpoint, so the user can be told.
	OnEmbeddingStart func(model string)
	SelfExecutable   string // see ParseFile
	// Added index the directories added to the worktree. The tools use them for
	// the paths there, and Close closes them.
	Added []*Indexer
}

// Indexer coordinates incremental file syncing, AST parsing, background vector
// embedding, and Hybrid Reciprocal Rank Fusion (Symbol + FTS5 BM25 + Vector) search.
type Indexer struct {
	ws               config.WorkspacePaths
	wsRoot           *os.Root
	store            *Store
	embedder         Embedder
	remote           atomic.Pointer[RemoteSyncer]
	onFileParsed     func(relPath string)
	subdirRules      func(ctx context.Context, relDir string) string
	authorizer       *agent.Authorizer
	onProgress       func(done, total int)
	onEmbeddingStart func(model string)
	maxFiles         int
	selfExecutable   string
	added            []*Indexer
	absoluteNames    bool // of an added directory, whose files are named so

	syncMu    sync.Mutex
	hasSynced atomic.Bool

	embedStart sync.Once
	embedWG    sync.WaitGroup
	embedMu    sync.Mutex // guards the fields below
	embedStop  context.CancelFunc
	embedKick  bool
	embedBusy  bool
	embedWarn  string
	closed     bool
}

// NewIndexer constructs a worktree-scoped Indexer without performing eager disk or DB I/O.
func NewIndexer(opts IndexerOptions) *Indexer {
	for _, a := range opts.Added {
		a.absoluteNames = true
	}
	idx := &Indexer{
		added:            opts.Added,
		ws:               opts.Workspace,
		wsRoot:           opts.WorkspaceRoot,
		store:            opts.Store,
		embedder:         opts.Embedder,
		onFileParsed:     opts.OnFileParsed,
		subdirRules:      opts.SubdirRules,
		authorizer:       opts.Authorizer,
		onProgress:       opts.OnProgress,
		onEmbeddingStart: opts.OnEmbeddingStart,
		selfExecutable:   opts.SelfExecutable,
		maxFiles:         defaultMaxIndexedFiles,
	}
	idx.SetRemote(opts.Remote)
	return idx
}

// SetRemote has searches and uploads go to another server from now on, nil for
// none, and ends what is under way to the one before.
func (idx *Indexer) SetRemote(remote *RemoteSyncer) {
	if remote != nil {
		remote.store, remote.worktreeRoot, remote.authorizer = idx.store, idx.ws.WorktreeRoot, idx.authorizer
		remote.private = tools.HomeSecretsBelow(idx.ws)
	}
	if old := idx.remote.Swap(remote); old != nil {
		old.close()
	}
}

// Close stops background embedding and the background upload to kode server
// and waits for them to finish.
func (idx *Indexer) Close() error {
	idx.embedMu.Lock()
	idx.closed = true
	if idx.embedStop != nil {
		idx.embedStop()
	}
	idx.embedMu.Unlock()
	idx.embedWG.Wait()
	idx.SetRemote(nil)
	for _, a := range idx.added {
		_ = a.Close() // always nil
	}
	return nil
}

// Sync scans WorkspaceRoot, re-reads only files whose size, mtime or inode
// changed, re-parses only files whose content hash changed, and removes
// deleted files for this worktree_root. Work is committed every
// syncBatchFiles files, so a cancelled first index keeps what it finished.
func (idx *Indexer) Sync(ctx context.Context) (SyncStats, error) {
	return idx.sync(ctx, idx.onProgress)
}

// ResumeRemote brings the index of this checkout on kode server up to date in
// the background when an earlier session has sent it there. Without it the
// server keeps what it had until the model searches the code again.
func (idx *Indexer) ResumeRemote(ctx context.Context) {
	remote := idx.remote.Load()
	if remote == nil || idx.wsRoot == nil || idx.store == nil {
		return
	}
	remote.resume(ctx, func(ctx context.Context) error {
		_, err := idx.sync(ctx, nil)
		return err
	})
}

// sync is Sync with its progress told to onProgress, nil for nobody.
func (idx *Indexer) sync(ctx context.Context, onProgress func(done, total int)) (SyncStats, error) {
	if idx.wsRoot == nil || idx.store == nil {
		return SyncStats{}, errors.New("codeindex: Indexer requires WorkspaceRoot and Store")
	}

	idx.syncMu.Lock()
	defer idx.syncMu.Unlock()

	unlock, err := idx.lockWorktreeSync(ctx)
	if err != nil {
		return SyncStats{}, err
	}
	defer unlock()

	run, err := idx.beginSync(ctx)
	if err != nil {
		return SyncStats{}, err
	}
	run.onProgress = onProgress
	if err := run.readChanged(ctx); err != nil {
		return SyncStats{}, err
	}
	return run.commit(ctx)
}

// lockWorktreeSync serializes Sync across sessions and processes sharing the
// same state.db on this worktree, while allowing different worktrees to index
// concurrently.
func (idx *Indexer) lockWorktreeSync(ctx context.Context) (func(), error) {
	dbPath, err := idx.store.dbFile(ctx)
	if err != nil || dbPath == "" {
		return func() {}, err
	}
	sum := sha256.Sum256([]byte(idx.ws.WorktreeRoot))
	lockBase := filepath.Join(filepath.Dir(dbPath), "codeindex-"+hex.EncodeToString(sum[:8]))
	return config.LockFileContext(ctx, lockBase)
}

// syncRun is one pass of Sync: the files the scan found, what the store holds
// of them, and the stats the pass reports.
type syncRun struct {
	idx       *Indexer
	guards    []*pathguard.Guard
	stored    map[string]storedFile
	toRead    []string
	deleted   []string
	racyAfter int64
	model     string
	stats     SyncStats

	onProgress func(done, total int)
}

// beginSync purges missing worktrees, walks the workspace and plans which
// scanned files to read again and which stored files the scan no longer finds.
func (idx *Indexer) beginSync(ctx context.Context) (*syncRun, error) {
	idx.store.purgeMissingWorktrees(ctx)

	guards, err := pathguard.NewGuards(idx.ws.WorktreeRoot, idx.ws.HomeDir, idx.ws.UserHomeDir)
	if err != nil {
		return nil, err
	}
	walked, err := walkCandidates(ctx, idx.wsRoot, guards, gitignore.New(idx.wsRoot, config.GitExcludeRules(idx.ws)), idx.denied(idx.authorizer), idx.maxFiles, defaultMaxIndexedFileBytes)
	if err != nil {
		return nil, err
	}
	stored, err := idx.store.storedFiles(ctx, idx.ws.WorktreeRoot)
	if err != nil {
		return nil, err
	}
	run := &syncRun{
		idx:    idx,
		guards: guards,
		stored: stored,
		// A file modified within the timestamp granularity right after it was
		// read could keep the same stat, so recent mtimes are stored as 0 and the
		// file is read again on the next sync.
		racyAfter: time.Now().Add(-racyMtimeWindow).UnixNano(),
	}
	run.plan(walked.files)
	run.model = idx.embeddingModel(ctx)
	run.stats = SyncStats{TotalFiles: len(walked.files), TruncatedAt: walked.truncatedAt, unseen: walked.unseen}
	return run, nil
}

// plan splits the scanned files into the stored ones the store must read again
// and the stored files the scan no longer finds.
func (r *syncRun) plan(files []candidateFile) {
	present := make(map[string]bool, len(files))
	for _, f := range files {
		present[f.rel] = true
		if prev, ok := r.stored[f.rel]; !ok || !prev.unchanged(f.rel, f.stat) {
			r.toRead = append(r.toRead, f.rel)
		}
	}
	for rel := range r.stored {
		if !present[rel] {
			r.deleted = append(r.deleted, rel)
		}
	}
	slices.Sort(r.deleted)
}

// readChanged reads the files to read again in syncBatchFiles chunks and
// commits each chunk to the store as it goes.
func (r *syncRun) readChanged(ctx context.Context) error {
	for start := 0; start < len(r.toRead); start += syncBatchFiles {
		chunk := r.toRead[start:min(start+syncBatchFiles, len(r.toRead))]
		if err := r.commitChunk(ctx, chunk, start); err != nil {
			return err
		}
	}
	return nil
}

// commitChunk reads one chunk of the files to read again, parses each into a
// batch, drops the chunk files that could not be read, and commits the batch.
func (r *syncRun) commitChunk(ctx context.Context, chunk []string, start int) error {
	read, err := readFilesParallel(ctx, r.idx.wsRoot, r.guards, chunk, defaultMaxIndexedFileBytes)
	if err != nil {
		return err
	}
	batch := SyncBatch{EmbeddingModel: r.model}
	gotRead := make(map[string]bool, len(read))
	var fresh []hashedFile
	for _, hf := range read {
		gotRead[hf.file.RelPath] = true
		if hf.file.ModTimeNs > r.racyAfter {
			hf.file.ModTimeNs = 0
		}
		held, err := r.idx.addHeld(ctx, &batch, hf.file, r.stored[hf.file.RelPath])
		if err != nil {
			return err
		}
		if !held {
			fresh = append(fresh, hf)
		}
	}
	if batch.Upserts, err = r.parse(ctx, fresh, start+len(read)-len(fresh)); err != nil {
		return err
	}
	r.dropUnread(chunk, gotRead)
	if err := r.idx.store.ApplySyncBatch(ctx, r.idx.ws.WorktreeRoot, batch); err != nil {
		return err
	}
	r.stats.ParsedFiles += len(batch.Upserts)
	return nil
}

// dropUnread takes the chunk files the read could not produce out of the total
// and marks those the store held for deletion: a stored file that can no
// longer be read (now binary, blocked or gone) leaves the index.
func (r *syncRun) dropUnread(chunk []string, gotRead map[string]bool) {
	for _, rel := range chunk {
		if gotRead[rel] {
			continue
		}
		r.stats.TotalFiles--
		if _, wasStored := r.stored[rel]; wasStored {
			r.deleted = append(r.deleted, rel)
		}
	}
}

// commit deletes the files that left the index, records the sync and starts
// background embedding.
func (r *syncRun) commit(ctx context.Context) (SyncStats, error) {
	if err := r.idx.store.ApplySyncBatch(ctx, r.idx.ws.WorktreeRoot, SyncBatch{Deleted: r.deleted, Final: true}); err != nil {
		return SyncStats{}, err
	}
	r.stats.DeletedFiles = len(r.deleted)
	r.idx.hasSynced.Store(true)

	r.idx.kickEmbeddings(ctx)
	r.stats.EmbedWarning = r.idx.lastEmbedWarning()
	return r.stats, nil
}

// addHeld puts a file whose content the index holds where it belongs in batch, and reports
// false for another one. prev is what the index has of it in this worktree, if anything.
func (idx *Indexer) addHeld(ctx context.Context, batch *SyncBatch, f ScannedFile, prev storedFile) (held bool, err error) {
	if prev.sha == f.SHA256 && prev.lang == f.Language {
		batch.Touched = append(batch.Touched, f)
		return true, nil
	}
	if held, err = idx.store.holds(ctx, f); held {
		batch.Shared = append(batch.Shared, f)
	}
	return held, err
}

// parse parses files that are new to the index, and gives them in their order. It is what
// takes the time of a first index, so several are parsed at once: not one for each
// processor, as the user works on the same machine, and a parser may take maxParseMemory.
// done counts the changed files that were looked at before.
func (r *syncRun) parse(ctx context.Context, files []hashedFile, done int) ([]IndexedFileRecord, error) {
	records, errs := make([]IndexedFileRecord, len(files)), make([]error, len(files))
	progress := r.onProgress
	if progress == nil {
		progress = func(int, int) {}
	}
	if done > 0 {
		progress(done, len(r.toRead))
	}
	var mu sync.Mutex // the callbacks hear of one file after the other
	tools.InParallel(ctx, len(files), min(parseWorkers, runtime.GOMAXPROCS(0)), func(i int) {
		f := files[i]
		records[i].File = f.file
		if records[i].Parsed, errs[i] = ParseFile(ctx, r.idx.selfExecutable, f.file.RelPath, f.data); errs[i] != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.idx.onFileParsed != nil {
			r.idx.onFileParsed(f.file.RelPath)
		}
		done++
		progress(done, len(r.toRead))
	})
	return records, cmp.Or(ctx.Err(), errors.Join(errs...))
}

// embeddingModel returns the configured embedding model, or "" when embeddings
// are off. Embed with no inputs does not call the endpoint.
func (idx *Indexer) embeddingModel(ctx context.Context) string {
	if idx.embedder == nil {
		return ""
	}
	model, _, configured, err := idx.embedder.Embed(ctx, nil)
	if !configured || err != nil {
		return ""
	}
	return strings.TrimSpace(model)
}

func (idx *Indexer) lastEmbedWarning() string {
	idx.embedMu.Lock()
	defer idx.embedMu.Unlock()
	return idx.embedWarn
}

// kickEmbeddings starts the background embedding goroutine, or asks the
// running one for another pass. It is detached from ctx's cancellation and
// stops on Close.
func (idx *Indexer) kickEmbeddings(ctx context.Context) {
	if idx.embedder == nil {
		return
	}
	idx.embedMu.Lock()
	defer idx.embedMu.Unlock()
	if idx.closed {
		return
	}
	idx.embedKick = true
	if idx.embedBusy {
		return
	}
	idx.embedBusy = true
	bgCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	idx.embedStop = stop
	idx.embedWG.Add(1)
	go func() {
		defer crash.Recover()
		defer idx.embedWG.Done()
		defer stop()
		for {
			idx.embedMu.Lock()
			if !idx.embedKick || bgCtx.Err() != nil {
				idx.embedBusy = false
				idx.embedMu.Unlock()
				return
			}
			idx.embedKick = false
			idx.embedMu.Unlock()

			warn := idx.embedPending(bgCtx)
			idx.embedMu.Lock()
			idx.embedWarn = warn
			idx.embedMu.Unlock()
		}
	}()
}

// embedPending embeds every pending chunk of this worktree in batches. When a
// batch fails its chunks are retried one by one; a chunk that the endpoint refuses
// while others succeed is marked failed for the model, and one that fails for a
// passing reason is left for the next sync. When nothing succeeds (or the
// first three retries fail) the endpoint is treated as down and the pass stops
// without marking anything.
// ponytail: a lone rejected chunk is retried on every sync; mark by HTTP status
// if that wastes enough requests to matter.
func (idx *Indexer) embedPending(ctx context.Context) (warning string) {
	model := idx.embeddingModel(ctx)
	if model == "" {
		return ""
	}
	for ctx.Err() == nil {
		pending, err := idx.nextPending(ctx, model)
		if err != nil {
			return "query pending embeddings: " + err.Error()
		}
		if len(pending) == 0 {
			return ""
		}
		if idx.onEmbeddingStart != nil {
			idx.embedStart.Do(func() { idx.onEmbeddingStart(model) })
		}

		items, embErr := idx.embedChunks(ctx, pending)
		if embErr != nil {
			var failed []int64
			var healthy bool
			items, failed, healthy = idx.retryPendingOneByOne(ctx, pending)
			if len(items) == 0 && !healthy {
				return embeddingWarning(embErr)
			}
			if err := idx.store.MarkEmbeddingFailed(ctx, model, failed); err != nil {
				return "save embeddings: " + err.Error()
			}
			if len(items)+len(failed) < len(pending) { // the rest would come again at once
				if err := idx.store.SaveChunkEmbeddings(ctx, model, items); err != nil {
					return "save embeddings: " + err.Error()
				}
				return embeddingWarning(embErr)
			}
		}
		if err := idx.store.SaveChunkEmbeddings(ctx, model, items); err != nil {
			return "save embeddings: " + err.Error()
		}
	}
	return ""
}

// retryPendingOneByOne embeds each pending chunk on its own after a batch
// failed and reports the chunks that still failed with the vectors saved.
// healthy is true when the endpoint accepted at least one chunk or a tiny
// probe, distinguishing input-specific refusals from a broken endpoint.
func (idx *Indexer) retryPendingOneByOne(ctx context.Context, pending []PendingChunk) (items []ChunkEmbedding, failed []int64, healthy bool) {
	var transient int
	probed := false
	for _, p := range pending {
		one, oneErr := idx.embedChunks(ctx, []PendingChunk{p})
		if oneErr != nil {
			if refusesInput(oneErr) {
				failed = append(failed, p.ChunkID)
				if !healthy && len(failed) >= 3 && !probed {
					probed = true
					if _, vecs, _, err := idx.embedder.Embed(ctx, []string{"ok"}); err == nil && len(vecs) == 1 {
						healthy = true
					} else {
						return nil, nil, false
					}
				}
				continue
			}
			transient++
			if !healthy && transient >= 3 {
				break // the endpoint looks down; do not try every chunk
			}
			continue
		}
		healthy = true
		items = append(items, one...)
	}
	return items, failed, healthy
}

// refusesInput reports whether err is the answer to a text that the endpoint will not take
// the next time either. An answer without a status, such as one with too few vectors, is, but
// not one that was cut off on the way.
func refusesInput(err error) bool {
	if _, cut := errors.AsType[*json.SyntaxError](err); cut || errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	if status, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return slices.Contains([]int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity}, status.StatusCode)
	}
	_, unreachable := errors.AsType[net.Error](err)
	return !unreachable && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// nextPending loads the next batch to embed. When a read rule added since the
// last sync denies one of its files it returns none, which ends the pass
// before denied text goes out; the next sync drops the file and starts again.
func (idx *Indexer) nextPending(ctx context.Context, model string) ([]PendingChunk, error) {
	pending, err := idx.store.PendingEmbeddingChunks(ctx, idx.ws.WorktreeRoot, model, embeddingBatchSize)
	denied := idx.denied(idx.authorizer)
	if slices.ContainsFunc(pending, func(p PendingChunk) bool { return denied(p.RelPath) }) {
		return nil, err
	}
	return pending, err
}

// embedChunks sends one request for pending and pairs the vectors with chunk ids.
func (idx *Indexer) embedChunks(ctx context.Context, pending []PendingChunk) ([]ChunkEmbedding, error) {
	inputs := make([]string, len(pending))
	for i, p := range pending {
		inputs[i] = embeddingInput(p)
	}
	_, vecs, _, err := idx.embedder.Embed(ctx, inputs)
	if err != nil {
		return nil, err
	}
	if len(vecs) != len(pending) {
		return nil, fmt.Errorf("embedding count mismatch (%d != %d)", len(vecs), len(pending))
	}
	items := make([]ChunkEmbedding, len(pending))
	for i, p := range pending {
		items[i] = ChunkEmbedding{ChunkID: p.ChunkID, Vector: vecs[i]}
	}
	return items, nil
}

// embeddingInput is the text embedded for a chunk: its path and symbol, then
// its content, cut to maxEmbedInputBytes so one long line (minified code)
// cannot exceed the provider's input limit.
func embeddingInput(p PendingChunk) string {
	header := p.RelPath
	if p.SymbolName != "" {
		header += " " + memory.ScrubCode(p.SymbolName)
	}
	in := header + "\n" + memory.ScrubCode(p.Content)
	if len(in) > maxEmbedInputBytes {
		in = strings.ToValidUTF8(in[:maxEmbedInputBytes], "")
	}
	return in
}

func embeddingWarning(err error) string {
	return "vector embedding unavailable (" + err.Error() + "); using symbol + BM25 search"
}

// Search performs an incremental Merkle sync and ranks AST chunks across Symbol,
// SQLite FTS5 BM25, and optional Vector Cosine channels using Reciprocal Rank Fusion.
func (idx *Indexer) Search(ctx context.Context, req SearchRequest) (SearchResponse, error) {
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResponse{}, errors.New("search query must not be empty")
	}

	syncStats, err := idx.Sync(ctx)
	if err != nil {
		return SearchResponse{}, err
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	limit = min(limit, maxSearchLimit)
	pathPrefix := normalizePathPrefix(req.PathPrefix)
	unseen := idx.unseenNote(syncStats.unseen, dirPrefix(pathPrefix), req.Exclude)

	var remoteWarn string
	if remote := idx.remote.Load(); remote != nil {
		hits, remoteErr := remote.search(ctx, query, pathPrefix, limit)
		notice := remote.takeNotice()
		// The server does not replace a hit the caller may not read, so the
		// local index, which can rank without those files, answers instead.
		refused := req.Exclude != nil && slices.ContainsFunc(hits, func(h SearchHit) bool { return req.Exclude(h.RelPath) })
		if remoteErr == nil && !refused {
			return SearchResponse{
				Hits:         hits,
				IndexedFiles: syncStats.TotalFiles,
				Warning:      notice,
				TruncatedAt:  syncStats.TruncatedAt,
				unseen:       unseen,
			}, nil
		}
		if ctx.Err() != nil {
			return SearchResponse{}, ctx.Err()
		}
		if !errors.Is(remoteErr, ErrRemoteUnsupported) {
			switch problem := remote.uploadProblem(); {
			case remoteErr == nil:
			case !errors.Is(remoteErr, errRemoteCatchingUp):
				remoteWarn = "remote code search unavailable (" + remoteErr.Error() + "); using local index"
			case problem != "":
				// The upload keeps failing: say why instead of "uploading".
				remoteWarn = problem + "; using local index"
			default:
				remoteWarn = "remote code index is uploading in the background; using local index"
			}
		}
		if notice != "" {
			remoteWarn = strings.TrimPrefix(remoteWarn+"; "+notice, "; ")
		}
	}

	db, err := idx.store.dbProv.DB(ctx)
	if err != nil {
		return SearchResponse{}, err
	}

	leftOut, err := idx.leftOut(ctx, pathPrefix, req.Exclude)
	if err != nil {
		return SearchResponse{}, err
	}
	pick := candidatePick{limit: max(32, limit*4), exclude: req.Exclude, unbounded: leftOut > 0}

	tokens := extractSearchTokens(norm.NFC.String(query))
	symHits, err := querySymbolCandidates(ctx, db, idx.ws.WorktreeRoot, pathPrefix, tokens, pick)
	if err != nil {
		return SearchResponse{}, err
	}

	ftsQuery := buildSafeFTS5Query(tokens)
	var bm25Hits []SearchHit
	if ftsQuery != "" {
		bm25Hits, err = queryBM25Candidates(ctx, db, idx.ws.WorktreeRoot, pathPrefix, ftsQuery, pick)
		if err != nil {
			return SearchResponse{}, err
		}
	}

	vecHits, vecWarn := idx.queryVectorCandidatesBestEffort(ctx, db, pathPrefix, query, pick)
	if err := ctx.Err(); err != nil {
		return SearchResponse{}, err
	}

	warning := remoteWarn
	if warning == "" {
		warning = vecWarn
	}
	if warning == "" {
		warning = syncStats.EmbedWarning
	}

	fused := fuseRRF(limit, asksForTests(query),
		rankedChannel{name: "symbol", weight: symbolChannelWeight, hits: symHits},
		rankedChannel{name: "bm25", weight: bm25ChannelWeight, hits: bm25Hits},
		rankedChannel{name: "vector", weight: vectorChannelWeight, hits: vecHits},
	)

	return SearchResponse{
		Hits:         fused,
		IndexedFiles: syncStats.TotalFiles,
		Warning:      warning,
		TruncatedAt:  syncStats.TruncatedAt,
		LeftOut:      leftOut,
		unseen:       unseen,
	}, nil
}

type rankedChannel struct {
	name   string
	weight float64
	hits   []SearchHit
}

// testShare is what the score of a test file counts for. Tests repeat the words
// of the code they check, so they took half of the places while the question
// was about the code.
const testShare = 0.5

func asksForTests(query string) bool {
	words := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return !unicode.IsLetter(r) })
	return slices.ContainsFunc(words, func(w string) bool {
		return strings.HasPrefix(w, "test") || w == "spec" || w == "specs" || w == "pytest" || w == "unittest"
	})
}

// isTestPath reports whether a file holds tests, by the names the languages of
// the index give them.
func isTestPath(slashRel string) bool {
	dir, base := path.Split(slashRel)
	for _, seg := range strings.Split(dir, "/") {
		if seg == "test" || seg == "tests" || seg == "testdata" || seg == "__tests__" {
			return true
		}
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(stem, "_test") || strings.HasSuffix(stem, "_spec") ||
		strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec") ||
		strings.HasSuffix(stem, "Test") || strings.HasSuffix(stem, "Tests")
}

// fuseRRF merges the channels by reciprocal rank. Files of tests rank lower
// unless the query asks for them.
func fuseRRF(limit int, withTests bool, channels ...rankedChannel) []SearchHit {
	byID := make(map[int64]*SearchHit)

	for _, ch := range channels {
		seenInChannel := make(map[int64]bool, len(ch.hits))
		rank := 0
		for _, h := range ch.hits {
			if seenInChannel[h.ChunkID] {
				continue
			}
			seenInChannel[h.ChunkID] = true
			rank++
			contrib := ch.weight / (rrfConstant + float64(rank))

			existing, ok := byID[h.ChunkID]
			if !ok {
				cp := h
				cp.Score = contrib
				cp.Channels = []string{ch.name}
				byID[h.ChunkID] = &cp
			} else {
				existing.Score += contrib
				if !slices.Contains(existing.Channels, ch.name) {
					existing.Channels = append(existing.Channels, ch.name)
				}
			}
		}
	}

	merged := make([]SearchHit, 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		if h := byID[id]; !withTests && isTestPath(h.RelPath) {
			h.Score *= testShare
		}
		merged = append(merged, *byID[id])
	}

	slices.SortFunc(merged, func(a, b SearchHit) int {
		if a.Score != b.Score {
			return cmp.Compare(b.Score, a.Score) // descending score
		}
		if a.RelPath != b.RelPath {
			return cmp.Compare(a.RelPath, b.RelPath)
		}
		return cmp.Compare(a.StartLine, b.StartLine)
	})

	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

// candidatePick says how many of a channel's ranked chunks to take, and which
// paths not to count among them.
type candidatePick struct {
	limit     int
	exclude   func(relPath string) bool // nil excludes none
	unbounded bool                      // some indexed files are excluded
}

// sqlLimit is the LIMIT of a candidate query: none when rows are to be skipped.
func (p candidatePick) sqlLimit() int {
	if p.unbounded {
		return -1
	}
	return p.limit
}

func (p candidatePick) allows(relPath string) bool {
	return p.exclude == nil || !p.exclude(relPath)
}

// leftOut counts the indexed files under pathPrefix that exclude refuses. It
// does not depend on the query, so it says nothing about what those files hold.
func (idx *Indexer) leftOut(ctx context.Context, pathPrefix string, exclude func(string) bool) (int, error) {
	if exclude == nil {
		return 0, nil
	}
	files, err := idx.store.FileHashes(ctx, idx.ws.WorktreeRoot)
	if err != nil {
		return 0, err
	}
	n := 0
	for rel := range files {
		if (pathPrefix == "" || pathguard.LexicallyWithin(pathPrefix, rel)) && exclude(rel) {
			n++
		}
	}
	return n, nil
}

// collect reads ranked chunk rows until it has as many as p takes.
func (p candidatePick) collect(rows *sql.Rows, channel string) ([]SearchHit, error) {
	var hits []SearchHit
	for len(hits) < p.limit && rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.ChunkID, &h.RelPath, &h.SymbolName, &h.SymbolKind, &h.StartLine, &h.EndLine, &h.Content); err != nil {
			return nil, fmt.Errorf("scan %s candidate: %w", channel, err)
		}
		if p.allows(h.RelPath) {
			hits = append(hits, h)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s candidates: %w", channel, err)
	}
	return hits, nil
}

// querySymbolCandidates ranks chunks by the symbols they overlap: first by how
// many distinct query tokens a symbol name contains, then exact names, then
// shorter names.
func querySymbolCandidates(
	ctx context.Context,
	db *sql.DB,
	worktreeRoot, pathPrefix string,
	tokens []string,
	pick candidatePick,
) ([]SearchHit, error) {
	picked := pickSymbolTokens(tokens)
	if len(picked) == 0 {
		return nil, nil
	}

	matchExprs := make([]string, 0, len(picked))
	exactMarks := make([]string, 0, len(picked))
	args := make([]any, 0, 2*len(picked)+4)
	for _, tok := range picked {
		// Two-letter tokens match only whole names: as substrings they hit
		// almost every symbol.
		if utf8.RuneCountInString(tok) >= 3 {
			matchExprs = append(matchExprs, `(name LIKE ? ESCAPE '\')`)
			args = append(args, "%"+memory.EscapeLike(tok)+"%")
		} else {
			matchExprs = append(matchExprs, `(name = ? COLLATE NOCASE)`)
			args = append(args, tok)
		}
	}
	for _, tok := range picked {
		exactMarks = append(exactMarks, "?")
		args = append(args, strings.ToLower(tok))
	}
	args = append(args, worktreeRoot)
	pathFilterSQL := ""
	if pathPrefix != "" {
		pathFilterSQL = ` AND (rel_path = ? OR rel_path LIKE ? ESCAPE '\')`
		args = append(args, pathPrefix, memory.EscapeLike(pathPrefix)+"/%")
	}
	args = append(args, pick.sqlLimit())

	// CROSS JOIN keeps SQLite from pairing every chunk of a file with every
	// symbol of it before the names are matched.
	querySQL := fmt.Sprintf(`
		SELECT c.id, c.rel_path, c.symbol_name, c.symbol_kind, c.start_line, c.end_line, c.content
		FROM (
			SELECT content_id, name, start_line, end_line,
			       %s AS matched,
			       LOWER(name) IN (%s) AS exact
			FROM code_files f CROSS JOIN code_symbols USING (content_id)
			WHERE f.worktree_root = ?%s
		) AS s
		CROSS JOIN code_chunks c
		  ON c.content_id = s.content_id
		 AND c.start_line <= s.end_line
		 AND c.end_line >= s.start_line
		WHERE s.matched > 0
		ORDER BY s.matched DESC, s.exact DESC, LENGTH(s.name) ASC, c.rel_path ASC, c.start_line ASC
		LIMIT ?;`,
		strings.Join(matchExprs, " + "),
		strings.Join(exactMarks, ", "),
		pathFilterSQL,
	)

	rows, err := db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("query symbol candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return pick.collect(rows, "symbol")
}

// maxSymbolTokens bounds the LIKE terms of one symbol query.
const maxSymbolTokens = 8

// pickSymbolTokens drops English stopwords and keeps the longest tokens, which
// are the most specific ones. A query made only of stopwords keeps them all.
func pickSymbolTokens(tokens []string) []string {
	picked := slices.DeleteFunc(slices.Clone(tokens), func(tok string) bool {
		return searchStopwords[strings.ToLower(tok)]
	})
	if len(picked) == 0 {
		picked = slices.Clone(tokens)
	}
	slices.SortStableFunc(picked, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return picked[:min(len(picked), maxSymbolTokens)]
}

// searchStopwords are English words that carry no meaning in a code query.
var searchStopwords = func() map[string]bool {
	m := make(map[string]bool)
	for w := range strings.FieldsSeq(`a about after all also an and any are as at be been before but by
		can could did do does doing done each every for from get gets had has have he her here his how
		i if in into is it its just may me might must my no not of on only or our out over she should
		so some such than that the their them then there these they this those through to too under
		up us very was we were what when where whether which while who whom why will with would you your`) {
		m[w] = true
	}
	return m
}()

func queryBM25Candidates(
	ctx context.Context,
	db *sql.DB,
	worktreeRoot, pathPrefix, ftsQuery string,
	pick candidatePick,
) ([]SearchHit, error) {
	args := []any{ftsQuery, worktreeRoot}
	pathSQL := ""
	if pathPrefix != "" {
		pathSQL = ` AND (c.rel_path = ? OR c.rel_path LIKE ? ESCAPE '\')`
		args = append(args, pathPrefix, memory.EscapeLike(pathPrefix)+"/%")
	}
	args = append(args, pick.sqlLimit())

	querySQL := fmt.Sprintf(`
		SELECT c.id, c.rel_path, c.symbol_name, c.symbol_kind, c.start_line, c.end_line, c.content
		FROM code_chunks_fts
		JOIN code_chunks c ON c.id = code_chunks_fts.rowid
		JOIN code_files f ON f.content_id = c.content_id
		WHERE code_chunks_fts MATCH ? AND f.worktree_root = ?%s
		ORDER BY bm25(code_chunks_fts, 2.0, 3.0, 1.0) ASC, c.id ASC
		LIMIT ?;`,
		pathSQL,
	)

	rows, err := db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("query FTS5 BM25 candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return pick.collect(rows, "BM25")
}

func (idx *Indexer) queryVectorCandidatesBestEffort(
	ctx context.Context,
	db *sql.DB,
	pathPrefix, queryText string,
	pick candidatePick,
) ([]SearchHit, string) {
	if idx.embedder == nil {
		return nil, ""
	}
	model, vecs, configured, err := idx.embedder.Embed(ctx, []string{queryText})
	if !configured {
		return nil, ""
	}
	if err != nil {
		return nil, embeddingWarning(err)
	}
	if len(vecs) != 1 || strings.TrimSpace(model) == "" {
		return nil, ""
	}

	qBlob, qDim, ok := EncodeNormalizedFloat32(vecs[0])
	if !ok {
		return nil, ""
	}
	normQuery, ok := DecodeFloat32Vector(qBlob, qDim)
	if !ok {
		return nil, ""
	}

	hits, scanWarn := scanVectorChunks(ctx, db, idx.ws.WorktreeRoot, pathPrefix, vectorQuery{model: model, dim: qDim, normQuery: normQuery}, pick)
	return hits, scanWarn
}

// vectorQuery is what a vector scan scores the stored embeddings against: the
// model whose vectors count, their dimension, and the normalized query vector.
type vectorQuery struct {
	model     string
	dim       int
	normQuery []float32
}

// scanVectorChunks scores every stored vector of q.model against q.normQuery,
// reading only ids and vectors, then loads the rows of the best chunks pick takes.
func scanVectorChunks(
	ctx context.Context,
	db *sql.DB,
	worktreeRoot, pathPrefix string,
	q vectorQuery,
	pick candidatePick,
) ([]SearchHit, string) {
	args := []any{worktreeRoot, q.model, q.dim}
	pathSQL := ""
	if pathPrefix != "" {
		pathSQL = ` AND (f.rel_path = ? OR f.rel_path LIKE ? ESCAPE '\')`
		args = append(args, pathPrefix, memory.EscapeLike(pathPrefix)+"/%")
	}

	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT c.id, c.embedding
		FROM code_files f JOIN code_chunks c ON c.content_id = f.content_id
		WHERE f.worktree_root = ? AND c.embedding_model = ? AND c.embedding_dim = ? AND c.embedding IS NOT NULL%s;`,
		pathSQL,
	), args...)
	if err != nil {
		return nil, "vector scan failed: " + err.Error()
	}
	defer func() { _ = rows.Close() }()

	var scored []SearchHit
	var blob []byte
	for rows.Next() {
		var h SearchHit
		if scanErr := rows.Scan(&h.ChunkID, &blob); scanErr != nil {
			return nil, "vector row scan failed: " + scanErr.Error()
		}
		cos, valid := DotProductNormalized(q.normQuery, blob)
		if !valid || cos <= 0 {
			continue
		}
		h.Score = cos
		scored = append(scored, h)
	}
	if iterErr := rows.Err(); iterErr != nil {
		return nil, "vector iterate failed: " + iterErr.Error()
	}
	_ = rows.Close()

	slices.SortFunc(scored, func(a, b SearchHit) int {
		if a.Score != b.Score {
			return cmp.Compare(b.Score, a.Score)
		}
		return cmp.Compare(a.ChunkID, b.ChunkID)
	})
	hits := scored[:0]
	for _, h := range scored {
		if len(hits) == pick.limit {
			break
		}
		if err := db.QueryRowContext(ctx,
			`SELECT rel_path, symbol_name, symbol_kind, start_line, end_line, content FROM code_chunks WHERE id = ?;`,
			h.ChunkID,
		).Scan(&h.RelPath, &h.SymbolName, &h.SymbolKind, &h.StartLine, &h.EndLine, &h.Content); err != nil {
			return nil, "vector row load failed: " + err.Error()
		}
		if pick.allows(h.RelPath) {
			hits = append(hits, h)
		}
	}
	return hits, ""
}

var ftsReservedUpper = map[string]bool{
	"AND":  true,
	"OR":   true,
	"NOT":  true,
	"NEAR": true,
}

func extractSearchTokens(raw string) []string {
	var rawWords []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			w := cur.String()
			cur.Reset()
			rawWords = append(rawWords, w)
		}
	}

	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()

	seen := make(map[string]bool)
	var out []string
	add := func(tok string) {
		tok = strings.Trim(tok, "_")
		if len(tok) < 2 {
			return
		}
		if ftsReservedUpper[strings.ToUpper(tok)] {
			return
		}
		key := strings.ToLower(tok)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, tok)
	}

	for _, w := range rawWords {
		add(w)
		for _, sub := range splitIdentifierParts(w) {
			add(sub)
		}
		if len(out) >= 16 {
			break
		}
	}
	return out
}

func splitIdentifierParts(ident string) []string {
	var parts []string
	for piece := range strings.SplitSeq(ident, "_") {
		if piece == "" {
			continue
		}
		runes := []rune(piece)
		start := 0
		for i := 1; i < len(runes); i++ {
			prevLower := unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])
			curUpper := unicode.IsUpper(runes[i])
			if prevLower && curUpper {
				parts = append(parts, string(runes[start:i]))
				start = i
			}
		}
		if start > 0 && start < len(runes) {
			parts = append(parts, string(runes[start:]))
		} else if strings.Contains(ident, "_") {
			parts = append(parts, piece)
		}
	}
	return parts
}

func buildSafeFTS5Query(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	terms := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		// Tokens hold only letters, digits and _, so a quoted term with a prefix * is FTS5-safe.
		clean := strings.ReplaceAll(tok, `"`, "")
		if clean == "" {
			continue
		}
		terms = append(terms, `"`+clean+`"*`)
	}
	return strings.Join(terms, " OR ")
}

func normalizePathPrefix(raw string) string {
	p := filepath.ToSlash(strings.TrimSpace(raw))
	p = strings.TrimPrefix(p, "./")
	p = strings.Trim(p, "/")
	if p == "." {
		return ""
	}
	return p
}

func readRegularViaRoot(root *os.Root, slashRel string, maxBytes int64) ([]byte, bool) {
	relOS := filepath.FromSlash(slashRel)
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes || bytes.IndexByte(data[:min(len(data), binaryCheckBytes)], 0) >= 0 {
		return nil, false
	}
	return data, true
}

// Status reports the index of this worktree.
func (idx *Indexer) Status(ctx context.Context) (IndexStatus, error) {
	st := IndexStatus{EmbeddingModel: idx.embeddingModel(ctx)}
	if idx.store != nil {
		var err error
		if st, err = idx.store.status(ctx, idx.ws.WorktreeRoot, st.EmbeddingModel); err != nil {
			return IndexStatus{}, err
		}
	}
	if remote := idx.remote.Load(); remote != nil {
		st.RemoteUpload = remote.uploadProblem()
	}
	return st, nil
}
