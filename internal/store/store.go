// Package store owns the PostgreSQL pool, migrations, tenant-scoped transactions,
// identifiers and the event journal. Domain packages write their own SQL on top of it.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

const migrationLock = 0x6c665f76325f6d67 // "lf_v2_mg"

// settings apply to every connection. A server that stalls or vanishes in the middle of a
// transaction must not keep its locks: PostgreSQL ends its session, and does so before others
// give up waiting for the lock.
var settings = map[string]string{
	"application_name":                    "ledgerforge",
	"timezone":                            "UTC",
	"idle_in_transaction_session_timeout": "10s",
	"lock_timeout":                        "20s",
	// A host that vanished is noticed within 30 seconds, also in the middle of a result.
	"tcp_keepalives_idle":     "10",
	"tcp_keepalives_interval": "5",
	"tcp_keepalives_count":    "4",
	"tcp_user_timeout":        "30s",
}

type DB struct {
	Pool *pgxpool.Pool
	role atomic.Pointer[string] // see role.go
}

func Open(ctx context.Context, url string, maxConns int32) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("invalid database URL")
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	cfg.MaxConns = max(2, cfg.MaxConns) // the scheduler holds its lock on one while it works on another
	maps.Copy(cfg.ConnConfig.RuntimeParams, settings)
	dialer := net.Dialer{KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 4}}
	cfg.ConnConfig.DialFunc = dialer.DialContext
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	db := &DB{Pool: pool}
	_, _ = db.tenantRole(ctx) // fails before the first Migrate; the first request reports it
	return db, nil
}

func (db *DB) Close() { db.Pool.Close() }

// Migrate applies pending migrations in order, each in its own transaction, and then creates or
// repairs the tenant role. An advisory lock makes concurrent startups safe.
func (db *DB) Migrate(ctx context.Context) (applied []string, err error) {
	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	// Another server's migration, or a large table, may take longer than any request.
	if _, err := conn.Exec(ctx, `SELECT set_config('lock_timeout', '0', false), set_config('idle_in_transaction_session_timeout', '0', false)`); err != nil {
		return nil, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `RESET lock_timeout; RESET idle_in_transaction_session_timeout`, pgx.QueryExecModeSimpleProtocol) //nolint:errcheck
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, int64(migrationLock)); err != nil {
		return nil, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, int64(migrationLock)) //nolint:errcheck

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.lf_migrations (
		name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	for _, path := range names {
		name := strings.TrimPrefix(path, "migrations/")
		var done bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.lf_migrations WHERE name = $1)`, name).Scan(&done); err != nil {
			return applied, err
		}
		if done {
			continue
		}
		body, err := migrations.ReadFile(path)
		if err != nil {
			return applied, err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			// Conn().PgConn().Exec uses the simple protocol, which allows multiple statements.
			if _, err := tx.Conn().PgConn().Exec(ctx, string(body)).ReadAll(); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO public.lf_migrations (name) VALUES ($1)`, name)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("migration %s: %w", name, err)
		}
		applied = append(applied, name)
	}
	role, err := repairRole(ctx, conn)
	if err != nil {
		return applied, fmt.Errorf("tenant role: %w", err)
	}
	db.role.Store(&role)
	return applied, nil
}

// InWorkspace runs fn in a READ COMMITTED transaction that can only see one workspace:
// it switches to the tenant role and sets lf.workspace_id for row-level security.
// Serialization failures and deadlocks are retried, so fn must have no side effects
// outside the transaction.
func (db *DB) InWorkspace(ctx context.Context, workspaceID string, fn func(pgx.Tx) error) error {
	return db.inWorkspace(ctx, workspaceID, pgx.TxOptions{}, fn)
}

// ReadWorkspace is InWorkspace for a consistent, read-only snapshot. It may take as long as it
// needs, such as for audit verification, because it blocks nobody.
func (db *DB) ReadWorkspace(ctx context.Context, workspaceID string, fn func(pgx.Tx) error) error {
	return db.inWorkspace(ctx, workspaceID, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, fn)
}

func (db *DB) inWorkspace(ctx context.Context, workspaceID string, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	if workspaceID == "" {
		return errors.New("store: a workspace is required")
	}
	role, err := db.tenantRole(ctx)
	if err != nil {
		return err
	}
	return db.retry(ctx, opts, func(tx pgx.Tx) error {
		scope := `SELECT set_config('lf.workspace_id', $1, true), set_config('role', $2, true)`
		if opts.AccessMode == pgx.ReadOnly {
			scope += `, set_config('idle_in_transaction_session_timeout', '0', true), set_config('tcp_user_timeout', '0', true)`
		}
		if _, err := tx.Exec(ctx, scope, workspaceID, role); err != nil {
			return err
		}
		return fn(tx)
	})
}

// InSystem runs fn without tenant scoping. Only workspace administration and background
// workers may use it, and they must filter by workspace themselves.
func (db *DB) InSystem(ctx context.Context, fn func(pgx.Tx) error) error {
	return db.retry(ctx, pgx.TxOptions{}, fn)
}

const maxAttempts = 5

func (db *DB) retry(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	var err error
	for attempt := range maxAttempts {
		err = pgx.BeginTxFunc(ctx, db.Pool, opts, fn)
		if err == nil || !IsRetryable(err) {
			return err
		}
		backoff := time.Duration(5<<attempt)*time.Millisecond + time.Duration(rand.IntN(5000))*time.Microsecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
	return err
}

// IsRetryable reports a serialization failure or a deadlock.
func IsRetryable(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "40001" || pg.Code == "40P01")
}

// IsUnique reports a violation of the named unique constraint, or of any when name is empty.
func IsUnique(err error, name string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && (name == "" || pg.ConstraintName == name)
}
