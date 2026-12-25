package webhook

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// Closing interrupted deliveries runs every second, so it must not read the backlog. The number
// of attempts in the index and in the code must be the same for that.
func TestInterruptedDeliveriesHaveTheirIndex(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)                                                    //nolint:errcheck // read-only
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil { // the table is empty
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+closeInterrupted)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "deliveries_interrupted") {
		t.Errorf("plan:\n%s", strings.Join(plan, "\n"))
	}
}
