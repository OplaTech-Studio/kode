package codeindex

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/OplaTech-Studio/kode/internal/sqlite"
)

const migrationV1CodeIndexSQL = `
CREATE TABLE merkle_files (
	worktree_root TEXT NOT NULL,
	rel_path      TEXT NOT NULL,
	sha256        TEXT NOT NULL,
	language      TEXT NOT NULL,
	line_count    INTEGER NOT NULL,
	byte_size     INTEGER NOT NULL,
	indexed_at    TEXT NOT NULL,
	PRIMARY KEY (worktree_root, rel_path)
);

CREATE TABLE ast_symbols (
	worktree_root TEXT NOT NULL,
	rel_path      TEXT NOT NULL,
	symbol_index  INTEGER NOT NULL,
	name          TEXT NOT NULL,
	kind          TEXT NOT NULL,
	receiver      TEXT NOT NULL DEFAULT '',
	signature     TEXT NOT NULL,
	start_line    INTEGER NOT NULL,
	end_line      INTEGER NOT NULL,
	top_level     INTEGER NOT NULL DEFAULT 1,
	PRIMARY KEY (worktree_root, rel_path, symbol_index),
	FOREIGN KEY (worktree_root, rel_path)
		REFERENCES merkle_files(worktree_root, rel_path)
		ON DELETE CASCADE
);
CREATE INDEX idx_ast_symbols_worktree_name
	ON ast_symbols(worktree_root, name COLLATE NOCASE);

CREATE TABLE ast_chunks (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	worktree_root   TEXT NOT NULL,
	rel_path        TEXT NOT NULL,
	chunk_index     INTEGER NOT NULL,
	symbol_name     TEXT NOT NULL DEFAULT '',
	symbol_kind     TEXT NOT NULL DEFAULT '',
	start_line      INTEGER NOT NULL,
	end_line        INTEGER NOT NULL,
	content         TEXT NOT NULL,
	content_sha256  TEXT NOT NULL,
	embedding_model TEXT NOT NULL DEFAULT '',
	embedding_dim   INTEGER NOT NULL DEFAULT 0,
	embedding       BLOB,
	UNIQUE (worktree_root, rel_path, chunk_index),
	FOREIGN KEY (worktree_root, rel_path)
		REFERENCES merkle_files(worktree_root, rel_path)
		ON DELETE CASCADE
);
CREATE INDEX idx_ast_chunks_worktree_path
	ON ast_chunks(worktree_root, rel_path);

CREATE VIRTUAL TABLE ast_chunks_fts USING fts5(
	rel_path,
	symbol_name,
	content,
	tokenize = 'unicode61 tokenchars ''_'''
);

CREATE TRIGGER trg_ast_chunks_ai AFTER INSERT ON ast_chunks BEGIN
	INSERT INTO ast_chunks_fts(rowid, rel_path, symbol_name, content)
	VALUES (new.id, new.rel_path, new.symbol_name, new.content);
END;

CREATE TRIGGER trg_ast_chunks_ad AFTER DELETE ON ast_chunks BEGIN
	DELETE FROM ast_chunks_fts WHERE rowid = old.id;
END;

CREATE TRIGGER trg_ast_chunks_au AFTER UPDATE OF rel_path, symbol_name, content ON ast_chunks BEGIN
	DELETE FROM ast_chunks_fts WHERE rowid = old.id;
	INSERT INTO ast_chunks_fts(rowid, rel_path, symbol_name, content)
	VALUES (new.id, new.rel_path, new.symbol_name, new.content);
END;
`

// migrationV2StatAndReuseSQL stores the stat that lets a sync skip unchanged
// files, indexes chunk vectors by content for reuse, and records sync times.
const migrationV2StatAndReuseSQL = `
ALTER TABLE merkle_files ADD COLUMN mtime_ns INTEGER NOT NULL DEFAULT 0;
ALTER TABLE merkle_files ADD COLUMN inode INTEGER NOT NULL DEFAULT 0;

CREATE INDEX idx_ast_chunks_model_sha
	ON ast_chunks(embedding_model, content_sha256);

CREATE TABLE codeindex_syncs (
	worktree_root TEXT PRIMARY KEY,
	synced_at     TEXT NOT NULL
);
`

// migrationV5RemoteCodeSyncSQL tracks which file SHA-256 digests were last
// pushed to each (remote_url, repo_key) so subsequent syncs send only changed files.
const migrationV5RemoteCodeSyncSQL = `
CREATE TABLE codeindex_remote_files (
	worktree_root TEXT NOT NULL,
	remote_url    TEXT NOT NULL,
	repo_key      TEXT NOT NULL,
	rel_path      TEXT NOT NULL,
	sha256        TEXT NOT NULL,
	PRIMARY KEY (worktree_root, remote_url, repo_key, rel_path)
);
`

// migrationV6RemoteTreesSQL keys the server-side index by a random tree_id per
// checkout, records the paths kode server rejected, and drops the pushed-hash
// rows of the per-repo_key manifest they no longer describe.
const migrationV6RemoteTreesSQL = `
DELETE FROM codeindex_remote_files;

CREATE TABLE codeindex_remote_trees (
	worktree_root TEXT NOT NULL,
	remote_url    TEXT NOT NULL,
	repo_key      TEXT NOT NULL,
	tree_id       TEXT NOT NULL,
	in_sync       INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (worktree_root, remote_url, repo_key)
);

CREATE TABLE codeindex_remote_rejected (
	worktree_root TEXT NOT NULL,
	remote_url    TEXT NOT NULL,
	repo_key      TEXT NOT NULL,
	rel_path      TEXT NOT NULL,
	sha256        TEXT NOT NULL,
	reason        TEXT NOT NULL,
	PRIMARY KEY (worktree_root, remote_url, repo_key, rel_path)
);
`

// migrationV8PlainFTSAndRedactSQL rebuilds the chunk FTS table so that "_"
// separates words, which lets a query find a name by any of its parts and
// whatever underscores surround it. Every file is indexed again, since chunks
// are now cut from redacted text, and uploaded again; remoteHash is what keeps
// that true when an upload fails.
const migrationV8PlainFTSAndRedactSQL = `
DROP TABLE ast_chunks_fts;

CREATE VIRTUAL TABLE ast_chunks_fts USING fts5(
	rel_path,
	symbol_name,
	content,
	tokenize = 'unicode61'
);

INSERT INTO ast_chunks_fts(rowid, rel_path, symbol_name, content)
SELECT id, rel_path, symbol_name, content FROM ast_chunks;

UPDATE merkle_files SET sha256 = '', mtime_ns = 0;

DELETE FROM codeindex_remote_files;
`

// Migrations returns the immutable SQLite schema migrations owned by codeindex.
func Migrations() []sqlite.Migration {
	return []sqlite.Migration{
		{
			Version: 1,
			Name:    "codeindex_merkle_ast_fts",
			SQL:     migrationV1CodeIndexSQL,
		},
		{
			Version: 2,
			Name:    "codeindex_stat_vector_reuse_sync_time",
			SQL:     migrationV2StatAndReuseSQL,
		},
		{
			Version: 5,
			Name:    "codeindex_remote_sync_state",
			SQL:     migrationV5RemoteCodeSyncSQL,
		},
		{
			Version: 6,
			Name:    "codeindex_remote_trees",
			SQL:     migrationV6RemoteTreesSQL,
		},
		{
			Version: 8,
			Name:    "codeindex_plain_fts_redacted_chunks",
			SQL:     migrationV8PlainFTSAndRedactSQL,
		},
	}
}

// DBProvider abstracts lazy SQLite handle acquisition (satisfied by *sqlite.LazyDB).
type DBProvider interface {
	DB(ctx context.Context) (*sql.DB, error)
}

// IndexedFileRecord bundles a scanned file's Merkle metadata with its parsed AST artifacts.
type IndexedFileRecord struct {
	File   ScannedFile
	Parsed ParsedFile
}

// PendingChunk identifies an AST chunk awaiting vector embedding for the active model.
type PendingChunk struct {
	ChunkID    int64
	RelPath    string
	SymbolName string
	Content    string
}

// ChunkEmbedding pairs an ast_chunks primary key with its raw embedding vector.
type ChunkEmbedding struct {
	ChunkID int64
	Vector  []float32
}

type cachedEmbeddingBlob struct {
	dim  int
	blob []byte
}

// storedFile is the merkle_files row a sync compares against.
type storedFile struct {
	sha  string
	lang string
	stat fileStat
}

// unchanged reports whether what the index holds of the file rel still stands.
// One made before kode knew the language of the file has no symbols of it.
func (f storedFile) unchanged(rel string, now fileStat) bool {
	return f.stat == now && f.lang == DetectLanguage(rel)
}

// SyncBatch is one transaction of a sync. Deletions run after the upserts, so
// a renamed file's vectors are still there to be reused.
type SyncBatch struct {
	// Upserts are files whose content changed: symbols and chunks are replaced.
	Upserts []IndexedFileRecord
	// Touched are files whose content is unchanged but whose stat changed.
	Touched []ScannedFile
	Deleted []string
	// EmbeddingModel, when set, lets new chunks take an existing vector of this
	// model for the same content from any worktree.
	EmbeddingModel string
	// Final marks the last batch of a sync, which records the sync time.
	Final bool
}

// Store persists worktree-scoped file hashes, AST symbols, FTS5 chunks, and vectors in state.db.
type Store struct {
	dbProv    DBProvider
	purgeOnce sync.Once
}

// NewStore creates a codeindex SQLite Store backed by dbProv.
func NewStore(dbProv DBProvider) *Store {
	return &Store{dbProv: dbProv}
}

// FileHashes loads all stored (rel_path -> sha256) rows for worktreeRoot.
func (s *Store) FileHashes(ctx context.Context, worktreeRoot string) (map[string]string, error) {
	files, err := s.storedFiles(ctx, worktreeRoot)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(files))
	for rel, f := range files {
		out[rel] = f.sha
	}
	return out, nil
}

func (s *Store) storedFiles(ctx context.Context, worktreeRoot string) (map[string]storedFile, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT rel_path, sha256, language, byte_size, mtime_ns, inode FROM merkle_files WHERE worktree_root = ?;`,
		worktreeRoot,
	)
	if err != nil {
		return nil, fmt.Errorf("query merkle_files: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]storedFile)
	for rows.Next() {
		var rel string
		var f storedFile
		var inode int64
		if err := rows.Scan(&rel, &f.sha, &f.lang, &f.stat.size, &f.stat.modTimeNs, &inode); err != nil {
			return nil, fmt.Errorf("scan merkle_files: %w", err)
		}
		f.stat.inode = uint64(inode)
		out[rel] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate merkle_files: %w", err)
	}
	return out, nil
}

// LookupCachedOutline fetches stored SymbolOutline rows when (worktreeRoot, relPath)
// matches wantSHA256 in merkle_files, avoiding redundant AST parsing.
func (s *Store) LookupCachedOutline(
	ctx context.Context,
	worktreeRoot, relPath, wantSHA256 string,
) (ParsedFile, bool, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return ParsedFile{}, false, err
	}

	var storedSHA, lang string
	var lineCount int
	rowErr := db.QueryRowContext(ctx,
		`SELECT sha256, language, line_count FROM merkle_files WHERE worktree_root = ? AND rel_path = ?;`,
		worktreeRoot, relPath,
	).Scan(&storedSHA, &lang, &lineCount)
	if errors.Is(rowErr, sql.ErrNoRows) {
		return ParsedFile{}, false, nil
	}
	if rowErr != nil {
		return ParsedFile{}, false, fmt.Errorf("lookup merkle_files %s: %w", relPath, rowErr)
	}
	if storedSHA != wantSHA256 || lang != DetectLanguage(relPath) {
		return ParsedFile{}, false, nil
	}

	rows, err := db.QueryContext(ctx, `
		SELECT name, kind, receiver, signature, start_line, end_line, top_level
		FROM ast_symbols
		WHERE worktree_root = ? AND rel_path = ?
		ORDER BY symbol_index ASC;`,
		worktreeRoot, relPath,
	)
	if err != nil {
		return ParsedFile{}, false, fmt.Errorf("query ast_symbols %s: %w", relPath, err)
	}
	defer func() { _ = rows.Close() }()

	var syms []SymbolOutline
	for rows.Next() {
		var sym SymbolOutline
		var topInt int
		if err := rows.Scan(&sym.Name, &sym.Kind, &sym.Receiver, &sym.Signature, &sym.StartLine, &sym.EndLine, &topInt); err != nil {
			return ParsedFile{}, false, fmt.Errorf("scan ast_symbols: %w", err)
		}
		sym.TopLevel = topInt != 0
		syms = append(syms, sym)
	}
	if err := rows.Err(); err != nil {
		return ParsedFile{}, false, fmt.Errorf("iterate ast_symbols: %w", err)
	}

	return ParsedFile{
		RelPath:   relPath,
		Language:  lang,
		LineCount: lineCount,
		Symbols:   syms,
	}, true, nil
}

// ApplySyncBatch applies one batch of a sync for worktreeRoot in a single transaction.
func (s *Store) ApplySyncBatch(ctx context.Context, worktreeRoot string, b SyncBatch) error {
	if len(b.Upserts) == 0 && len(b.Touched) == 0 && len(b.Deleted) == 0 && !b.Final {
		return nil
	}

	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin codeindex sync tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := time.Now().UTC().Format(time.RFC3339Nano)
	for _, rec := range b.Upserts {
		if err := upsertOneFileTx(ctx, tx, worktreeRoot, b.EmbeddingModel, rec, nowUTC); err != nil {
			return err
		}
	}
	for _, f := range b.Touched {
		if _, err := tx.ExecContext(ctx,
			`UPDATE merkle_files SET byte_size = ?, mtime_ns = ?, inode = ? WHERE worktree_root = ? AND rel_path = ?;`,
			f.ByteSize, f.ModTimeNs, int64(f.Inode), worktreeRoot, f.RelPath,
		); err != nil {
			return fmt.Errorf("update merkle_files stat %s: %w", f.RelPath, err)
		}
	}
	for _, delRel := range b.Deleted {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM merkle_files WHERE worktree_root = ? AND rel_path = ?;`,
			worktreeRoot, delRel,
		); err != nil {
			return fmt.Errorf("delete merkle_files %s: %w", delRel, err)
		}
	}
	if b.Final {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO codeindex_syncs (worktree_root, synced_at) VALUES (?, ?);`,
			worktreeRoot, nowUTC,
		); err != nil {
			return fmt.Errorf("record codeindex sync time: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit codeindex sync tx: %w", err)
	}
	return nil
}

func (s *Store) worktreeRoots(ctx context.Context) ([]string, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT worktree_root FROM merkle_files;`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var roots []string
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	return roots, rows.Err()
}

// purgeMissingWorktrees removes the rows of worktrees whose directory no longer
// exists, such as removed sub-agent worktrees that still had work. It runs at
// most once per Store.
func (s *Store) purgeMissingWorktrees(ctx context.Context) {
	s.purgeOnce.Do(func() {
		roots, err := s.worktreeRoots(ctx)
		if err != nil {
			return
		}
		for _, root := range roots {
			if _, statErr := os.Stat(root); errors.Is(statErr, fs.ErrNotExist) {
				_ = s.PurgeWorktree(ctx, root)
			}
		}
	})
}

// PurgeWorktree removes all indexed Merkle files, AST symbols, chunks, FTS5 postings
// and remote sync state belonging to worktreeRoot (used when a worktree is removed).
func (s *Store) PurgeWorktree(ctx context.Context, worktreeRoot string) error {
	if s == nil || s.dbProv == nil || worktreeRoot == "" {
		return nil
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	for _, table := range []string{
		"merkle_files", "codeindex_syncs",
		"codeindex_remote_files", "codeindex_remote_trees", "codeindex_remote_rejected",
	} {
		if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE worktree_root = ?;`, worktreeRoot); err != nil {
			return fmt.Errorf("purge worktree %s from %s: %w", worktreeRoot, table, err)
		}
	}
	return nil
}

func upsertOneFileTx(
	ctx context.Context,
	tx *sql.Tx,
	worktreeRoot, embeddingModel string,
	rec IndexedFileRecord,
	nowUTC string,
) error {
	relPath := rec.File.RelPath
	// Look vectors up before this file's old chunks are deleted, so unchanged
	// chunks of a modified file keep theirs too.
	reusableVecs, err := reusableVectorsTx(ctx, tx, embeddingModel, rec.Parsed.Chunks)
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM merkle_files WHERE worktree_root = ? AND rel_path = ?;`,
		worktreeRoot, relPath,
	); err != nil {
		return fmt.Errorf("replace merkle_files %s: %w", relPath, err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO merkle_files (worktree_root, rel_path, sha256, language, line_count, byte_size, indexed_at, mtime_ns, inode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		worktreeRoot,
		relPath,
		rec.File.SHA256,
		rec.File.Language,
		rec.File.LineCount,
		rec.File.ByteSize,
		nowUTC,
		rec.File.ModTimeNs,
		int64(rec.File.Inode),
	); err != nil {
		return fmt.Errorf("insert merkle_files %s: %w", relPath, err)
	}

	for idx, sym := range rec.Parsed.Symbols {
		topInt := 0
		if sym.TopLevel {
			topInt = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ast_symbols (
				worktree_root, rel_path, symbol_index, name, kind, receiver, signature, start_line, end_line, top_level
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			worktreeRoot,
			relPath,
			idx,
			sym.Name,
			sym.Kind,
			sym.Receiver,
			sym.Signature,
			sym.StartLine,
			sym.EndLine,
			topInt,
		); err != nil {
			return fmt.Errorf("insert ast_symbols %s[%d]: %w", relPath, idx, err)
		}
	}

	for idx, ch := range rec.Parsed.Chunks {
		var embModel string
		var embDim int
		var embBlob []byte
		if cached, ok := reusableVecs[ch.ContentSHA256]; ok {
			embModel = embeddingModel
			embDim = cached.dim
			embBlob = cached.blob
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ast_chunks (
				worktree_root, rel_path, chunk_index, symbol_name, symbol_kind,
				start_line, end_line, content, content_sha256,
				embedding_model, embedding_dim, embedding
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
			worktreeRoot,
			relPath,
			idx,
			ch.SymbolName,
			ch.SymbolKind,
			ch.StartLine,
			ch.EndLine,
			ch.Content,
			ch.ContentSHA256,
			embModel,
			embDim,
			embBlob,
		); err != nil {
			return fmt.Errorf("insert ast_chunks %s[%d]: %w", relPath, idx, err)
		}
	}
	return nil
}

// reusableVectorsTx finds, for each chunk's content hash, a vector of model
// already stored for the same content anywhere in the table.
func reusableVectorsTx(
	ctx context.Context,
	tx *sql.Tx,
	model string,
	chunks []ASTChunk,
) (map[string]cachedEmbeddingBlob, error) {
	if model == "" || len(chunks) == 0 {
		return nil, nil
	}
	out := make(map[string]cachedEmbeddingBlob)
	for _, ch := range chunks {
		if _, seen := out[ch.ContentSHA256]; seen {
			continue
		}
		var c cachedEmbeddingBlob
		err := tx.QueryRowContext(ctx, `
			SELECT embedding_dim, embedding FROM ast_chunks
			WHERE embedding_model = ? AND content_sha256 = ? AND embedding IS NOT NULL AND embedding_dim > 0
			LIMIT 1;`,
			model, ch.ContentSHA256,
		).Scan(&c.dim, &c.blob)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("query reusable chunk vector: %w", err)
		}
		if len(c.blob) == c.dim*4 {
			out[ch.ContentSHA256] = c
		}
	}
	return out, nil
}

// PendingEmbeddingChunks lists chunks in worktreeRoot that have neither an
// embedding for model nor a failure recorded for it.
func (s *Store) PendingEmbeddingChunks(
	ctx context.Context,
	worktreeRoot, model string,
	limit int,
) ([]PendingChunk, error) {
	model = strings.TrimSpace(model)
	if model == "" || limit <= 0 {
		return nil, nil
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx, `
		SELECT id, rel_path, symbol_name, content
		FROM ast_chunks
		WHERE worktree_root = ? AND embedding_model != ?
		ORDER BY id ASC
		LIMIT ?;`,
		worktreeRoot, model, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query pending embeddings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []PendingChunk
	for rows.Next() {
		var p PendingChunk
		if err := rows.Scan(&p.ChunkID, &p.RelPath, &p.SymbolName, &p.Content); err != nil {
			return nil, fmt.Errorf("scan pending embedding: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending embeddings: %w", err)
	}
	return out, nil
}

// SaveChunkEmbeddings persists L2-normalized little-endian float32 vector BLOBs
// for items. An item whose vector cannot be normalized is marked failed.
func (s *Store) SaveChunkEmbeddings(ctx context.Context, model string, items []ChunkEmbedding) error {
	model = strings.TrimSpace(model)
	if model == "" || len(items) == 0 {
		return nil
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin save embeddings tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, item := range items {
		blob, dim, _ := EncodeNormalizedFloat32(item.Vector)
		if _, err := tx.ExecContext(ctx, `
			UPDATE ast_chunks
			SET embedding_model = ?, embedding_dim = ?, embedding = ?
			WHERE id = ?;`,
			model, dim, blob, item.ChunkID,
		); err != nil {
			return fmt.Errorf("update chunk %d embedding: %w", item.ChunkID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit save embeddings tx: %w", err)
	}
	return nil
}

// MarkEmbeddingFailed records that the endpoint rejected these chunks for
// model, so they are not sent again until their content changes.
func (s *Store) MarkEmbeddingFailed(ctx context.Context, model string, chunkIDs []int64) error {
	items := make([]ChunkEmbedding, len(chunkIDs))
	for i, id := range chunkIDs {
		items[i] = ChunkEmbedding{ChunkID: id}
	}
	return s.SaveChunkEmbeddings(ctx, model, items)
}

// status counts the index rows of worktreeRoot; embedding counts stay 0 when
// model is empty.
func (s *Store) status(ctx context.Context, worktreeRoot, model string) (IndexStatus, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return IndexStatus{}, err
	}
	st := IndexStatus{EmbeddingModel: model}
	var syncedAt sql.NullString
	err = db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM merkle_files WHERE worktree_root = ?1),
			(SELECT COUNT(*) FROM ast_chunks WHERE worktree_root = ?1),
			(SELECT COUNT(*) FROM ast_chunks WHERE worktree_root = ?1 AND ?2 != ''
				AND embedding_model = ?2 AND embedding IS NOT NULL),
			(SELECT COUNT(*) FROM ast_chunks WHERE worktree_root = ?1 AND ?2 != '' AND embedding_model != ?2),
			(SELECT synced_at FROM codeindex_syncs WHERE worktree_root = ?1);`,
		worktreeRoot, model,
	).Scan(&st.Files, &st.Chunks, &st.EmbeddedChunks, &st.PendingEmbeddings, &syncedAt)
	if err != nil {
		return IndexStatus{}, fmt.Errorf("query codeindex status: %w", err)
	}
	if syncedAt.Valid {
		st.LastSync, _ = time.Parse(time.RFC3339Nano, syncedAt.String)
	}
	return st, nil
}

// EncodeNormalizedFloat32 L2-normalizes vec and packs it as little-endian float32 bytes.
// Zero-length, zero-norm, NaN, or Inf vectors return ok=false.
func EncodeNormalizedFloat32(vec []float32) (blob []byte, dim int, ok bool) {
	if len(vec) == 0 {
		return nil, 0, false
	}
	var sumSq float64
	for _, v := range vec {
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return nil, 0, false
		}
		sumSq += fv * fv
	}
	if sumSq <= 0 || math.IsNaN(sumSq) || math.IsInf(sumSq, 0) {
		return nil, 0, false
	}
	invNorm := 1.0 / math.Sqrt(sumSq)

	out := make([]byte, len(vec)*4)
	for i, v := range vec {
		normVal := float32(float64(v) * invNorm)
		binary.LittleEndian.PutUint32(out[i*4:(i+1)*4], math.Float32bits(normVal))
	}
	return out, len(vec), true
}

// DecodeFloat32Vector unpacks a little-endian float32 BLOB of expectedDim floats.
func DecodeFloat32Vector(blob []byte, expectedDim int) ([]float32, bool) {
	if expectedDim <= 0 || len(blob) != expectedDim*4 {
		return nil, false
	}
	out := make([]float32, expectedDim)
	for i := range expectedDim {
		bits := binary.LittleEndian.Uint32(blob[i*4 : (i+1)*4])
		out[i] = math.Float32frombits(bits)
	}
	return out, true
}

// DotProductNormalized computes the cosine similarity of an L2-normalized query
// and a packed little-endian normalized float32 BLOB without allocating.
func DotProductNormalized(normQuery []float32, blob []byte) (float64, bool) {
	if len(normQuery) == 0 || len(blob) != len(normQuery)*4 {
		return 0, false
	}
	var dot float64
	for i, q := range normQuery {
		bits := binary.LittleEndian.Uint32(blob[i*4 : (i+1)*4])
		v := math.Float32frombits(bits)
		dot += float64(q) * float64(v)
	}
	if math.IsNaN(dot) || math.IsInf(dot, 0) {
		return 0, false
	}
	return dot, true
}
