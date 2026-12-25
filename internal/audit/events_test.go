package audit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// A type or actor that is rare in a long history must be found through its index. Without one,
// PostgreSQL reads the history backwards until it has a full page.
func TestEventFiltersUseIndexes(t *testing.T) {
	db := storetest.New(t)
	ws := storetest.Workspace(t, db)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || lpad(i::text, 9, '0'), $1, CASE WHEN i <= 60 THEN 'agent.frozen' WHEN i <= 90 THEN 'agent.created' ELSE 'transfer.' || i % 3 END,
			'x', 'sub_' || i, CASE WHEN i <= 60 THEN 'prn_rare' ELSE 'prn_' || i % 5 END, '{}', now() FROM generate_series(1, 30000) i`, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `ANALYZE lf.events`); err != nil {
		t.Fatal(err)
	}
	svc, who := New(db, nil), domain.Actor{Operator: true, WorkspaceID: ws}
	for _, tc := range []struct {
		filter domain.EventFilter
		index  string
		first  int // number of the newest match
	}{
		{domain.EventFilter{Type: "agent.frozen"}, "events_by_type", 60},
		{domain.EventFilter{Type: "agent.*"}, "events_by_type", 90},
		{domain.EventFilter{Type: "transfer.*"}, "events_by_type", 30000},
		{domain.EventFilter{ActorID: "prn_rare"}, "events_by_actor", 60},
	} {
		page, err := svc.ListEvents(ctx, who, tc.filter)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Data) != 50 {
			t.Fatalf("%+v: %d events", tc.filter, len(page.Data))
		}
		for i, e := range page.Data {
			if e.ID != fmt.Sprintf("evt_%09d", tc.first-i) {
				t.Fatalf("%+v: event %d is %s", tc.filter, i, e.ID)
			}
		}
		next := tc.filter
		next.Cursor = page.NextCursor
		if more, err := svc.ListEvents(ctx, who, next); err != nil || len(more.Data) == 0 || more.Data[0].ID != fmt.Sprintf("evt_%09d", tc.first-50) {
			t.Errorf("%+v: second page %d %v", tc.filter, len(more.Data), err)
		}

		query, args := eventQuery(ws, tc.filter, 51)
		var plan string
		err = db.ReadWorkspace(ctx, ws, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, "EXPLAIN "+query, args...)
			if err != nil {
				return err
			}
			lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			plan = strings.Join(lines, "\n")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, tc.index) || strings.Contains(plan, "Filter: ((workspace_id") || strings.Contains(plan, "events_pkey") || strings.Contains(plan, "Seq Scan") {
			t.Errorf("%+v does not use %s:\n%s", tc.filter, tc.index, plan)
		}
	}
	// "*" alone and a name without a dot are not prefixes.
	for _, exact := range []string{"agent", "agent*", "*"} {
		if page, err := svc.ListEvents(ctx, who, domain.EventFilter{Type: exact}); err != nil || len(page.Data) != 0 {
			t.Errorf("%q: %d events, %v", exact, len(page.Data), err)
		}
	}
}
