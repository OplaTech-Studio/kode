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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// migrationV14SharedContentsSQL stores what the index knows of a file once per
// version of that file instead of once per worktree, so the worktree of an agent
// costs a list of its files and nothing more. The FTS table reads its text from
// code_chunks instead of keeping a second copy. Vectors are kept. A file whose
// hash an earlier migration cleared gets one of its own, which no file matches,
// so that the next sync reads it again.
const migrationV14SharedContentsSQL = `
CREATE TABLE code_contents (
	id         INTEGER PRIMARY KEY,
	rel_path   TEXT NOT NULL,
	sha256     TEXT NOT NULL,
	language   TEXT NOT NULL,
	line_count INTEGER NOT NULL,
	UNIQUE (rel_path, sha256, language)
);

CREATE TABLE code_files (
	worktree_root TEXT NOT NULL,
	rel_path      TEXT NOT NULL,
	content_id    INTEGER NOT NULL REFERENCES code_contents(id),
	byte_size     INTEGER NOT NULL,
	mtime_ns      INTEGER NOT NULL,
	inode         INTEGER NOT NULL,
	PRIMARY KEY (worktree_root, rel_path)
) WITHOUT ROWID;
CREATE INDEX idx_code_files_content ON code_files(content_id);

CREATE TABLE code_symbols (
	content_id   INTEGER NOT NULL REFERENCES code_contents(id) ON DELETE CASCADE,
	symbol_index INTEGER NOT NULL,
	name         TEXT NOT NULL,
	kind         TEXT NOT NULL,
	receiver     TEXT NOT NULL,
	signature    TEXT NOT NULL,
	start_line   INTEGER NOT NULL,
	end_line     INTEGER NOT NULL,
	top_level    INTEGER NOT NULL,
	PRIMARY KEY (content_id, symbol_index)
) WITHOUT ROWID;

CREATE TABLE code_chunks (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	content_id      INTEGER NOT NULL REFERENCES code_contents(id) ON DELETE CASCADE,
	chunk_index     INTEGER NOT NULL,
	rel_path        TEXT NOT NULL,
	symbol_name     TEXT NOT NULL,
	symbol_kind     TEXT NOT NULL,
	start_line      INTEGER NOT NULL,
	end_line        INTEGER NOT NULL,
	content         TEXT NOT NULL,
	content_sha256  TEXT NOT NULL,
	embedding_model TEXT NOT NULL DEFAULT '',
	embedding_dim   INTEGER NOT NULL DEFAULT 0,
	embedding       BLOB,
	UNIQUE (content_id, chunk_index)
);

INSERT INTO code_contents (id, rel_path, sha256, language, line_count)
SELECT MIN(rowid), rel_path, CASE sha256 WHEN '' THEN 'stale-' || rowid ELSE sha256 END AS sha, language, line_count
FROM merkle_files GROUP BY rel_path, sha, language;

INSERT INTO code_files (worktree_root, rel_path, content_id, byte_size, mtime_ns, inode)
SELECT m.worktree_root, m.rel_path, c.id, m.byte_size, m.mtime_ns, m.inode
FROM merkle_files m JOIN code_contents c ON c.rel_path = m.rel_path AND c.language = m.language
	AND c.sha256 = CASE m.sha256 WHEN '' THEN 'stale-' || m.rowid ELSE m.sha256 END;

INSERT INTO code_symbols (content_id, symbol_index, name, kind, receiver, signature, start_line, end_line, top_level)
SELECT m.rowid, s.symbol_index, s.name, s.kind, s.receiver, s.signature, s.start_line, s.end_line, s.top_level
FROM ast_symbols s JOIN merkle_files m USING (worktree_root, rel_path)
WHERE m.rowid IN (SELECT id FROM code_contents);

INSERT INTO code_chunks (id, content_id, chunk_index, rel_path, symbol_name, symbol_kind, start_line, end_line,
	content, content_sha256, embedding_model, embedding_dim, embedding)
SELECT k.id, m.rowid, k.chunk_index, k.rel_path, k.symbol_name, k.symbol_kind, k.start_line, k.end_line,
	k.content, k.content_sha256, k.embedding_model, k.embedding_dim, k.embedding
FROM ast_chunks k JOIN merkle_files m USING (worktree_root, rel_path)
WHERE m.rowid IN (SELECT id FROM code_contents);

DROP TABLE ast_chunks;
DROP TABLE ast_chunks_fts;
DROP TABLE ast_symbols;
DROP TABLE merkle_files;

CREATE INDEX idx_code_chunks_vector ON code_chunks(embedding_model, content_sha256) WHERE embedding IS NOT NULL;

CREATE VIRTUAL TABLE code_chunks_fts USING fts5(
	rel_path,
	symbol_name,
	content,
	content = 'code_chunks',
	content_rowid = 'id',
	tokenize = 'unicode61'
);
INSERT INTO code_chunks_fts(code_chunks_fts) VALUES ('rebuild');

CREATE TRIGGER trg_code_chunks_ai AFTER INSERT ON code_chunks BEGIN
	INSERT INTO code_chunks_fts(rowid, rel_path, symbol_name, content)
	VALUES (new.id, new.rel_path, new.symbol_name, new.content);
END;

CREATE TRIGGER trg_code_chunks_ad AFTER DELETE ON code_chunks BEGIN
	INSERT INTO code_chunks_fts(code_chunks_fts, rowid, rel_path, symbol_name, content)
	VALUES ('delete', old.id, old.rel_path, old.symbol_name, old.content);
END;
`

// dropUnusedContentsSQL removes the contents that no worktree has any more,
// with their symbols, chunks and FTS postings.
const dropUnusedContentsSQL = `
DELETE FROM code_contents WHERE NOT EXISTS (SELECT 1 FROM code_files WHERE content_id = code_contents.id);`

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
		{
			Version: 14,
			Name:    "codeindex_shared_contents",
			SQL:     migrationV14SharedContentsSQL,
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

// ChunkEmbedding pairs a code_chunks primary key with its raw embedding vector.
type ChunkEmbedding struct {
	ChunkID int64
	Vector  []float32
}

type cachedEmbeddingBlob struct {
	dim  int
	blob []byte
}

// storedFile is the code_files row a sync compares against.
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

// SyncBatch is one transaction of a sync.
type SyncBatch struct {
	// Upserts are files whose content the index did not hold.
	Upserts []IndexedFileRecord
	// Shared are files whose content the index already holds, from another
	// worktree or an earlier state of this one. One whose content is gone by
	// now is left out, and the next sync reads it again.
	Shared []ScannedFile
	// Touched are files whose content is unchanged but whose stat changed.
	Touched []ScannedFile
	Deleted []string
	// EmbeddingModel, when set, lets new chunks take an existing vector of this
	// model for the same content from any worktree.
	EmbeddingModel string
	// Final marks the last batch of a sync, which records the sync time and
	// drops what no worktree uses. Until then a changed or renamed file's
	// vectors are still there to be reused.
	Final bool
}

// Store persists worktree-scoped file hashes, AST symbols, FTS5 chunks, and vectors in state.db.
type Store struct {
	dbProv    DBProvider
	purgeOnce sync.Once
}

// localDBWrites counts committed mutations to code_files inside this process
// (across all Store instances), pairing with SQLite's PRAGMA data_version
// (which detects writes from other connections) to invalidate cached roots.
var localDBWrites atomic.Int64

// dataVersion returns SQLite's per-connection PRAGMA data_version, which
// increments whenever another database connection commits a write.
func (s *Store) dataVersion(ctx context.Context) (int64, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return 0, err
	}
	var ver int64
	if err := db.QueryRowContext(ctx, `PRAGMA data_version;`).Scan(&ver); err != nil {
		return 0, fmt.Errorf("query data_version: %w", err)
	}
	return ver, nil
}

// dbFile returns the on-disk file path of the main SQLite database, or "" for
// an in-memory database.
func (s *Store) dbFile(ctx context.Context) (string, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return "", err
	}
	var file string
	if err := db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main';`).Scan(&file); err != nil {
		return "", fmt.Errorf("query database_list: %w", err)
	}
	return file, nil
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
		`SELECT f.rel_path, c.sha256, c.language, f.byte_size, f.mtime_ns, f.inode
		FROM code_files f JOIN code_contents c ON c.id = f.content_id WHERE f.worktree_root = ?;`,
		worktreeRoot,
	)
	if err != nil {
		return nil, fmt.Errorf("query code_files: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]storedFile)
	for rows.Next() {
		var rel string
		var f storedFile
		var inode int64
		if err := rows.Scan(&rel, &f.sha, &f.lang, &f.stat.size, &f.stat.modTimeNs, &inode); err != nil {
			return nil, fmt.Errorf("scan code_files: %w", err)
		}
		f.stat.inode = uint64(inode)
		out[rel] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate code_files: %w", err)
	}
	return out, nil
}

// contentID finds what the index holds of relPath with the hash sha, for the
// language kode now takes the file for.
func contentID(ctx context.Context, db *sql.DB, relPath, sha string) (id int64, lineCount int, found bool, err error) {
	err = db.QueryRowContext(ctx,
		`SELECT id, line_count FROM code_contents WHERE rel_path = ? AND sha256 = ? AND language = ?;`,
		relPath, sha, DetectLanguage(relPath),
	).Scan(&id, &lineCount)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("lookup code_contents %s: %w", relPath, err)
	}
	return id, lineCount, true, nil
}

// holds reports whether the index already has the content of f.
func (s *Store) holds(ctx context.Context, f ScannedFile) (bool, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return false, err
	}
	_, _, found, err := contentID(ctx, db, f.RelPath, f.SHA256)
	return found, err
}

// LookupCachedOutline fetches the stored outline of relPath with the hash
// wantSHA256, avoiding redundant AST parsing.
func (s *Store) LookupCachedOutline(ctx context.Context, relPath, wantSHA256 string) (ParsedFile, bool, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return ParsedFile{}, false, err
	}
	id, lineCount, found, err := contentID(ctx, db, relPath, wantSHA256)
	if err != nil || !found {
		return ParsedFile{}, false, err
	}

	rows, err := db.QueryContext(ctx, `
		SELECT name, kind, receiver, signature, start_line, end_line, top_level
		FROM code_symbols
		WHERE content_id = ?
		ORDER BY symbol_index ASC;`,
		id,
	)
	if err != nil {
		return ParsedFile{}, false, fmt.Errorf("query code_symbols %s: %w", relPath, err)
	}
	defer func() { _ = rows.Close() }()

	var syms []SymbolOutline
	for rows.Next() {
		var sym SymbolOutline
		var topInt int
		if err := rows.Scan(&sym.Name, &sym.Kind, &sym.Receiver, &sym.Signature, &sym.StartLine, &sym.EndLine, &topInt); err != nil {
			return ParsedFile{}, false, fmt.Errorf("scan code_symbols: %w", err)
		}
		sym.TopLevel = topInt != 0
		syms = append(syms, sym)
	}
	if err := rows.Err(); err != nil {
		return ParsedFile{}, false, fmt.Errorf("iterate code_symbols: %w", err)
	}

	return ParsedFile{
		RelPath:   relPath,
		Language:  DetectLanguage(relPath),
		LineCount: lineCount,
		Symbols:   syms,
	}, true, nil
}

// ApplySyncBatch applies one batch of a sync for worktreeRoot in a single transaction.
func (s *Store) ApplySyncBatch(ctx context.Context, worktreeRoot string, b SyncBatch) error {
	if len(b.Upserts) == 0 && len(b.Shared) == 0 && len(b.Touched) == 0 && len(b.Deleted) == 0 && !b.Final {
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
	var rows newRows
	for _, rec := range b.Upserts {
		if err := rows.addFile(ctx, tx, worktreeRoot, b.EmbeddingModel, rec); err != nil {
			return err
		}
	}
	if err := rows.insert(ctx, tx); err != nil {
		return err
	}
	for _, f := range b.Shared {
		if _, err := linkFileTx(ctx, tx, worktreeRoot, f); err != nil {
			return err
		}
	}
	for _, f := range b.Touched {
		if _, err := tx.ExecContext(ctx,
			`UPDATE code_files SET byte_size = ?, mtime_ns = ?, inode = ? WHERE worktree_root = ? AND rel_path = ?;`,
			f.ByteSize, f.ModTimeNs, int64(f.Inode), worktreeRoot, f.RelPath,
		); err != nil {
			return fmt.Errorf("update code_files stat %s: %w", f.RelPath, err)
		}
	}
	for _, delRel := range b.Deleted {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM code_files WHERE worktree_root = ? AND rel_path = ?;`,
			worktreeRoot, delRel,
		); err != nil {
			return fmt.Errorf("delete code_files %s: %w", delRel, err)
		}
	}
	if b.Final {
		if _, err := tx.ExecContext(ctx, dropUnusedContentsSQL); err != nil {
			return fmt.Errorf("drop unused code_contents: %w", err)
		}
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
	if len(b.Upserts) > 0 || len(b.Shared) > 0 || len(b.Deleted) > 0 {
		localDBWrites.Add(1)
	}
	return nil
}

func (s *Store) worktreeRoots(ctx context.Context) ([]string, error) {
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT worktree_root FROM code_files;`)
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

// PurgeWorktree removes the local files and per-file remote sync state of
// worktreeRoot, and what only its files held (used when a worktree is removed).
// codeindex_remote_trees keeps the worktree's tree_id (marked out of sync) so
// dropGoneTrees can delete the index on kode server before forgetting it.
func (s *Store) PurgeWorktree(ctx context.Context, worktreeRoot string) error {
	if s == nil || s.dbProv == nil || worktreeRoot == "" {
		return nil
	}
	db, err := s.dbProv.DB(ctx)
	if err != nil {
		return err
	}
	for _, table := range []string{
		"code_files", "codeindex_syncs",
		"codeindex_remote_files", "codeindex_remote_rejected",
	} {
		if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE worktree_root = ?;`, worktreeRoot); err != nil {
			return fmt.Errorf("purge worktree %s from %s: %w", worktreeRoot, table, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE codeindex_remote_trees SET in_sync = 0 WHERE worktree_root = ?;`, worktreeRoot); err != nil {
		return fmt.Errorf("mark remote tree of %s out of sync: %w", worktreeRoot, err)
	}
	if _, err := db.ExecContext(ctx, dropUnusedContentsSQL); err != nil {
		return fmt.Errorf("purge the contents of worktree %s: %w", worktreeRoot, err)
	}
	localDBWrites.Add(1)
	return nil
}

// linkFileTx records that worktreeRoot has the file f with a content the index
// holds, and reports false when it holds none.
func linkFileTx(ctx context.Context, tx *sql.Tx, worktreeRoot string, f ScannedFile) (bool, error) {
	res, err := tx.ExecContext(ctx, `
		INSERT INTO code_files (worktree_root, rel_path, content_id, byte_size, mtime_ns, inode)
		SELECT ?, rel_path, id, ?, ?, ? FROM code_contents WHERE rel_path = ? AND sha256 = ? AND language = ?
		ON CONFLICT (worktree_root, rel_path) DO UPDATE SET
			content_id = excluded.content_id, byte_size = excluded.byte_size,
			mtime_ns = excluded.mtime_ns, inode = excluded.inode;`,
		worktreeRoot, f.ByteSize, f.ModTimeNs, int64(f.Inode), f.RelPath, f.SHA256, f.Language,
	)
	if err != nil {
		return false, fmt.Errorf("link code_files %s: %w", f.RelPath, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// newRows gathers the symbols and the chunks of the files of a batch. After each statement the
// search index writes what it has of it, so one for each row took most of the time of a first
// index, and a minute for a generated file with very many names.
type newRows struct{ symbols, chunks [][]any }

const rowsPerInsert = 200

func (r *newRows) insert(ctx context.Context, tx *sql.Tx) error {
	for _, t := range []struct {
		into string
		rows [][]any
	}{
		{`code_symbols (content_id, symbol_index, name, kind, receiver, signature, start_line, end_line, top_level)`, r.symbols},
		{`code_chunks (content_id, rel_path, chunk_index, symbol_name, symbol_kind, start_line, end_line, content, content_sha256,
			embedding_model, embedding_dim, embedding)`, r.chunks},
	} {
		for rows := range slices.Chunk(t.rows, rowsPerInsert) {
			row := "(" + strings.Repeat("?, ", len(rows[0])-1) + "?)"
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+t.into+` VALUES `+strings.Repeat(row+", ", len(rows)-1)+row+`;`, slices.Concat(rows...)...); err != nil {
				return fmt.Errorf("insert the symbols and chunks of new files: %w", err)
			}
		}
	}
	return nil
}

// addFile records that worktreeRoot has the file of rec, and gathers the rows of a content
// that the index does not hold.
func (r *newRows) addFile(
	ctx context.Context,
	tx *sql.Tx,
	worktreeRoot, embeddingModel string,
	rec IndexedFileRecord,
) error {
	relPath := rec.File.RelPath
	// Another worktree may have stored this content while it was being parsed.
	if linked, err := linkFileTx(ctx, tx, worktreeRoot, rec.File); err != nil || linked {
		return err
	}
	reusableVecs, err := reusableVectorsTx(ctx, tx, embeddingModel, rec.Parsed.Chunks)
	if err != nil {
		return err
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO code_contents (rel_path, sha256, language, line_count) VALUES (?, ?, ?, ?);`,
		relPath, rec.File.SHA256, rec.File.Language, rec.File.LineCount,
	)
	if err != nil {
		return fmt.Errorf("insert code_contents %s: %w", relPath, err)
	}
	content, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("insert code_contents %s: %w", relPath, err)
	}
	if _, err := linkFileTx(ctx, tx, worktreeRoot, rec.File); err != nil {
		return err
	}

	for idx, sym := range rec.Parsed.Symbols {
		r.symbols = append(r.symbols, []any{
			content, idx, sym.Name, sym.Kind, sym.Receiver, sym.Signature, sym.StartLine, sym.EndLine, sym.TopLevel,
		})
	}
	for idx, ch := range rec.Parsed.Chunks {
		vec, model := reusableVecs[ch.ContentSHA256], ""
		if vec.dim > 0 {
			model = embeddingModel
		}
		r.chunks = append(r.chunks, []any{
			content, relPath, idx, ch.SymbolName, ch.SymbolKind, ch.StartLine, ch.EndLine, ch.Content, ch.ContentSHA256,
			model, vec.dim, vec.blob,
		})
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
			SELECT embedding_dim, embedding FROM code_chunks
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
		SELECT c.id, c.rel_path, c.symbol_name, c.content
		FROM code_files f JOIN code_chunks c ON c.content_id = f.content_id
		WHERE f.worktree_root = ? AND c.embedding_model != ?
		ORDER BY c.id ASC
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
			UPDATE code_chunks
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
		WITH chunks AS (
			SELECT c.embedding_model AS model, c.embedding IS NOT NULL AS embedded
			FROM code_files f JOIN code_chunks c ON c.content_id = f.content_id
			WHERE f.worktree_root = ?1
		)
		SELECT
			(SELECT COUNT(*) FROM code_files WHERE worktree_root = ?1),
			(SELECT COUNT(*) FROM chunks),
			(SELECT COUNT(*) FROM chunks WHERE ?2 != '' AND model = ?2 AND embedded),
			(SELECT COUNT(*) FROM chunks WHERE ?2 != '' AND model != ?2),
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
