// Package sqlitegraph implements kode's local SQLite Temporal Knowledge Graph
// (entities, valid_from/invalidated_at relations, episodes, FTS5 + 1-2 hop SQL
// traversal, transactional write-through outbox, and read-only server mirroring).
package sqlitegraph

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

const (
	defaultSearchLimit = 10
	maxSearchLimit     = 50
	maxEntityBytes     = 512
	maxRelationBytes   = 256
	maxDetailBytes     = 16 * 1024
	maxEpisodeBytes    = 64 * 1024
)

const (
	outboxStatePending = "pending"
	outboxStateTaken   = "taken" // the server has it, and has not worked through it
	outboxStateDead    = "dead"
	maxOutboxErrorLen  = 1024
)

// Options configures a SQLite-backed Temporal Knowledge Graph.
type Options struct {
	DB           memory.DBProvider
	EnableOutbox bool
	// OutboxKey returns the remote_repo_key each outbox row is bound to ("" when
	// it cannot be resolved; such rows are bound on the next trust check).
	OutboxKey func(ctx context.Context) string
	Now       func() time.Time
}

// Graph implements memory.Engine and memory.MirrorStore over state.db.
type Graph struct {
	dbProv       memory.DBProvider
	enableOutbox atomic.Bool
	outboxKey    func(ctx context.Context) string
	nowFn        func() time.Time
}

type outboxPayload struct {
	Message   string `json:"message,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	EdgeUUID  string `json:"edge_uuid,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// New constructs a Graph without opening SQLite eagerly.
func New(opts Options) *Graph {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	g := &Graph{
		dbProv:    opts.DB,
		outboxKey: opts.OutboxKey,
		nowFn:     nowFn,
	}
	g.enableOutbox.Store(opts.EnableOutbox)
	return g
}

// SetOutboxEnabled toggles transactional outbox queueing after a live config reload.
func (g *Graph) SetOutboxEnabled(enabled bool) {
	g.enableOutbox.Store(enabled)
}

// currentOutboxKey resolves the key before a write transaction starts, so file
// reads never happen while the SQLite write lock is held.
func (g *Graph) currentOutboxKey(ctx context.Context) string {
	if !g.enableOutbox.Load() || g.outboxKey == nil {
		return ""
	}
	return g.outboxKey(ctx)
}

// UpsertFact records a new temporal relation, optionally superseding an active
// local fact, and atomically appends an outbox episode when sync is enabled.
func (g *Graph) UpsertFact(ctx context.Context, in memory.FactInput) (memory.FactRecord, error) {
	subject, relation, object, detail, err := validateFactInput(in)
	if err != nil {
		return memory.FactRecord{}, err
	}
	db, err := g.db(ctx)
	if err != nil {
		return memory.FactRecord{}, err
	}

	now := g.nowFn().UTC()
	nowText := memory.FormatStoredTime(now)
	factID := memory.NewUUIDv7()
	key := g.currentOutboxKey(ctx)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return memory.FactRecord{}, fmt.Errorf("begin upsert fact tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if strings.TrimSpace(in.SupersedesID) == "" {
		// The same active local fact recorded again (a repeated session, a model restating
		// what it saved) returns the existing record instead of a duplicate row and a
		// duplicate server episode.
		var existingID, validFrom string
		err := tx.QueryRowContext(ctx, `
			SELECT id, valid_from FROM mem_relations
			WHERE origin = ? AND invalidated_at IS NULL
			  AND subject = ? AND relation = ? AND object = ? AND detail = ?
			  AND (? = '' OR remote_repo_key IN ('', ?))
			LIMIT 1;`,
			string(memory.OriginLocal), subject, relation, object, detail, key, key,
		).Scan(&existingID, &validFrom)
		switch {
		case err == nil:
			return memory.FactRecord{
				ID: existingID, Subject: subject, Relation: relation, Object: object,
				Detail: detail, Origin: memory.OriginLocal, ValidFrom: memory.ParseStoredTime(validFrom),
			}, nil
		case !errors.Is(err, sql.ErrNoRows):
			return memory.FactRecord{}, fmt.Errorf("look up existing fact: %w", err)
		}
	}

	supersededSummary := ""
	if oldID := strings.TrimSpace(in.SupersedesID); oldID != "" {
		old, sErr := g.supersedeFactTx(ctx, tx, key, oldID, factID, nowText)
		if sErr != nil {
			return memory.FactRecord{}, sErr
		}
		supersededSummary = " (supersedes prior fact: " + factSentence(old.Subject, old.Relation, old.Object) + ")"
	}

	subID, err := ensureEntityTx(ctx, tx, subject, nowText)
	if err != nil {
		return memory.FactRecord{}, err
	}
	objID, err := ensureEntityTx(ctx, tx, object, nowText)
	if err != nil {
		return memory.FactRecord{}, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mem_relations (
			id, subject_id, subject, relation, object_id, object, detail, origin, valid_from, created_at, remote_repo_key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		factID, subID, subject, relation, objID, object, detail, string(memory.OriginLocal), nowText, nowText, key,
	); err != nil {
		return memory.FactRecord{}, fmt.Errorf("insert mem_relations: %w", err)
	}

	if g.enableOutbox.Load() {
		msg := factEpisodePrefix + "] " + factText(subject, relation, object, detail) + supersededSummary
		if err := enqueueTx(ctx, tx, key, memory.OutboxOpAddEpisode, outboxPayload{Message: msg}, nowText); err != nil {
			return memory.FactRecord{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return memory.FactRecord{}, fmt.Errorf("commit upsert fact tx: %w", err)
	}

	return memory.FactRecord{
		ID:        factID,
		Subject:   subject,
		Relation:  relation,
		Object:    object,
		Detail:    detail,
		Origin:    memory.OriginLocal,
		ValidFrom: now,
	}, nil
}

// Invalidate marks a fact invalid as of now UTC. For a server fact the request
// is queued for POST /edges/{uuid}/invalidate as well (serverQueued), and the
// feed has the last word on it; without sync it returns memory.ErrReadOnlyFact.
func (g *Graph) Invalidate(ctx context.Context, factID string, reason string) (bool, error) {
	id := strings.TrimSpace(factID)
	if id == "" {
		return false, errors.New("fact id is required")
	}
	cleanReason := textutil.TruncateUTF8(strings.TrimSpace(reason), maxDetailBytes)

	db, err := g.db(ctx)
	if err != nil {
		return false, err
	}

	nowText := memory.FormatStoredTime(g.nowFn())
	key := g.currentOutboxKey(ctx)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin invalidate fact tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var subject, relation, object, origin string
	var invalidatedAt sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT subject, relation, object, origin, invalidated_at FROM mem_relations WHERE id = ?;`,
		id,
	).Scan(&subject, &relation, &object, &origin, &invalidatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, memory.ErrFactNotFound
	}
	if err != nil {
		return false, fmt.Errorf("lookup mem_relations %s: %w", id, err)
	}
	if invalidatedAt.Valid {
		return false, nil
	}
	onServer := memory.FactOrigin(origin) == memory.OriginServer
	if onServer && !g.enableOutbox.Load() {
		return false, memory.ErrReadOnlyFact
	}
	if err := g.endFactTx(ctx, tx, key, id, cleanReason, nowText); err != nil {
		return false, err
	}

	if !onServer && g.enableOutbox.Load() {
		msg := factEpisodePrefix + " invalidated] " + factSentence(subject, relation, object) + " is no longer valid"
		if cleanReason != "" {
			msg += ": " + cleanReason
		}
		if err := enqueueTx(ctx, tx, key, memory.OutboxOpAddEpisode, outboxPayload{Message: msg}, nowText); err != nil {
			return false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit invalidate fact tx: %w", err)
	}
	return onServer, nil
}

// RecordEpisode stores a session summary/note in mem_episodes and queues it in
// mem_sync_outbox when remote sync is enabled.
func (g *Graph) RecordEpisode(ctx context.Context, in memory.EpisodeInput) error {
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return errors.New("episode content is required")
	}
	if len(content) > maxEpisodeBytes {
		return fmt.Errorf("episode content exceeds %d KiB limit", maxEpisodeBytes>>10)
	}

	db, err := g.db(ctx)
	if err != nil {
		return err
	}

	nowText := memory.FormatStoredTime(g.nowFn())
	epID := memory.NewUUIDv7()
	sessID := strings.TrimSpace(in.SessionID)
	key := g.currentOutboxKey(ctx)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin record episode tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO mem_episodes (id, session_id, content, created_at) VALUES (?, ?, ?, ?);`,
		epID, sessID, content, nowText,
	); err != nil {
		return fmt.Errorf("insert mem_episodes: %w", err)
	}
	if g.enableOutbox.Load() {
		if err := enqueueTx(ctx, tx, key, memory.OutboxOpAddEpisode, outboxPayload{Message: content, SessionID: sessID}, nowText); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit record episode tx: %w", err)
	}
	return nil
}

// Search queries active temporal facts (invalidated_at IS NULL) combining FTS5
// BM25 ranking with 1-hop and 2-hop entity-relation SQL joins.
func (g *Graph) Search(ctx context.Context, query string, limit int) ([]memory.FactRecord, error) {
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	limit = min(limit, maxSearchLimit)

	db, err := g.db(ctx)
	if err != nil {
		return nil, err
	}

	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return queryRecentActiveFacts(ctx, db, limit)
	}

	tokens := extractMemoryTokens(trimmed)
	ftsQuery := buildMemoryFTS5Query(tokens)

	seen := make(map[string]bool, limit*2)
	out := make([]memory.FactRecord, 0, limit)

	appendUnique := func(recs []rowWithEndpoints) {
		for _, item := range recs {
			if len(out) >= limit {
				return
			}
			if seen[item.fact.ID] {
				continue
			}
			seen[item.fact.ID] = true
			out = append(out, item.fact)
		}
	}

	if ftsQuery != "" {
		direct, qErr := queryFTSActiveFacts(ctx, db, ftsQuery, limit*2)
		if qErr != nil {
			return nil, qErr
		}
		appendUnique(direct)
	}
	if unspaced := memory.UnspacedTokens(tokens); len(unspaced) > 0 {
		inside, qErr := queryFactsContaining(ctx, db, unspaced, limit*2)
		if qErr != nil {
			return nil, qErr
		}
		appendUnique(inside)
	}

	// Graph expansion starts only from entities whose name matched the query,
	// so "2-hop" really means two relations away from what was asked about.
	seeds, err := findMatchingEntityIDs(ctx, db, tokens, 16)
	if err != nil {
		return nil, err
	}
	if len(seeds) == 0 || len(out) >= limit {
		return out, nil
	}

	// 1-hop active relations incident to any seed entity.
	oneHop, err := queryOneHopFacts(ctx, db, seeds, limit*2)
	if err != nil {
		return nil, err
	}
	appendUnique(oneHop)
	if len(out) >= limit {
		return out, nil
	}

	// 2-hop SQL JOIN across intermediate entities connecting active relations.
	twoHop, err := queryTwoHopFacts(ctx, db, seeds, limit*2)
	if err != nil {
		return nil, err
	}
	appendUnique(twoHop)
	return out, nil
}

// PendingOutbox returns up to limit pending operations queued for
// remoteRepoKey in strict FIFO seq order. A row whose payload cannot be decoded
// (or is empty) moves to dead-letter instead of being pushed as an empty episode.
func (g *Graph) PendingOutbox(ctx context.Context, remoteRepoKey string, limit int) ([]memory.OutboxEntry, error) {
	if limit <= 0 {
		limit = 64
	}
	db, err := g.db(ctx)
	if err != nil {
		return nil, err
	}
	for {
		out, broken, err := scanPendingOutbox(ctx, db, remoteRepoKey, limit)
		if err != nil {
			return nil, err
		}
		for seq, reason := range broken {
			if err := g.DeadLetterOutbox(ctx, seq, reason); err != nil {
				return nil, err
			}
		}
		// A page made only of broken rows says nothing about the rows after it.
		if len(out) > 0 || len(broken) == 0 {
			return out, nil
		}
	}
}

func scanPendingOutbox(ctx context.Context, db *sql.DB, remoteRepoKey string, limit int) ([]memory.OutboxEntry, map[int64]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT seq, job_id, op, payload_json, created_at FROM mem_sync_outbox
		WHERE state = ? AND remote_repo_key = ?
		ORDER BY seq ASC LIMIT ?;`,
		outboxStatePending, remoteRepoKey, limit,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("query mem_sync_outbox: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []memory.OutboxEntry
	broken := make(map[int64]string)
	for rows.Next() {
		item := memory.OutboxEntry{RemoteRepoKey: remoteRepoKey}
		var payloadRaw, createdRaw string
		if err := rows.Scan(&item.Seq, &item.JobID, &item.Op, &payloadRaw, &createdRaw); err != nil {
			return nil, nil, fmt.Errorf("scan mem_sync_outbox: %w", err)
		}
		var pl outboxPayload
		if err := json.Unmarshal([]byte(payloadRaw), &pl); err != nil {
			broken[item.Seq] = "undecodable payload: " + err.Error()
			continue
		}
		item.Message = pl.Message
		item.SessionID = pl.SessionID
		item.EdgeUUID = pl.EdgeUUID
		item.Reason = pl.Reason
		item.CreatedAt = memory.ParseStoredTime(createdRaw)
		if reason := invalidOutboxEntry(item); reason != "" {
			broken[item.Seq] = reason
			continue
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate mem_sync_outbox: %w", err)
	}
	return out, broken, nil
}

func invalidOutboxEntry(item memory.OutboxEntry) string {
	switch item.Op {
	case memory.OutboxOpAddEpisode:
		if strings.TrimSpace(item.Message) == "" {
			return "empty episode message"
		}
	case memory.OutboxOpInvalidateEdge:
		if strings.TrimSpace(item.EdgeUUID) == "" {
			return "missing edge uuid"
		}
	default:
		return "unknown outbox op " + strconv.Quote(item.Op)
	}
	return ""
}

// AckOutbox removes a successfully pushed outbox entry by its FIFO seq.
func (g *Graph) AckOutbox(ctx context.Context, seq int64) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM mem_sync_outbox WHERE seq = ?;`, seq); err != nil {
		return fmt.Errorf("ack mem_sync_outbox seq %d: %w", seq, err)
	}
	return nil
}

// DeadLetterOutbox parks an outbox row the server rejected for good, keeping
// the error for /doctor; the row is never pushed again.
func (g *Graph) DeadLetterOutbox(ctx context.Context, seq int64, reason string) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE mem_sync_outbox SET state = ?, last_error = ? WHERE seq = ?;`,
		outboxStateDead, textutil.TruncateUTF8(reason, maxOutboxErrorLen), seq,
	); err != nil {
		return fmt.Errorf("dead-letter mem_sync_outbox seq %d: %w", seq, err)
	}
	return nil
}

// ClaimUnkeyedOutbox binds pending rows and local facts without a remote_repo_key.
func (g *Graph) ClaimUnkeyedOutbox(ctx context.Context, remoteRepoKey string) error {
	if strings.TrimSpace(remoteRepoKey) == "" {
		return nil
	}
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE mem_sync_outbox SET remote_repo_key = ? WHERE remote_repo_key = '' AND state = ?;`,
		remoteRepoKey, outboxStatePending,
	); err != nil {
		return fmt.Errorf("bind unkeyed mem_sync_outbox rows: %w", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE mem_relations SET remote_repo_key = ? WHERE remote_repo_key = '' AND origin = ?;`,
		remoteRepoKey, string(memory.OriginLocal),
	); err != nil {
		return fmt.Errorf("bind unkeyed facts: %w", err)
	}
	return nil
}

// CountOutboxForOtherKeys counts what waits for another remote_repo_key: facts, and
// pending rows but for the sentences about facts.
func (g *Graph) CountOutboxForOtherKeys(ctx context.Context, remoteRepoKey string) (int, error) {
	db, err := g.db(ctx)
	if err != nil {
		return 0, err
	}
	var n int
	if err := db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM mem_relations WHERE `+unsentFact+` AND remote_repo_key NOT IN ('', ?))
		     + (SELECT COUNT(*) FROM mem_sync_outbox WHERE state = ? AND remote_repo_key NOT IN ('', ?)
		          AND NOT (`+aboutFact+`));`,
		factChanged, factMaybe, factUnsent, remoteRepoKey, outboxStatePending, remoteRepoKey, memory.OutboxOpAddEpisode, factEpisodePrefix+"%",
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("count mem_sync_outbox for other keys: %w", err)
	}
	return n, nil
}

// DropOutboxForOtherKeys forgets what waits for another remote_repo_key. The facts
// stay on this machine, as ones that the server need not hear of.
func (g *Graph) DropOutboxForOtherKeys(ctx context.Context, remoteRepoKey string) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx,
		`DELETE FROM mem_sync_outbox WHERE state = ? AND remote_repo_key NOT IN ('', ?);`,
		outboxStatePending, remoteRepoKey,
	); err != nil {
		return fmt.Errorf("drop mem_sync_outbox for other keys: %w", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE mem_relations SET sync_state = ? WHERE `+unsentFact+` AND remote_repo_key NOT IN ('', ?);`,
		factSent, factChanged, factMaybe, factUnsent, remoteRepoKey,
	); err != nil {
		return fmt.Errorf("keep the facts of other keys here: %w", err)
	}
	return nil
}

// LoadCursor reads the stored snapshot/feed position for remoteRepoKey.
func (g *Graph) LoadCursor(ctx context.Context, remoteRepoKey string) (memory.SyncCursor, bool, error) {
	db, err := g.db(ctx)
	if err != nil {
		return memory.SyncCursor{}, false, err
	}
	var cur memory.SyncCursor
	var doneInt int
	err = db.QueryRowContext(ctx, `
		SELECT remote_repo_key, project_id, server_url, instance, snapshot_done, snapshot_cursor, after_seq
		FROM mem_sync_cursor WHERE remote_repo_key = ?;`,
		remoteRepoKey,
	).Scan(&cur.RemoteRepoKey, &cur.ProjectID, &cur.ServerURL, &cur.Instance, &doneInt, &cur.SnapshotCursor, &cur.AfterSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return memory.SyncCursor{}, false, nil
	}
	if err != nil {
		return memory.SyncCursor{}, false, fmt.Errorf("load mem_sync_cursor: %w", err)
	}
	cur.SnapshotDone = doneInt != 0
	return cur, true, nil
}

// ApplySnapshotPage writes one page of server snapshot facts (origin='server')
// and advances mem_sync_cursor inside a single transaction.
func (g *Graph) ApplySnapshotPage(ctx context.Context, cursor memory.SyncCursor, facts []memory.ServerFact) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	nowText := memory.FormatStoredTime(g.nowFn())

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin apply snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, sf := range facts {
		if err := upsertServerFactTx(ctx, tx, sf, nowText); err != nil {
			return err
		}
	}
	if err := saveCursorTx(ctx, tx, cursor, nowText); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit apply snapshot tx: %w", err)
	}
	return nil
}

// ApplyFeedBatch applies an ordered batch of server feed changes (upsert, delete,
// reset) and advances mem_sync_cursor. It deletes origin='server' rows only: a
// local fact that ended or was deleted on the server is no longer true here.
func (g *Graph) ApplyFeedBatch(ctx context.Context, cursor memory.SyncCursor, changes []memory.FeedChange) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	nowText := memory.FormatStoredTime(g.nowFn())

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin apply feed tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, ch := range changes {
		switch ch.Op {
		case "reset":
			if _, err := tx.ExecContext(ctx, `DELETE FROM mem_relations WHERE origin = ?;`, string(memory.OriginServer)); err != nil {
				return fmt.Errorf("reset server facts: %w", err)
			}
			if err := endClearedFactsTx(ctx, tx, cursor.RemoteRepoKey, nowText); err != nil {
				return err
			}
		case "delete":
			if strings.TrimSpace(ch.UUID) != "" {
				id := strings.TrimSpace(ch.UUID)
				if _, err := tx.ExecContext(ctx,
					`DELETE FROM mem_relations WHERE id = ? AND origin = ?;`,
					id, string(memory.OriginServer),
				); err != nil {
					return fmt.Errorf("delete server fact %s: %w", ch.UUID, err)
				}
				if err := endLocalFactTx(ctx, tx, id, "deleted on the server", nowText); err != nil {
					return err
				}
			}
		case "upsert":
			if ch.Fact != nil {
				if err := upsertServerFactTx(ctx, tx, *ch.Fact, nowText); err != nil {
					return err
				}
			}
		}
	}

	if err := saveCursorTx(ctx, tx, cursor, nowText); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit apply feed tx: %w", err)
	}
	return nil
}

// PurgeServerFacts removes all mirrored origin='server' rows and sync cursors
// (used when a workspace switches to a newly confirmed remote_repo_key or to
// another server), and has the local facts sent again.
func (g *Graph) PurgeServerFacts(ctx context.Context) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin purge server facts tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM mem_relations WHERE origin = ?;`, string(memory.OriginServer)); err != nil {
		return fmt.Errorf("purge server relations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mem_sync_cursor;`); err != nil {
		return fmt.Errorf("purge mem_sync_cursor: %w", err)
	}
	// A server restored from a backup may still have as current what ended since then.
	if _, err := tx.ExecContext(ctx, `
		UPDATE mem_relations SET sync_state = CASE WHEN invalidated_at IS NULL THEN ? ELSE ? END
		WHERE sync_state = ?;`, factUnsent, factChanged, factSent,
	); err != nil {
		return fmt.Errorf("mark the local facts unsent: %w", err)
	}
	return tx.Commit()
}

// AdoptServerFacts makes the current facts that the server has facts of this machine
// that are not sent yet, so that they go to the project newKey: the repository has a
// new name. The project with the old name keeps its own, so these get other ids.
// They follow from the old ones, and a second machine that does the same adds
// nothing. Writes that wait for the old name go along, but for ends of facts it has.
// What waits for a third project stays there.
func (g *Graph) AdoptServerFacts(ctx context.Context, oldKey, newKey string) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin adopt server facts tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ids, err := sharedFactIDs(ctx, tx, oldKey)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE mem_relations SET id = ?, origin = ?, sync_state = ?, remote_repo_key = ? WHERE id = ?;`,
			memory.DerivedUUID(newKey+"\n"+id), string(memory.OriginLocal), factUnsent, newKey, id,
		); err != nil {
			return fmt.Errorf("adopt server fact %s: %w", id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mem_sync_outbox WHERE op = ? AND remote_repo_key = ?;`, string(memory.OutboxOpInvalidateEdge), oldKey); err != nil {
		return fmt.Errorf("drop ends of facts under the old name: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mem_sync_outbox SET remote_repo_key = ? WHERE remote_repo_key IN ('', ?);`, newKey, oldKey); err != nil {
		return fmt.Errorf("take the outbox along: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mem_relations SET remote_repo_key = ? WHERE origin = ? AND remote_repo_key IN ('', ?);`, newKey, string(memory.OriginLocal), oldKey); err != nil {
		return fmt.Errorf("take the local facts along: %w", err)
	}
	return tx.Commit()
}

// sharedFactIDs returns the current facts that the server has in the project of key,
// wherever they came from.
func sharedFactIDs(ctx context.Context, tx *sql.Tx, key string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id FROM mem_relations WHERE invalidated_at IS NULL
			AND (origin = ? OR sync_state = ? AND remote_repo_key IN ('', ?));`,
		string(memory.OriginServer), factSent, key,
	)
	if err != nil {
		return nil, fmt.Errorf("query shared facts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan shared fact: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Stats returns fact, entity and outbox counts plus the last mirror pull time,
// read in one snapshot without touching the network.
func (g *Graph) Stats(ctx context.Context) (memory.GraphStats, error) {
	db, err := g.db(ctx)
	if err != nil {
		return memory.GraphStats{}, err
	}
	key := g.currentOutboxKey(ctx)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return memory.GraphStats{}, fmt.Errorf("begin memory stats tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	sc, err := scanFacts(ctx, tx, memory.GraphQuery{IncludeInvalidated: true})
	if err != nil {
		return memory.GraphStats{}, err
	}
	st := memory.GraphStats{
		TotalFacts:       sc.total,
		ActiveFacts:      sc.active,
		ServerFacts:      sc.activeServer,
		LocalFacts:       sc.active - sc.activeServer,
		InvalidatedFacts: sc.total - sc.active,
		Entities:         len(sc.nodes),
	}
	var lastPull sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT
			(SELECT COALESCE(SUM(state = ?), 0) FROM mem_sync_outbox),
			(SELECT COALESCE(SUM(state = ?), 0) FROM mem_sync_outbox),
			(SELECT COALESCE(SUM(state = ?), 0) FROM mem_sync_outbox),
			(SELECT COUNT(*) FROM mem_sync_outbox WHERE state != ? AND last_error != ''),
			COALESCE((SELECT last_error FROM mem_sync_outbox WHERE state != ? AND last_error != '' ORDER BY seq DESC LIMIT 1), ''),
			(SELECT MAX(updated_at) FROM mem_sync_cursor),
			(SELECT COUNT(*) FROM mem_relations WHERE origin = 'local' AND invalidated_at IS NULL AND sync_state != ?
				AND (? = '' OR remote_repo_key IN ('', ?)));`,
		outboxStatePending, outboxStateDead, outboxStateTaken, outboxStateDead, outboxStateDead, factSent, key, key,
	).Scan(&st.OutboxPending, &st.DeadLetter, &st.OutboxTaken, &st.OutboxFailed, &st.OutboxError, &lastPull, &st.LocalOnly); err != nil {
		return memory.GraphStats{}, fmt.Errorf("read memory sync stats: %w", err)
	}
	st.LastPull = memory.ParseStoredTime(lastPull.String)
	return st, tx.Commit()
}

func (g *Graph) db(ctx context.Context) (*sql.DB, error) {
	if g == nil || g.dbProv == nil {
		return nil, errors.New("sqlitegraph: database provider is not configured")
	}
	return g.dbProv.DB(ctx)
}

func validateFactInput(in memory.FactInput) (subject, relation, object, detail string, err error) {
	subject = singleLineClean(in.Subject)
	relation = singleLineClean(in.Relation)
	object = singleLineClean(in.Object)
	detail = strings.TrimSpace(strings.Map(stripControlExceptNewlineTab, in.Detail))
	switch {
	case subject == "":
		return "", "", "", "", errors.New("fact subject is required")
	case relation == "":
		return "", "", "", "", errors.New("fact relation is required")
	case object == "":
		return "", "", "", "", errors.New("fact object is required")
	case len(subject) > maxEntityBytes || len(object) > maxEntityBytes:
		return "", "", "", "", fmt.Errorf("fact subject/object exceeds %d bytes", maxEntityBytes)
	case len(relation) > maxRelationBytes:
		return "", "", "", "", fmt.Errorf("fact relation exceeds %d bytes", maxRelationBytes)
	case len(detail) > maxDetailBytes:
		return "", "", "", "", fmt.Errorf("fact detail exceeds %d KiB", maxDetailBytes>>10)
	}
	return subject, relation, object, detail, nil
}

func singleLineClean(s string) string {
	mapped := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(mapped), " ")
}

func stripControlExceptNewlineTab(r rune) rune {
	if r == '\n' || r == '\t' {
		return r
	}
	if unicode.IsControl(r) {
		return -1
	}
	return r
}

// supersedeFactTx ends oldID in favour of newID. The end of a server fact is
// queued for the server under key.
func (g *Graph) supersedeFactTx(ctx context.Context, tx *sql.Tx, key, oldID, newID, nowText string) (memory.FactRecord, error) {
	var old memory.FactRecord
	err := tx.QueryRowContext(ctx,
		`SELECT subject, relation, object, origin FROM mem_relations WHERE id = ?;`,
		oldID,
	).Scan(&old.Subject, &old.Relation, &old.Object, &old.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return old, memory.ErrFactNotFound
	}
	if err != nil {
		return old, fmt.Errorf("lookup superseded fact %s: %w", oldID, err)
	}
	if old.Origin == memory.OriginServer && !g.enableOutbox.Load() {
		return old, memory.ErrReadOnlyFact
	}
	if active, err := isActiveFactTx(ctx, tx, oldID); err != nil {
		return old, err
	} else if !active {
		return old, inactiveFactError(ctx, tx, oldID)
	}
	return old, g.endFactTx(ctx, tx, key, oldID, supersededByPrefix+newID, nowText)
}

// endFactTx ends a current fact, and every other one that says the same: two machines
// may have learned it, each under an id of its own. The server is told of those that
// it has.
func (g *Graph) endFactTx(ctx context.Context, tx *sql.Tx, key, id, reason, nowText string) error {
	same, err := sameFactsTx(ctx, tx, key, id)
	if err != nil {
		return err
	}
	for _, f := range same {
		if f.Origin == memory.OriginServer && !g.enableOutbox.Load() {
			continue
		}
		if err := retireFactTx(ctx, tx, f.ID, reason, nowText); err != nil {
			return err
		}
		if f.Origin != memory.OriginServer {
			continue
		}
		if err := enqueueTx(ctx, tx, key, memory.OutboxOpInvalidateEdge, outboxPayload{EdgeUUID: f.ID, Reason: reason}, nowText); err != nil {
			return err
		}
	}
	return nil
}

const supersededByPrefix = "superseded by "

// clockSkew is how far the clock of another machine may be ahead of this one: what
// was forgotten there a moment ago then ends here in the future.
const clockSkew = 15 * time.Minute

// inactiveFactError explains why oldID cannot be superseded, naming the fact
// that replaced it so the caller can supersede that one instead.
func inactiveFactError(ctx context.Context, tx *sql.Tx, oldID string) error {
	var reason string
	if err := tx.QueryRowContext(ctx,
		`SELECT invalidation_reason FROM mem_relations WHERE id = ?;`, oldID,
	).Scan(&reason); err != nil {
		return fmt.Errorf("%w: %s", memory.ErrFactInactive, oldID)
	}
	if newer, ok := strings.CutPrefix(reason, supersededByPrefix); ok {
		var sub, rel, obj string
		if err := tx.QueryRowContext(ctx,
			`SELECT subject, relation, object FROM mem_relations WHERE id = ?;`, newer,
		).Scan(&sub, &rel, &obj); err == nil {
			return fmt.Errorf("%w: fact %s was already superseded by %s (%s %s %s); supersede that fact instead",
				memory.ErrFactInactive, oldID, newer, sub, rel, obj)
		}
		return fmt.Errorf("%w: fact %s was already superseded by %s", memory.ErrFactInactive, oldID, newer)
	}
	if reason == "" {
		return fmt.Errorf("%w: fact %s was already invalidated", memory.ErrFactInactive, oldID)
	}
	return fmt.Errorf("%w: fact %s was already invalidated (%s)", memory.ErrFactInactive, oldID, reason)
}

func ensureEntityTx(ctx context.Context, tx *sql.Tx, name, nowText string) (int64, error) {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mem_entities (name, created_at, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET updated_at = excluded.updated_at;`,
		name, nowText, nowText,
	); err != nil {
		return 0, fmt.Errorf("upsert entity %q: %w", name, err)
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM mem_entities WHERE name = ?;`, name).Scan(&id); err != nil {
		return 0, fmt.Errorf("select entity %q: %w", name, err)
	}
	return id, nil
}

// enqueueTx appends one outbox operation bound to key. Every text field is
// scrubbed of credentials first: the outbox only ever holds what may leave the
// machine.
func enqueueTx(ctx context.Context, tx *sql.Tx, key, op string, pl outboxPayload, nowText string) error {
	pl.Message = memory.ScrubSecrets(pl.Message)
	pl.Reason = memory.ScrubSecrets(pl.Reason)
	payload, err := json.Marshal(pl)
	if err != nil {
		return fmt.Errorf("marshal outbox payload: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO mem_sync_outbox (job_id, op, payload_json, created_at, remote_repo_key) VALUES (?, ?, ?, ?, ?);`,
		memory.NewUUIDv7(), op, string(payload), nowText, key,
	); err != nil {
		return fmt.Errorf("enqueue mem_sync_outbox: %w", err)
	}
	return nil
}

func upsertServerFactTx(ctx context.Context, tx *sql.Tx, sf memory.ServerFact, nowText string) error {
	id := strings.TrimSpace(sf.UUID)
	src := strings.TrimSpace(sf.Source)
	rel := strings.TrimSpace(sf.Relation)
	tgt := strings.TrimSpace(sf.Target)
	if id == "" || src == "" || tgt == "" {
		return nil
	}
	if rel == "" {
		rel = "RELATES_TO"
	}
	if end := sf.InvalidAt; end != nil && end.After(memory.ParseStoredTime(nowText).Add(clockSkew)) {
		// It is still true, and nobody tells when the day comes: the reader judges.
		sf.Fact, sf.InvalidAt = sf.Fact+" (until "+end.UTC().Format(time.DateOnly)+")", nil
	}

	// Never allow a remote mirror row to overwrite a locally authored fact ID.
	// That it is over is news from another machine or from the dashboard.
	var existingOrigin string
	err := tx.QueryRowContext(ctx, `SELECT origin FROM mem_relations WHERE id = ?;`, id).Scan(&existingOrigin)
	if err == nil && memory.FactOrigin(existingOrigin) == memory.OriginLocal {
		if sf.InvalidAt == nil || sf.InvalidAt.IsZero() {
			return restoreClearedFactTx(ctx, tx, id)
		}
		return endLocalFactTx(ctx, tx, id, "no longer true on the server", memory.FormatStoredTime(*sf.InvalidAt))
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check existing relation %s: %w", id, err)
	}

	if errors.Is(err, sql.ErrNoRows) && sf.InvalidAt == nil {
		if err := dropUnsentTwinTx(ctx, tx, src, rel, tgt, sf.Fact); err != nil {
			return err
		}
	}

	// Server facts are untrusted LLM output: every field is stored as one line.
	src = textutil.TruncateUTF8(singleLineClean(src), maxEntityBytes)
	tgt = textutil.TruncateUTF8(singleLineClean(tgt), maxEntityBytes)
	rel = textutil.TruncateUTF8(singleLineClean(rel), maxRelationBytes)
	detail := textutil.TruncateUTF8(singleLineClean(sf.Fact), maxDetailBytes)
	if src == "" || tgt == "" {
		return nil
	}
	if rel == "" {
		rel = "RELATES_TO"
	}

	subID, err := ensureEntityTx(ctx, tx, src, nowText)
	if err != nil {
		return err
	}
	objID, err := ensureEntityTx(ctx, tx, tgt, nowText)
	if err != nil {
		return err
	}

	validFrom := nowText
	if !sf.ValidAt.IsZero() {
		validFrom = memory.FormatStoredTime(sf.ValidAt)
	}
	var invalidCol any
	if sf.InvalidAt != nil && !sf.InvalidAt.IsZero() {
		invalidCol = memory.FormatStoredTime(*sf.InvalidAt)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mem_relations (
			id, subject_id, subject, relation, object_id, object, detail, origin,
			valid_from, invalidated_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			subject_id     = excluded.subject_id,
			subject        = excluded.subject,
			relation       = excluded.relation,
			object_id      = excluded.object_id,
			object         = excluded.object,
			detail         = excluded.detail,
			valid_from     = excluded.valid_from,
			invalidated_at = excluded.invalidated_at
		WHERE mem_relations.origin = 'server';`,
		id, subID, src, rel, objID, tgt, detail, string(memory.OriginServer),
		validFrom, invalidCol, nowText,
	); err != nil {
		return fmt.Errorf("upsert server fact %s: %w", id, err)
	}
	return nil
}

func saveCursorTx(ctx context.Context, tx *sql.Tx, cur memory.SyncCursor, nowText string) error {
	doneInt := 0
	if cur.SnapshotDone {
		doneInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO mem_sync_cursor (remote_repo_key, project_id, server_url, instance, snapshot_done, snapshot_cursor, after_seq, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(remote_repo_key) DO UPDATE SET
			project_id      = excluded.project_id,
			server_url      = excluded.server_url,
			instance        = excluded.instance,
			snapshot_done   = excluded.snapshot_done,
			snapshot_cursor = excluded.snapshot_cursor,
			after_seq       = excluded.after_seq,
			updated_at      = excluded.updated_at;`,
		cur.RemoteRepoKey, cur.ProjectID, cur.ServerURL, cur.Instance, doneInt, cur.SnapshotCursor, cur.AfterSeq, nowText,
	); err != nil {
		return fmt.Errorf("save mem_sync_cursor: %w", err)
	}
	return nil
}

type rowWithEndpoints struct {
	fact      memory.FactRecord
	subjectID int64
	objectID  int64
}

func queryRecentActiveFacts(ctx context.Context, db *sql.DB, limit int) ([]memory.FactRecord, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, subject_id, subject, relation, object_id, object, detail, origin, valid_from
		FROM mem_relations
		WHERE invalidated_at IS NULL
		ORDER BY valid_from DESC, rowid_pk DESC
		LIMIT ?;`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query recent facts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items, err := scanFactRows(rows)
	if err != nil {
		return nil, err
	}
	out := make([]memory.FactRecord, len(items))
	for i, it := range items {
		out[i] = it.fact
	}
	return out, nil
}

// FactsNaming implements memory.FactNamer.
func (g *Graph) FactsNaming(ctx context.Context, name string, limit int) ([]memory.FactRecord, error) {
	db, err := g.db(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := queryFTSActiveFacts(ctx, db, buildMemoryFTS5Query([]string{name}), limit)
	facts := make([]memory.FactRecord, len(rows))
	for i, row := range rows {
		facts[i] = row.fact
	}
	return facts, err
}

func queryFTSActiveFacts(ctx context.Context, db *sql.DB, ftsQuery string, limit int) ([]rowWithEndpoints, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT r.id, r.subject_id, r.subject, r.relation, r.object_id, r.object, r.detail, r.origin, r.valid_from
		FROM mem_relations_fts
		JOIN mem_relations r ON r.rowid_pk = mem_relations_fts.rowid
		WHERE mem_relations_fts MATCH ? AND r.invalidated_at IS NULL
		ORDER BY bm25(mem_relations_fts, 2.5, 1.5, 2.5, 1.0) ASC, r.rowid_pk DESC
		LIMIT ?;`,
		ftsQuery, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query mem_relations_fts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanFactRows(rows)
}

// factContains is a condition on mem_relations with its arguments: the text of
// the fact contains one of tokens.
// ponytail: it reads every fact; use a trigram index if graphs grow past
// 100,000 facts.
func factContains(tokens []string) (string, []any) {
	conds := []string{"0"}
	var args []any
	for _, tok := range tokens {
		conds = append(conds, `subject || ' ' || relation || ' ' || object || ' ' || detail LIKE ? ESCAPE '\'`)
		args = append(args, "%"+memory.EscapeLike(tok)+"%")
	}
	return "(" + strings.Join(conds, " OR ") + ")", args
}

func queryFactsContaining(ctx context.Context, db *sql.DB, tokens []string, limit int) ([]rowWithEndpoints, error) {
	cond, args := factContains(tokens)
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT id, subject_id, subject, relation, object_id, object, detail, origin, valid_from
		FROM mem_relations
		WHERE invalidated_at IS NULL AND %s
		ORDER BY valid_from DESC, rowid_pk DESC
		LIMIT ?;`, cond), append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("query facts containing text: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanFactRows(rows)
}

func findMatchingEntityIDs(ctx context.Context, db *sql.DB, tokens []string, limit int) ([]int64, error) {
	if len(tokens) == 0 {
		return nil, nil
	}
	capped := tokens[:min(len(tokens), maxQueryTokens)]
	conds := make([]string, 0, len(capped))
	args := make([]any, 0, len(capped)+1)
	for _, tok := range capped {
		conds = append(conds, `name LIKE ? ESCAPE '\'`)
		args = append(args, "%"+memory.EscapeLike(tok)+"%")
	}
	args = append(args, limit)

	querySQL := fmt.Sprintf(
		`SELECT id FROM mem_entities WHERE %s ORDER BY LENGTH(name) ASC LIMIT ?;`,
		strings.Join(conds, " OR "),
	)
	rows, err := db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("find matching entities: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

func queryOneHopFacts(ctx context.Context, db *sql.DB, seeds []int64, limit int) ([]rowWithEndpoints, error) {
	ph := makePlaceholders(len(seeds))
	args := make([]any, 0, len(seeds)*2+1)
	for _, id := range seeds {
		args = append(args, id)
	}
	for _, id := range seeds {
		args = append(args, id)
	}
	args = append(args, limit)

	querySQL := fmt.Sprintf(`
		SELECT id, subject_id, subject, relation, object_id, object, detail, origin, valid_from
		FROM mem_relations
		WHERE invalidated_at IS NULL
		  AND (subject_id IN (%s) OR object_id IN (%s))
		ORDER BY valid_from DESC, rowid_pk DESC
		LIMIT ?;`,
		ph, ph,
	)
	rows, err := db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("query 1-hop facts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanFactRows(rows)
}

// queryTwoHopFacts returns active relations incident to a neighbor of a seed:
// seed -r1- neighbor -r2- other. Relations incident to a seed itself are the
// 1-hop results and are deduplicated by the caller.
func queryTwoHopFacts(ctx context.Context, db *sql.DB, seeds []int64, limit int) ([]rowWithEndpoints, error) {
	ph := makePlaceholders(len(seeds))
	args := make([]any, 0, len(seeds)*2+1)
	for range 2 {
		for _, id := range seeds {
			args = append(args, id)
		}
	}
	args = append(args, limit)

	querySQL := fmt.Sprintf(`
		WITH neighbors(id) AS (
			SELECT object_id FROM mem_relations WHERE invalidated_at IS NULL AND subject_id IN (%s)
			UNION
			SELECT subject_id FROM mem_relations WHERE invalidated_at IS NULL AND object_id IN (%s)
		)
		SELECT id, subject_id, subject, relation, object_id, object, detail, origin, valid_from
		FROM mem_relations
		WHERE invalidated_at IS NULL
		  AND (subject_id IN (SELECT id FROM neighbors) OR object_id IN (SELECT id FROM neighbors))
		ORDER BY valid_from DESC, rowid_pk DESC
		LIMIT ?;`,
		ph, ph,
	)
	rows, err := db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("query 2-hop facts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanFactRows(rows)
}

func scanFactRows(rows *sql.Rows) ([]rowWithEndpoints, error) {
	var out []rowWithEndpoints
	for rows.Next() {
		var r rowWithEndpoints
		var originRaw, validRaw string
		if err := rows.Scan(
			&r.fact.ID,
			&r.subjectID,
			&r.fact.Subject,
			&r.fact.Relation,
			&r.objectID,
			&r.fact.Object,
			&r.fact.Detail,
			&originRaw,
			&validRaw,
		); err != nil {
			return nil, fmt.Errorf("scan mem_relations: %w", err)
		}
		r.fact.Origin = memory.FactOrigin(originRaw)
		r.fact.ValidFrom = memory.ParseStoredTime(validRaw)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mem_relations: %w", err)
	}
	return out, nil
}

var reservedFTSKeywords = map[string]bool{
	"AND":  true,
	"OR":   true,
	"NOT":  true,
	"NEAR": true,
}

// maxQueryTokens bounds the FTS terms of one search; the automatic recall
// sends a message's content words, whose later ones (often the constraints)
// must still count.
const maxQueryTokens = 32

func extractMemoryTokens(raw string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()

	seen := make(map[string]bool)
	var out []string
	add := func(tok string) {
		tok = strings.Trim(tok, "_-.")
		if len(tok) < 2 || reservedFTSKeywords[strings.ToUpper(tok)] {
			return
		}
		lower := strings.ToLower(tok)
		if seen[lower] {
			return
		}
		seen[lower] = true
		out = append(out, tok)
	}
	for _, w := range words {
		add(w)
		for _, sub := range splitCamelAndSnake(w) {
			add(sub)
		}
		if len(out) >= maxQueryTokens {
			break
		}
	}
	return out
}

func splitCamelAndSnake(s string) []string {
	var parts []string
	for piece := range strings.FieldsFuncSeq(s, func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		if piece == "" {
			continue
		}
		runes := []rune(piece)
		start := 0
		for i := 1; i < len(runes); i++ {
			if (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])) && unicode.IsUpper(runes[i]) {
				parts = append(parts, string(runes[start:i]))
				start = i
			}
		}
		if start > 0 && start < len(runes) {
			parts = append(parts, string(runes[start:]))
		} else if piece != s {
			parts = append(parts, piece)
		}
	}
	return parts
}

func buildMemoryFTS5Query(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	terms := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		clean := strings.ReplaceAll(tok, `"`, "")
		if clean != "" {
			terms = append(terms, `"`+clean+`"*`)
			// The index takes the marks off letters, but the Vietnamese đ is one letter,
			// and a word has it only at its start.
			if r, n := utf8.DecodeRuneInString(clean); strings.ContainsRune("dDđĐ", r) {
				twin := "đ"
				if n > 1 {
					twin = "d"
				}
				terms = append(terms, `"`+twin+clean[n:]+`"*`)
			}
		}
	}
	return strings.Join(terms, " OR ")
}

func makePlaceholders(n int) string {
	if n <= 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// factSentence is a fact as one sentence bound for kode server.
func factSentence(subject, relation, object string) string {
	return subject + " " + relation + " " + memory.ScrubFactObject(subject, relation, object)
}

// factText is a fact as a sentence with its detail.
func factText(subject, relation, object, detail string) string {
	msg := factSentence(subject, relation, object)
	if detail != "" {
		msg += ": " + detail
	}
	return msg
}
