package store_test

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func count(t *testing.T, db *store.DB, ws string) (n int, err error) {
	t.Helper()
	err = db.InWorkspace(context.Background(), ws, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT count(*) FROM lf.workspaces`).Scan(&n)
	})
	return n, err
}

func query[T any](t *testing.T, db *store.DB, sql string, args ...any) (v T) {
	t.Helper()
	if err := db.Pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

const tenantRole = `SELECT role FROM public.lf_tenant_role`

func TestEachDatabaseHasItsOwnRole(t *testing.T) {
	a, b := storetest.New(t), storetest.New(t)
	ra, rb := query[string](t, a, tenantRole), query[string](t, b, tenantRole)
	if ra == rb {
		t.Fatalf("both databases use %s", ra)
	}
	if query[bool](t, a, `SELECT has_schema_privilege($1, 'lf', 'USAGE')`, rb) {
		t.Error("the role of one database can use the schema of another")
	}
	if query[bool](t, a, `SELECT has_database_privilege($1, current_database(), 'CONNECT')`, rb) {
		t.Error("everyone may still connect")
	}
	if query[bool](t, a, `SELECT has_table_privilege($1, 'lf.events', 'UPDATE') OR has_table_privilege($1, 'lf.entries', 'UPDATE')`, ra) {
		t.Error("the tenant role may rewrite history")
	}
}

func TestMigrateRepairsTheRoleOfARestoredDatabase(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	ws := storetest.Workspace(t, db)
	old := query[string](t, db, tenantRole)
	reopen := func() *store.DB {
		again, err := store.Open(ctx, db.Pool.Config().ConnString(), 2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(again.Close)
		return again
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}

	// Restored on another server: the role is missing.
	exec(`DROP OWNED BY ` + old)
	exec(`DROP ROLE ` + old)
	if _, err := count(t, reopen(), ws); err == nil {
		t.Error("a missing role went unnoticed")
	}
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, d := range []*store.DB{db, reopen()} {
		if n, err := count(t, d, ws); err != nil || n != 1 {
			t.Errorf("after repair: %d workspaces, %v", n, err)
		}
	}

	// Copied next to the original: the copy must not go on using the original's role.
	shared := query[string](t, db, tenantRole)
	exec(`UPDATE public.lf_tenant_role SET database = 1`)
	if _, err := count(t, reopen(), ws); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Errorf("a copy used the role of the original: %v", err)
	}
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fresh := query[string](t, db, tenantRole)
	if fresh == shared || query[bool](t, db, `SELECT has_table_privilege($1, 'lf.accounts', 'SELECT')`, shared) {
		t.Errorf("the copy uses %s, and the original's %s can still read it", fresh, shared)
	}
	if n, err := count(t, db, ws); err != nil || n != 1 {
		t.Errorf("in the copy: %d workspaces, %v", n, err)
	}
	exec(`DROP ROLE ` + shared)
}

// Two deployments with their own logins, neither a superuser, on one server.
func TestDeploymentsWithoutSuperuser(t *testing.T) {
	storetest.New(t) // skips or fails without a test server
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, os.Getenv("LF_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	run := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	urls := map[string]string{}
	for range 2 {
		name := "lft_" + strings.TrimPrefix(store.NewID("tst"), "tst_")
		run(`CREATE ROLE ` + name + ` LOGIN CREATEROLE PASSWORD 'x'`)
		t.Cleanup(func() {
			conn, err := pgx.Connect(ctx, os.Getenv("LF_TEST_DATABASE_URL"))
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close(ctx)
			if _, err := conn.Exec(ctx, `DROP ROLE `+name); err != nil {
				t.Error(err)
			}
		})
		u, _ := url.Parse(os.Getenv("LF_TEST_DATABASE_URL"))
		u.Path, u.User = "/"+name, url.UserPassword(name, "x")
		run(`CREATE DATABASE ` + name + ` OWNER ` + name)
		t.Cleanup(func() { storetest.Drop(t, name, urls[name]) })
		urls[name] = u.String()
		db, err := store.Open(ctx, u.String(), 2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		for range 2 { // the second run finds everything in place
			if _, err := db.Migrate(ctx); err != nil {
				t.Fatalf("migrate as %s: %v", name, err)
			}
		}
		if n, err := count(t, db, storetest.Workspace(t, db)); err != nil || n != 1 {
			t.Errorf("%d workspaces, %v", n, err)
		}
	}
	for mine, address := range urls {
		for other := range urls {
			if other == mine {
				continue
			}
			u, _ := url.Parse(address)
			u.Path = "/" + other
			if conn, err := pgx.Connect(ctx, u.String()); err == nil {
				conn.Close(ctx)
				t.Error("one deployment can connect to the database of the other")
			}
		}
	}
}
