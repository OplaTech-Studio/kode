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
	factMaybe   = 3 // it was on its way and no answer came, so the server may have it
	factRefused = 4 // the server will not take it as it is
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

// clearedReason is why a fact ended that was cleared with the memory of its project.
const clearedReason = "the memory of this project was cleared on the server"

// clearFactsTx follows the server where the memory of the project of key was cleared:
// its facts go, and the local ones that it had end. What it does not have yet stays.
func clearFactsTx(ctx context.Context, tx *sql.Tx, key, at string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM mem_relations WHERE origin = ?;`, string(memory.OriginServer)); err != nil {
		return fmt.Errorf("reset server facts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE mem_relations SET sync_state = ?,
			invalidation_reason = CASE WHEN invalidated_at IS NULL THEN ? ELSE invalidation_reason END,
			invalidated_at = COALESCE(invalidated_at, ?)
		WHERE origin = ? AND remote_repo_key = ? AND sync_state IN (?, ?);`,
		factSent, clearedReason, at, string(memory.OriginLocal), key, factSent, factChanged,
	); err != nil {
		return fmt.Errorf("end the facts cleared on the server: %w", err)
	}
	return nil
}

// restoreClearedFactTx makes a local fact current again that got to the server after
// the memory there was cleared, and before this machine heard of that.
func restoreClearedFactTx(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE mem_relations SET invalidated_at = NULL, invalidation_reason = '' WHERE id = ? AND invalidation_reason = ?;`, id, clearedReason,
	); err != nil {
		return fmt.Errorf("restore fact %s: %w", id, err)
	}
	return nil
}

// unsentFact is the condition for a local fact that the server does not have as it is
// now, with factChanged, factMaybe and factUnsent as its arguments. One that ended
// before it was sent stays here.
const unsentFact = `origin = 'local' AND (sync_state IN (?, ?) OR sync_state = ? AND invalidated_at IS NULL)`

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
		factChanged, factMaybe, factUnsent, remoteRepoKey, limit,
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

// FactsLeave notes that facts are on their way to the server, and with arrived false
// that they did not get there after all. In between nobody knows: when one is
// forgotten then, the server has to hear of that.
func (g *Graph) FactsLeave(ctx context.Context, facts []memory.ServerFact, arrived bool) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	from, to := factUnsent, factMaybe
	if !arrived {
		from, to = to, from
	}
	args := []any{to, from}
	for _, f := range facts {
		args = append(args, f.UUID)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE mem_relations SET sync_state = ? WHERE sync_state = ? AND id IN (`+makePlaceholders(len(facts))+`);`, args...,
	); err != nil {
		return fmt.Errorf("mark facts on their way: %w", err)
	}
	return nil
}

// sameFactsTx returns the current fact with id and the other current ones that say
// the same, on this machine for the project of key and on the server.
func sameFactsTx(ctx context.Context, tx *sql.Tx, key, id string) ([]memory.FactRecord, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT other.id, other.origin FROM mem_relations AS this JOIN mem_relations AS other
			ON other.subject = this.subject COLLATE NOCASE AND other.relation = this.relation COLLATE NOCASE
			AND other.object = this.object COLLATE NOCASE
		WHERE this.id = ? AND other.invalidated_at IS NULL
			AND (other.id = this.id OR other.origin = 'server' OR other.remote_repo_key IN ('', ?));`, id, key,
	)
	if err != nil {
		return nil, fmt.Errorf("query facts that say the same as %s: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	var out []memory.FactRecord
	for rows.Next() {
		var f memory.FactRecord
		if err := rows.Scan(&f.ID, &f.Origin); err != nil {
			return nil, fmt.Errorf("scan a fact that says the same: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// dropUnsentTwinTx forgets a local fact that never went out and that the server has
// already, word for word, under another id: a second machine learned it, or the
// repository has its old name back.
func dropUnsentTwinTx(ctx context.Context, tx *sql.Tx, subject, relation, object, text string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, detail FROM mem_relations
		WHERE origin = 'local' AND sync_state = ? AND invalidated_at IS NULL AND subject = ? AND relation = ? AND object = ?;`,
		factUnsent, subject, relation, object,
	)
	if err != nil {
		return fmt.Errorf("query unsent facts that the server has: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id, detail string
		if err := rows.Scan(&id, &detail); err != nil {
			return fmt.Errorf("scan an unsent fact that the server has: %w", err)
		}
		if memory.ScrubSecrets(factText(subject, relation, object, detail)) == text {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate unsent facts that the server has: %w", err)
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM mem_relations WHERE id = ?;`, id); err != nil {
			return fmt.Errorf("forget the copy %s of a server fact: %w", id, err)
		}
	}
	return nil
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

// FactsRefused notes that the server will never take facts as they are. They stay here.
func (g *Graph) FactsRefused(ctx context.Context, facts []memory.ServerFact) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	for _, f := range facts {
		if _, err := db.ExecContext(ctx, `UPDATE mem_relations SET sync_state = ? WHERE id = ?;`, factRefused, f.UUID); err != nil {
			return fmt.Errorf("mark fact %s refused: %w", f.UUID, err)
		}
	}
	return nil
}

// OnlyHere reports whether this machine has a current fact of remoteRepoKey that the
// server may not know.
func (g *Graph) OnlyHere(ctx context.Context, remoteRepoKey string) (found bool, err error) {
	db, err := g.db(ctx)
	if err != nil {
		return false, err
	}
	err = db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM mem_relations
		WHERE origin = 'local' AND invalidated_at IS NULL AND sync_state != ? AND remote_repo_key IN ('', ?));`,
		factSent, remoteRepoKey,
	).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("look for facts that only this machine has: %w", err)
	}
	return found, nil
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
