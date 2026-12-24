package codeindex

import "time"

// SetMaxFiles lowers the file cap of idx so a test does not need 25,000 files.
func SetMaxFiles(idx *Indexer, n int) { idx.maxFiles = n }

// SetRemoteRetryBase shortens the background upload's backoff for a test.
func SetRemoteRetryBase(idx *Indexer, d time.Duration) {
	idx.remote.runMu.Lock()
	defer idx.remote.runMu.Unlock()
	idx.remote.retryBase = d
}

// RemoteIdle reports whether the background upload to kode server has stopped.
func RemoteIdle(idx *Indexer) bool {
	idx.remote.runMu.Lock()
	defer idx.remote.runMu.Unlock()
	return !idx.remote.running
}

// SetRemoteBatchBytes shrinks the upload, deletion and diff batches for a test.
func SetRemoteBatchBytes(idx *Indexer, n int) {
	idx.remote.mu.Lock()
	defer idx.remote.mu.Unlock()
	idx.remote.batchBytes = n
}

// SetRemoteBatchChunks lowers the chunk cap of one upload batch for a test.
func SetRemoteBatchChunks(idx *Indexer, n int) {
	idx.remote.mu.Lock()
	defer idx.remote.mu.Unlock()
	idx.remote.batchChunks = n
}

// SetRemoteUploadTimeout shortens the per-request upload timeout for a test.
func SetRemoteUploadTimeout(idx *Indexer, d time.Duration) {
	idx.remote.mu.Lock()
	defer idx.remote.mu.Unlock()
	idx.remote.uploadTimeout = d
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
