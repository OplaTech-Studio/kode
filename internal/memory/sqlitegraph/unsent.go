package sqlitegraph

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// What the server has of a local fact (mem_relations.sync_state).
const (
	factUnsent  = 0
	factSent    = 1
	factChanged = 2 // it ended after it was sent
)

// factEpisodePrefix starts the sentence that is queued for a fact, and the one
// for its end.
const factEpisodePrefix = "[kode fact"

// aboutFact is the condition for an outbox row that holds such a sentence, with
// OutboxOpAddEpisode and factEpisodePrefix with a % as its arguments.
const aboutFact = `op = ? AND CASE WHEN json_valid(payload_json) THEN json_extract(payload_json, '$.message') LIKE ? ELSE 0 END`

func isActiveFactTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT invalidated_at IS NULL FROM mem_relations WHERE id = ?;`, id).Scan(&active); err != nil {
		return false, fmt.Errorf("look up fact %s: %w", id, err)
	}
	return active, nil
}

// retireFactTx ends a fact on this machine; the server hears of it if it has it.
func retireFactTx(ctx context.Context, tx *sql.Tx, id, reason, at string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE mem_relations SET invalidated_at = ?, invalidation_reason = ?,
			sync_state = CASE sync_state WHEN ? THEN ? ELSE sync_state END
		WHERE id = ?;`,
		at, reason, factSent, factChanged, id,
	); err != nil {
		return fmt.Errorf("invalidate mem_relations %s: %w", id, err)
	}
	return nil
}

// endLocalFactTx ends a local fact that the server says is over.
func endLocalFactTx(ctx context.Context, tx *sql.Tx, id, reason, at string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE mem_relations SET invalidated_at = ?, invalidation_reason = ?, sync_state = ?
		WHERE id = ? AND origin = ? AND invalidated_at IS NULL;`,
		at, reason, factSent, id, string(memory.OriginLocal),
	); err != nil {
		return fmt.Errorf("end local fact %s: %w", id, err)
	}
	return nil
}

// unsentFact is the condition for a local fact that the server does not have as it is
// now, with factChanged and factUnsent as its arguments. One that ended before it was
// sent stays here.
const unsentFact = `origin = 'local' AND (sync_state = ? OR sync_state = ? AND invalidated_at IS NULL)`

// UnsentFacts returns up to limit local facts of remoteRepoKey, oldest first, that
// the server does not have as they are now. They leave the machine, so they carry no
// credentials.
func (g *Graph) UnsentFacts(ctx context.Context, remoteRepoKey string, limit int) ([]memory.ServerFact, error) {
	db, err := g.db(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT id, subject, relation, object, detail, valid_from, invalidated_at FROM mem_relations
		WHERE `+unsentFact+` AND remote_repo_key = ?
		ORDER BY rowid_pk LIMIT ?;`,
		factChanged, factUnsent, remoteRepoKey, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("query unsent facts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []memory.ServerFact
	for rows.Next() {
		var f memory.ServerFact
		var detail, validFrom string
		var ended sql.NullString
		if err := rows.Scan(&f.UUID, &f.Source, &f.Relation, &f.Target, &detail, &validFrom, &ended); err != nil {
			return nil, fmt.Errorf("scan unsent fact: %w", err)
		}
		f.Fact = memory.ScrubSecrets(factText(f.Source, f.Relation, f.Target, detail))
		f.Target = memory.ScrubSecrets(memory.ScrubFactObject(f.Source, f.Relation, f.Target))
		f.Source, f.Relation = memory.ScrubSecrets(f.Source), memory.ScrubSecrets(f.Relation)
		f.ValidAt = memory.ParseStoredTime(validFrom)
		if ended.Valid {
			at := memory.ParseStoredTime(ended.String)
			f.InvalidAt = &at
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unsent facts: %w", err)
	}
	return out, nil
}

// FactsSent notes that the server took facts as they were. One that ended since
// then is sent once more.
func (g *Graph) FactsSent(ctx context.Context, facts []memory.ServerFact) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin facts sent tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, f := range facts {
		var ended any
		if f.InvalidAt != nil {
			ended = memory.FormatStoredTime(*f.InvalidAt)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE mem_relations SET sync_state = CASE WHEN invalidated_at IS ? THEN ? ELSE ? END WHERE id = ?;`,
			ended, factSent, factChanged, f.UUID,
		); err != nil {
			return fmt.Errorf("mark fact %s sent: %w", f.UUID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit facts sent tx: %w", err)
	}
	return nil
}

// DropFactEpisodes forgets the sentences about facts that wait for a server or
// that it has not worked through: it has the facts themselves.
func (g *Graph) DropFactEpisodes(ctx context.Context, remoteRepoKey string) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `
		DELETE FROM mem_sync_outbox
		WHERE remote_repo_key = ? AND state IN (?, ?) AND `+aboutFact+`;`,
		remoteRepoKey, outboxStatePending, outboxStateTaken, memory.OutboxOpAddEpisode, factEpisodePrefix+"%",
	); err != nil {
		return fmt.Errorf("drop the queued sentences about facts: %w", err)
	}
	return nil
}

// FactsByID returns the facts with ids, also those that have ended.
func (g *Graph) FactsByID(ctx context.Context, ids []string) (map[string]memory.FactRecord, error) {
	out := make(map[string]memory.FactRecord, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	db, err := g.db(ctx)
	if err != nil {
		return nil, err
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := db.QueryContext(ctx, `
		SELECT id, subject, relation, object, detail, origin, valid_from, invalidated_at FROM mem_relations
		WHERE id IN (`+makePlaceholders(len(ids))+`);`, args...)
	if err != nil {
		return nil, fmt.Errorf("query facts by id: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f memory.FactRecord
		var validFrom string
		var ended sql.NullString
		if err := rows.Scan(&f.ID, &f.Subject, &f.Relation, &f.Object, &f.Detail, &f.Origin, &validFrom, &ended); err != nil {
			return nil, fmt.Errorf("scan fact: %w", err)
		}
		f.ValidFrom = memory.ParseStoredTime(validFrom)
		if ended.Valid {
			at := memory.ParseStoredTime(ended.String)
			f.InvalidatedAt = &at
		}
		out[f.ID] = f
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate facts: %w", err)
	}
	return out, nil
}
