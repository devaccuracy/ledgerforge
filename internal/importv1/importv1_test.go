package importv1_test

import (
	"context"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/importv1"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// The columns the importer reads, holding one deposit and one hold of 40 with 15 committed.
const v1 = `
	CREATE SCHEMA ledgerforge;
	CREATE TABLE ledgerforge.ledgers (id serial, ledger_id text, name text, meta_data jsonb);
	CREATE TABLE ledgerforge.api_keys (is_revoked boolean);
	CREATE TABLE ledgerforge.balances (id serial, balance_id text, ledger_id text, currency text, indicator text, identity_id text,
		credit_balance numeric, debit_balance numeric, inflight_credit_balance numeric, inflight_debit_balance numeric, meta_data jsonb);
	CREATE TABLE ledgerforge.transactions (id serial, transaction_id text, parent_transaction text, source text, destination text,
		reference text, description text, currency text, status text, precise_amount numeric, precision numeric,
		effective_date timestamptz, created_at timestamptz, meta_data jsonb);
	INSERT INTO ledgerforge.ledgers (ledger_id, name) VALUES ('ldg_1', 'main');
	INSERT INTO ledgerforge.balances (balance_id, ledger_id, currency, indicator, credit_balance, debit_balance, inflight_credit_balance, inflight_debit_balance) VALUES
		('bln_out', 'ldg_1', 'USD', '@world', 0, 100, 0, 0), ('bln_a', 'ldg_1', 'USD', '', 100, 15, 0, 25), ('bln_b', 'ldg_1', 'USD', '', 15, 0, 25, 0);
	INSERT INTO ledgerforge.transactions (transaction_id, parent_transaction, source, destination, reference, currency, status, precise_amount, precision, created_at) VALUES
		('txn_1', '', 'bln_out', 'bln_a', 'deposit', 'USD', 'APPLIED', 100, 100, now() - interval '30 days'),
		('txn_2', '', 'bln_a', 'bln_b', 'hold', 'USD', 'INFLIGHT', 40, 100, now() - interval '20 days'),
		('txn_3', 'txn_2', 'bln_a', 'bln_b', 'commit', 'USD', 'APPLIED', 15, 100, now() - interval '10 days');`

// History keeps its v1 dates, while money captured from an imported hold moves when it is
// captured and so does not rewrite past balances.
func TestImportedHoldIsCapturedNow(t *testing.T) {
	db, ctx := storetest.New(t), context.Background()
	ws := storetest.Workspace(t, db)
	actor := storetest.Actor(t, db, ws, domain.PrincipalService, nil, domain.ScopeAll)
	engine := policy.New(db)
	svc := ledger.New(db, engine)
	engine.UseSettler(svc)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	conn, err := db.Pool.Acquire(ctx)
	must(err)
	defer conn.Release()
	_, err = conn.Conn().PgConn().Exec(ctx, v1).ReadAll()
	must(err)
	for range 2 { // importing again changes nothing
		report, err := importv1.Run(ctx, conn.Conn(), svc, actor, t.Logf)
		must(err)
		if report.Posted != 2 || report.Holds != 1 || report.Verified != 3 {
			t.Errorf("report: %s", report)
		}
	}
	hold, err := svc.GetTransfer(ctx, actor, "ref:hold")
	must(err)
	_, err = svc.CaptureTransfer(ctx, actor, hold.ID, domain.CaptureTransfer{})
	must(err)
	for ago, want := range map[time.Duration]string{25 * 24 * time.Hour: "0", 5 * 24 * time.Hour: "15", 0: "40"} {
		b, err := svc.BalancesAt(ctx, actor, "@v1:bln_b", time.Now().Add(-ago))
		must(err)
		if b.Balance.String() != want {
			t.Errorf("balance %s ago is %s, want %s", ago, b.Balance, want)
		}
	}
}
