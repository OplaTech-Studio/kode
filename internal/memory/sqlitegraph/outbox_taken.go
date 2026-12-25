package sqlitegraph

import (
	"context"
	"fmt"

	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// MarkOutboxTaken keeps a row the server took until it has worked through it.
func (g *Graph) MarkOutboxTaken(ctx context.Context, seq int64) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE mem_sync_outbox SET state = ? WHERE seq = ?;`, outboxStateTaken, seq); err != nil {
		return fmt.Errorf("mark mem_sync_outbox seq %d taken: %w", seq, err)
	}
	return nil
}

// TakenOutbox returns the Seq and JobID of up to limit rows the server took, in
// no order: one it never finishes must not keep the others from being asked for.
func (g *Graph) TakenOutbox(ctx context.Context, remoteRepoKey string, limit int) ([]memory.OutboxEntry, error) {
	db, err := g.db(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT seq, job_id FROM mem_sync_outbox WHERE state = ? AND remote_repo_key = ? ORDER BY RANDOM() LIMIT ?;`,
		outboxStateTaken, remoteRepoKey, limit)
	if err != nil {
		return nil, fmt.Errorf("query taken mem_sync_outbox rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []memory.OutboxEntry
	for rows.Next() {
		var item memory.OutboxEntry
		if err := rows.Scan(&item.Seq, &item.JobID); err != nil {
			return nil, fmt.Errorf("scan taken mem_sync_outbox row: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// FailedOutbox notes why the server failed at a row it took. With resend the row
// is pending again, as a new job: the server does not take up an old one. A row
// that another kode has sent again meanwhile has another job, and stays.
func (g *Graph) FailedOutbox(ctx context.Context, item memory.OutboxEntry, reason string, resend bool) error {
	db, err := g.db(ctx)
	if err != nil {
		return err
	}
	state, job := outboxStateTaken, item.JobID
	if resend {
		state, job = outboxStatePending, memory.NewUUIDv7()
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE mem_sync_outbox SET state = ?, job_id = ?, last_error = ? WHERE seq = ? AND job_id = ?;`,
		state, job, textutil.TruncateUTF8(reason, maxOutboxErrorLen), item.Seq, item.JobID,
	); err != nil {
		return fmt.Errorf("note failure of mem_sync_outbox seq %d: %w", item.Seq, err)
	}
	return nil
}
