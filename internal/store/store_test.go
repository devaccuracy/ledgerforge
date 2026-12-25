package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func TestTenantIsolation(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	a, b := storetest.Workspace(t, db), storetest.Workspace(t, db)
	accA := storetest.Account(t, db, a, "USD", "0")
	storetest.Account(t, db, b, "USD", "0")

	err := db.InWorkspace(ctx, b, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM lf.accounts`).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			t.Errorf("workspace b sees %d accounts without a filter, want 1", n)
		}
		tag, err := tx.Exec(ctx, `UPDATE lf.accounts SET name = 'stolen' WHERE id = $1`, accA)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			t.Error("workspace b updated an account of workspace a")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = db.InWorkspace(ctx, b, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO lf.assets (workspace_id, code, scale) VALUES ($1, 'GBP', 2)`, a)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("cross-tenant insert: got %v, want a row-level security error", err)
	}
}

func TestAmountRoundTripsThroughNumeric(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	for _, s := range []string{"0", "-1", "9007199254740993", "999999999999999999999999999999999999"} {
		in, err := domain.ParseAmount(s)
		if err != nil {
			t.Fatal(err)
		}
		var out domain.Amount
		var null *domain.Amount
		if err := db.Pool.QueryRow(ctx, `SELECT $1::numeric, NULL::numeric`, in).Scan(&out, &null); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if out.Cmp(in) != 0 || null != nil {
			t.Errorf("%s came back as %s (null: %v)", s, out, null)
		}
	}
}

func TestEventsAreJournaledOnceAndImmutable(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	ws := storetest.Workspace(t, db)
	var ev domain.Event
	err := db.InWorkspace(ctx, ws, func(tx pgx.Tx) (err error) {
		ev, err = store.Append(ctx, tx, ws, store.EventLedgerCreated, "led_x", "operator", map[string]string{"b": "<2>", "a": "1"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := db.Pool.QueryRow(ctx, `SELECT payload::text FROM lf.events WHERE id = $1`, ev.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if payload != string(ev.Payload) || !json.Valid([]byte(payload)) {
		t.Errorf("stored payload %q differs from the appended bytes %q", payload, ev.Payload)
	}
	for _, sql := range []string{
		`UPDATE lf.events SET actor_id = 'x' WHERE id = $1`,
		`UPDATE lf.events SET payload = '{}' WHERE id = $1`,
		`DELETE FROM lf.events WHERE id = $1`,
	} {
		if _, err := db.Pool.Exec(ctx, sql, ev.ID); err == nil {
			t.Errorf("%s succeeded, want an immutability error", sql)
		}
	}
}

func TestNewIDsSortInCreationOrder(t *testing.T) {
	prev := ""
	for range 10_000 {
		id := store.NewID(store.PrefixEvent)
		if len(id) != 30 || id <= prev {
			t.Fatalf("id %q does not sort after %q", id, prev)
		}
		prev = id
	}
}

func TestPoolHoldsAtLeastTwo(t *testing.T) {
	db := storetest.New(t)
	url := db.Pool.Config().ConnString()
	sep := "?"
	if strings.Contains(url, "?") {
		sep = "&"
	}
	small, err := store.Open(context.Background(), url+sep+"pool_max_conns=1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	if n := small.Pool.Config().MaxConns; n != 2 {
		t.Errorf("the pool holds %d connections, want 2", n)
	}
}

func TestConnectionTimeouts(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	show := func(tx pgx.Tx) string {
		var idle, lock, user string
		if err := tx.QueryRow(ctx, `SELECT current_setting('idle_in_transaction_session_timeout'), current_setting('lock_timeout'), current_setting('tcp_user_timeout')`).
			Scan(&idle, &lock, &user); err != nil {
			t.Fatal(err)
		}
		return idle + " " + lock + " " + user
	}
	ws := storetest.Workspace(t, db)
	for name, c := range map[string]struct {
		run  func(func(pgx.Tx) error) error
		want string
	}{
		"system":    {func(fn func(pgx.Tx) error) error { return db.InSystem(ctx, fn) }, "10s 20s 30000"},
		"workspace": {func(fn func(pgx.Tx) error) error { return db.InWorkspace(ctx, ws, fn) }, "10s 20s 30000"},
		// Audit verification reads a whole workspace in one transaction and blocks nobody.
		"read": {func(fn func(pgx.Tx) error) error { return db.ReadWorkspace(ctx, ws, fn) }, "0 20s 0"},
	} {
		if err := c.run(func(tx pgx.Tx) error {
			if got := show(tx); got != c.want {
				t.Errorf("%s: %s, want %s", name, got, c.want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLockTimeoutIsUnavailable(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	ws := storetest.Workspace(t, db)
	holder, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx) //nolint:errcheck
	lock := `SELECT 1 FROM lf.workspaces WHERE id = $1 FOR UPDATE`
	if _, err := holder.Exec(ctx, lock, ws); err != nil {
		t.Fatal(err)
	}
	err = store.ClientError(db.InWorkspace(ctx, ws, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '50ms'`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT 1 FROM lf.workspaces WHERE id = $1 FOR SHARE`, ws)
		return err
	}))
	if e := domain.AsError(err); e.Code != domain.CodeUnavailable || e.Status != 503 {
		t.Errorf("got %d %v", e.Status, err)
	}
}

func TestMigrateWaitsForAnotherServer(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	holder, err := db.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	const key = int64(0x6c665f76325f6d67)
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock($1)`, key); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := db.Migrate(ctx); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("migration did not wait: %v", err)
	case <-time.After(21 * time.Second): // longer than lock_timeout
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var lock string
	if err := db.Pool.QueryRow(ctx, `SELECT string_agg(DISTINCT current_setting('lock_timeout'), ',')`).Scan(&lock); err != nil || lock != "20s" {
		t.Errorf("lock_timeout after migrating is %q (%v)", lock, err)
	}
}
