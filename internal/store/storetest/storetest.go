// Package storetest gives each test its own migrated PostgreSQL database.
package storetest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// New creates a database on the server at LF_TEST_DATABASE_URL, migrates it, and drops it
// when the test ends. Without that variable the test is skipped, or fails when LF_TEST_REQUIRED=1.
func New(t testing.TB) *store.DB {
	t.Helper()
	admin := os.Getenv("LF_TEST_DATABASE_URL")
	if admin == "" {
		if os.Getenv("LF_TEST_REQUIRED") == "1" {
			t.Fatal("LF_TEST_DATABASE_URL is required")
		}
		t.Skip("set LF_TEST_DATABASE_URL to run database tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect to test server: %v", err)
	}
	defer conn.Close(ctx)

	name := "lft_" + strings.TrimPrefix(store.NewID("tst"), "tst_")
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("parse LF_TEST_DATABASE_URL: %v", err)
	}
	u.Path = "/" + name
	db, err := store.Open(ctx, u.String(), 20)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
		Drop(t, name, u.String())
	})
	if _, err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// Drop removes a test database at address, and the role that Migrate created for it.
func Drop(t testing.TB, name, address string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var role string
	if conn, err := pgx.Connect(ctx, address); err == nil {
		conn.QueryRow(ctx, `SELECT role FROM public.lf_tenant_role`).Scan(&role) //nolint:errcheck // missing if Migrate failed
		conn.Close(ctx)
	}
	conn, err := pgx.Connect(ctx, os.Getenv("LF_TEST_DATABASE_URL"))
	if err != nil {
		t.Logf("drop %s: %v", name, err)
		return
	}
	defer conn.Close(ctx)
	statements := []string{"DROP DATABASE IF EXISTS " + name + " WITH (FORCE)"}
	if role != "" {
		statements = append(statements, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize())
	}
	for _, sql := range statements {
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Logf("%s: %v", sql, err)
		}
	}
}

// Workspace inserts a workspace with USD (scale 2) and EUR (scale 2) and returns its ID.
func Workspace(t testing.TB, db *store.DB) string {
	t.Helper()
	id := store.NewID(store.PrefixWorkspace)
	exec(t, db, `INSERT INTO lf.workspaces (id, name) VALUES ($1, 'test')`, id)
	exec(t, db, `INSERT INTO lf.assets (workspace_id, code, scale) VALUES ($1, 'USD', 2), ($1, 'EUR', 2)`, id)
	return id
}

// Actor inserts a principal and returns it as an authenticated actor. parent may be nil.
func Actor(t testing.TB, db *store.DB, ws string, kind domain.PrincipalKind, parent *domain.Actor, scopes ...string) domain.Actor {
	t.Helper()
	scopes = append([]string{}, scopes...) // never NULL
	p := domain.Principal{ID: store.NewID(store.PrefixPrincipal), Kind: kind, Scopes: scopes, Status: domain.PrincipalActive}
	p.Name, p.RootID = string(kind)+" "+p.ID[len(p.ID)-4:], p.ID
	var parentID *string
	if parent != nil {
		p.ParentID, p.RootID, p.Depth = parent.Principal.ID, parent.Principal.RootID, parent.Principal.Depth+1
		parentID = &p.ParentID
	}
	exec(t, db, `INSERT INTO lf.principals (id, workspace_id, kind, name, parent_id, root_id, depth, scopes)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, p.ID, ws, kind, p.Name, parentID, p.RootID, p.Depth, scopes)
	return domain.Actor{WorkspaceID: ws, Principal: p}
}

// Account inserts an account in its own ledger. floor "" means unbounded.
func Account(t testing.TB, db *store.DB, ws, asset, floor string) string {
	t.Helper()
	led, acc := store.NewID(store.PrefixLedger), store.NewID(store.PrefixAccount)
	exec(t, db, `INSERT INTO lf.ledgers (id, workspace_id, name) VALUES ($1, $2, 'test')`, led, ws)
	var f *string
	if floor != "" {
		f = &floor
	}
	exec(t, db, `INSERT INTO lf.accounts (id, workspace_id, ledger_id, asset, name, kind, floor)
		VALUES ($1, $2, $3, $4, $5, 'liability', $6::text::numeric)`, acc, ws, led, asset, fmt.Sprintf("account %s", acc[len(acc)-4:]), f)
	return acc
}

func exec(t testing.TB, db *store.DB, sql string, args ...any) {
	t.Helper()
	if _, err := db.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("test setup: %v", err)
	}
}
