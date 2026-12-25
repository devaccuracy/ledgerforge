package webhook

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// Closing interrupted deliveries runs every second, so it must not read the backlog. The number
// of attempts in the index and in the code must be the same for that.
func TestInterruptedDeliveriesHaveTheirIndex(t *testing.T) {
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

// Claiming runs every second. With and without statistics it must read a few deliveries of each
// enabled endpoint, not the backlog. The shape of the plan depends on both numbers.
func TestClaimDoesNotReadTheBacklog(t *testing.T) {
	const deliveries = 60_000
	for _, tc := range []struct {
		name                           string
		workspaces, endpoints, enabled int
	}{
		{"many endpoints", 200, 1000, 1000},
		{"few endpoints", 2, 4, 4},
		{"mostly disabled", 2, 4, 1},
		{"all disabled", 200, 1000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := storetest.New(t)
			loadBacklog(t, db, tc.workspaces, tc.endpoints, tc.enabled, deliveries)
			for _, analyzed := range []bool{false, true} {
				if analyzed {
					if _, err := db.Pool.Exec(ctx, `ANALYZE`); err != nil {
						t.Fatal(err)
					}
				}
				read, took := claimCost(t, db)
				t.Logf("analyzed %v: %d deliveries read in %.1f ms", analyzed, read, took)
				// The candidates, and three more looks at the 50 that are claimed.
				if most := tc.enabled*perEndpoint + 200; read > most {
					t.Errorf("analyzed %v: %d deliveries read, want at most %d", analyzed, read, most)
				}
			}
		})
	}
}

func loadBacklog(t *testing.T, db *store.DB, workspaces, endpoints, enabled, deliveries int) {
	t.Helper()
	for _, sql := range []string{
		`ALTER TABLE lf.webhook_deliveries SET (autovacuum_enabled = false)`,
		`INSERT INTO lf.workspaces (id, name) SELECT 'wsp_' || i, 'x' FROM generate_series(0, $1::int - 1) i WHERE $2::int + $3::int + $4::int > 0`,
		`INSERT INTO lf.principals (id, workspace_id, kind, name, root_id) SELECT 'prn_' || i, 'wsp_' || i, 'agent', 'x', 'prn_' || i
			FROM generate_series(0, $1::int - 1) i WHERE $2::int + $3::int + $4::int > 0`,
		`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
			SELECT 'evt_' || i, 'wsp_' || i % $2::int % $1::int, 'transfer.posted', 'transfer', 'x', 'prn_' || i % $2::int % $1::int, '{}', now()
			FROM generate_series(1, $4::int) i WHERE $3::int >= 0`,
		`INSERT INTO lf.webhook_endpoints (id, workspace_id, url, secret, enabled)
			SELECT 'whk_' || i, 'wsp_' || i % $1::int, 'x', 'x', i < $3::int FROM generate_series(0, $2::int - 1) i WHERE $4::int > 0`,
		`INSERT INTO lf.webhook_deliveries (id, workspace_id, endpoint_id, event_id, next_attempt_at)
			SELECT 'whd_' || i, 'wsp_' || i % $2::int % $1::int, 'whk_' || i % $2::int, 'evt_' || i, now() - i * interval '1 millisecond'
			FROM generate_series(1, $4::int) i WHERE $3::int >= 0`,
	} {
		args := []any{workspaces, endpoints, enabled, deliveries}
		if !strings.Contains(sql, "$") {
			args = nil
		}
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v in %s", err, sql)
		}
	}
}

// claimCost runs the claim, undoes it, and returns how many rows of deliveries it read.
func claimCost(t *testing.T, db *store.DB) (read int, ms float64) {
	t.Helper()
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // undoes the claim
	var out []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+claimQuery, 50, []string{}, lease.Microseconds(), maxAttempts, perEndpoint,
		[]string{}, []string{}, []int{}, 12).Scan(&out); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Relation string  `json:"Relation Name"`
		Type     string  `json:"Node Type"`
		Rows     float64 `json:"Actual Rows"`
		Loops    float64 `json:"Actual Loops"`
		Filtered float64 `json:"Rows Removed by Filter"`
		Plans    []json.RawMessage
	}
	var plan []struct {
		Plan json.RawMessage
		Time float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal(out, &plan); err != nil {
		t.Fatal(err)
	}
	var walk func(json.RawMessage)
	walk = func(raw json.RawMessage) {
		var n node
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Fatal(err)
		}
		// A bitmap index scan below a heap scan reads the same rows and names no table.
		if n.Relation == "webhook_deliveries" && n.Type != "ModifyTable" {
			read += int((n.Rows + n.Filtered) * n.Loops)
		}
		for _, p := range n.Plans {
			walk(p)
		}
	}
	walk(plan[0].Plan)
	return read, plan[0].Time
}
