package sqlitegraph_test

import (
	"context"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

// Text queued for kode server carries no password, however it is written.
func TestOutboxRedactsCommonCredentialForms(t *testing.T) {
	t.Parallel()
	for _, detail := range []string{
		"DB_PASSWORD=zebra-pass",
		"password: zebra-pass",
		`{"password": "zebra-pass"}`,
		"postgres://app:zebra-pass@db.internal/main",
	} {
		t.Run(detail, func(t *testing.T) {
			t.Parallel()
			g := openTestGraph(t, true)
			ctx := context.Background()
			if _, err := g.UpsertFact(ctx, memory.FactInput{Subject: "db", Relation: "login", Object: "app", Detail: detail}); err != nil {
				t.Fatal(err)
			}
			rows, err := g.PendingOutbox(ctx, "", 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("outbox rows = %d, err %v", len(rows), err)
			}
			if strings.Contains(rows[0].Message, "zebra-pass") {
				t.Errorf("queued for upload: %q", rows[0].Message)
			}
		})
	}
}
