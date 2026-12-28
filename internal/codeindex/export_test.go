package codeindex

import "time"

// SetMaxFiles lowers the file cap of idx so a test does not need 25,000 files.
func SetMaxFiles(idx *Indexer, n int) { idx.maxFiles = n }

// SetRemoteRetryBase shortens the background upload's backoff for a test.
func SetRemoteRetryBase(idx *Indexer, d time.Duration) {
	idx.remote.Load().runMu.Lock()
	defer idx.remote.Load().runMu.Unlock()
	idx.remote.Load().retryBase = d
}

// RemoteIdle reports whether the background upload to kode server has stopped,
// a scan before it included.
func RemoteIdle(idx *Indexer) bool {
	idx.remote.Load().runMu.Lock()
	defer idx.remote.Load().runMu.Unlock()
	return !idx.remote.Load().running
}

// SetRemoteBatchBytes shrinks the upload, deletion and diff batches for a test.
func SetRemoteBatchBytes(idx *Indexer, n int) {
	idx.remote.Load().mu.Lock()
	defer idx.remote.Load().mu.Unlock()
	idx.remote.Load().batchBytes = n
}

// SetRemoteBatchChunks lowers the chunk cap of one upload batch for a test.
func SetRemoteBatchChunks(idx *Indexer, n int) {
	idx.remote.Load().mu.Lock()
	defer idx.remote.Load().mu.Unlock()
	idx.remote.Load().batchChunks = n
}

// SetRemoteUploadTimeout shortens the per-request upload timeout for a test.
func SetRemoteUploadTimeout(idx *Indexer, d time.Duration) {
	idx.remote.Load().mu.Lock()
	defer idx.remote.Load().mu.Unlock()
	idx.remote.Load().uploadTimeout = d
}

// RemoteUploadCause names the kind of a background upload failure.
func RemoteUploadCause(err error) string {
	return (&RemoteSyncer{apiKeyEnv: "KODE_REMOTE_API_KEY"}).uploadCause(err)
}

// EmbeddingIdle reports that no background embedding pass is running.
func EmbeddingIdle(idx *Indexer) bool {
	idx.embedMu.Lock()
	defer idx.embedMu.Unlock()
	return !idx.embedBusy
}
