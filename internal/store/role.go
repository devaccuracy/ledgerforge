package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Request transactions run as a role that row-level security applies to. Roles belong to the
// whole PostgreSQL server, so each database has its own: with a shared one, the login of one
// deployment could read the data of another. The name is stored together with the OID of its
// database, so that a copy of the database notices that the role is not its own.

const tenantRole = `SELECT r.role, r.database = d.oid FROM public.lf_tenant_role r, pg_database d WHERE d.datname = current_database()`

// tenantGrants gives {role} what request transactions need. It is repeated by every Migrate.
const tenantGrants = `
GRANT USAGE ON SCHEMA lf TO {role};
GRANT SELECT, INSERT, UPDATE ON ALL TABLES IN SCHEMA lf TO {role};
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA lf TO {role};
GRANT DELETE ON lf.policies TO {role};
REVOKE INSERT ON lf.workspaces FROM {role};
REVOKE UPDATE ON lf.entries, lf.captures, lf.checkpoints, lf.chain_heads, lf.sealing_stops FROM {role};
REVOKE INSERT ON lf.checkpoints, lf.chain_heads, lf.sealing_stops FROM {role};
-- Only the sealer, which does not run as this role, may set seq, prev_hash and hash.
REVOKE INSERT, UPDATE ON lf.events FROM {role};
GRANT INSERT (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at) ON lf.events TO {role};`

const revokeGrants = `
REVOKE ALL ON ALL TABLES IN SCHEMA lf FROM {role};
REVOKE ALL ON ALL SEQUENCES IN SCHEMA lf FROM {role};
REVOKE ALL ON SCHEMA lf FROM {role};`

// loadRole returns the name of the tenant role, and an error if Migrate has to run first.
func loadRole(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var stored *string // the table does not exist before the first Migrate
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.lf_tenant_role')::text`).Scan(&stored); err != nil {
		return "", err
	}
	var role string
	var own bool
	if stored != nil {
		if err := pool.QueryRow(ctx, tenantRole).Scan(&role, &own); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	if !own {
		return "", errors.New("store: this database has no tenant role of its own; run ledgerforge migrate")
	}
	return role, nil
}

// repairRole creates the tenant role if it is missing or belongs to another database, and sets
// its grants. The caller holds the migration lock.
func repairRole(ctx context.Context, conn *pgxpool.Conn) (role string, err error) {
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		run := func(sql, role string) error {
			_, err := tx.Conn().PgConn().Exec(ctx, strings.ReplaceAll(sql, "{role}", pgx.Identifier{role}.Sanitize())).ReadAll()
			return err
		}
		exists := func(role string) (ok bool, err error) {
			err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role).Scan(&ok)
			return ok, err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS public.lf_tenant_role (
			one boolean PRIMARY KEY DEFAULT true CHECK (one), role text NOT NULL, database oid NOT NULL)`); err != nil {
			return err
		}
		var own bool
		if err := tx.QueryRow(ctx, tenantRole).Scan(&role, &own); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !own {
			if found, err := exists(role); err != nil {
				return err
			} else if found { // this is a copy, and the original's role came with it
				if err := run(revokeGrants, role); err != nil {
					return err
				}
			}
			role = NewID("lf_tenant")
			if _, err := tx.Exec(ctx, `INSERT INTO public.lf_tenant_role (role, database)
				SELECT $1, oid FROM pg_database WHERE datname = current_database()
				ON CONFLICT (one) DO UPDATE SET role = excluded.role, database = excluded.database`, role); err != nil {
				return err
			}
		}
		found, err := exists(role)
		if err != nil {
			return err
		}
		if !found {
			if err := run(`CREATE ROLE {role} NOLOGIN`, role); err != nil {
				return fmt.Errorf("the database login needs CREATEROLE: %w", err)
			}
		}
		// Creating a role makes the login its administrator, but not yet able to switch to it.
		var member bool
		if err := tx.QueryRow(ctx, `SELECT pg_has_role(current_user, $1, 'MEMBER')`, role).Scan(&member); err != nil {
			return err
		}
		if !found || !member {
			if err := run(`GRANT {role} TO CURRENT_USER`, role); err != nil {
				return err
			}
		}
		if err := run(tenantGrants, role); err != nil {
			return err
		}
		return closeToPublic(ctx, tx)
	})
	return role, err
}

// closeToPublic stops other logins of the server from connecting, if this login may decide that.
func closeToPublic(ctx context.Context, tx pgx.Tx) error {
	var name, login string
	err := tx.QueryRow(ctx, `SELECT d.datname, current_user FROM pg_database d
		WHERE d.datname = current_database() AND pg_has_role(current_user, d.datdba, 'USAGE')
			AND EXISTS (SELECT 1 FROM aclexplode(COALESCE(d.datacl, acldefault('d', d.datdba))) a
				WHERE a.grantee = 0 AND a.privilege_type = 'CONNECT')`).Scan(&name, &login)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	database := pgx.Identifier{name}.Sanitize()
	if _, err := tx.Exec(ctx, `GRANT CONNECT ON DATABASE `+database+` TO `+pgx.Identifier{login}.Sanitize()); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `REVOKE CONNECT ON DATABASE `+database+` FROM PUBLIC`)
	return err
}

// tenantRole returns the role for request transactions. A database that was not migrated when
// it was opened is asked again, and without a role of its own it serves no request.
func (db *DB) tenantRole(ctx context.Context) (string, error) {
	if role := db.role.Load(); role != nil {
		return *role, nil
	}
	role, err := loadRole(ctx, db.Pool)
	if err != nil {
		return "", err
	}
	db.role.Store(&role)
	return role, nil
}
