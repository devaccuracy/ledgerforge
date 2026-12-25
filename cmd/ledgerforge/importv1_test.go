package main

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/importv1"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// v1Fixture has the tables and columns that internal/importv1 reads, and nothing else of v1:
// one payment, an open hold, a hold of 2000 with 500 captured, and a voided hold.
const v1Fixture = `
CREATE SCHEMA ledgerforge;
CREATE TABLE ledgerforge.ledgers (id serial, ledger_id text, name text, meta_data jsonb);
CREATE TABLE ledgerforge.balances (id serial, balance_id text, ledger_id text, currency text, indicator text, identity_id text,
	credit_balance numeric, debit_balance numeric, inflight_credit_balance numeric, inflight_debit_balance numeric, meta_data jsonb);
CREATE TABLE ledgerforge.transactions (id serial, transaction_id text, parent_transaction text, source text, destination text,
	reference text, description text, currency text, status text, precise_amount numeric, precision numeric,
	effective_date timestamptz, created_at timestamptz DEFAULT '2025-03-01T10:00:00Z', meta_data jsonb);
CREATE TABLE ledgerforge.api_keys (is_revoked boolean);
INSERT INTO ledgerforge.ledgers (ledger_id, name) VALUES ('ldg_1', 'Main');
INSERT INTO ledgerforge.balances (balance_id, ledger_id, currency, indicator, identity_id, credit_balance, debit_balance, inflight_credit_balance, inflight_debit_balance) VALUES
	('bln_world', 'ldg_1', 'USD', '@World', NULL, 0, 10000, 0, 0),
	('bln_cash', 'ldg_1', 'USD', NULL, 'idt_1', 10000, 500, 0, 2500),
	('bln_vendor', 'ldg_1', 'USD', NULL, NULL, 500, 0, 2500, 0);
INSERT INTO ledgerforge.transactions (transaction_id, parent_transaction, source, destination, reference, currency, status, precise_amount, precision, meta_data) VALUES
	('txn_1', NULL, 'bln_world', 'bln_cash', 'fund', 'USD', 'APPLIED', 10000, 100, '{"invoice":"A1"}'),
	('txn_2', NULL, 'bln_cash', 'bln_vendor', 'open', 'USD', 'INFLIGHT', 1000, 100, '{"inflight":true}'),
	('txn_3', NULL, 'bln_cash', 'bln_vendor', 'partial', 'USD', 'INFLIGHT', 2000, 100, NULL),
	('txn_4', 'txn_3', 'bln_cash', 'bln_vendor', 'partial-capture', 'USD', 'APPLIED', 500, 100, NULL),
	('txn_5', NULL, 'bln_cash', 'bln_vendor', 'voided', 'USD', 'INFLIGHT', 700, 100, NULL),
	('txn_6', 'txn_5', 'bln_cash', 'bln_vendor', 'voided-void', 'USD', 'VOID', 700, 100, NULL);
INSERT INTO ledgerforge.api_keys VALUES (false), (true);`

func TestImportV1(t *testing.T) {
	ctx := context.Background()
	v1, v2 := storetest.New(t), storetest.New(t)
	if _, err := v1.Pool.Exec(ctx, v1Fixture); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"LF_DATABASE_URL": v2.Pool.Config().ConnString(), "LF_V1_DATABASE_URL": v1.Pool.Config().ConnString()}
	var stdout, stderr bytes.Buffer
	run := func(want int, args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		a := &app{getenv: func(k string) string { return env[k] }, stdout: &stdout, stderr: &stderr, open: open}
		if got := a.run(ctx, args); got != want {
			t.Fatalf("%v exited %d, want %d\n%s%s", args, got, want, &stdout, &stderr)
		}
		return strings.TrimSpace(stdout.String())
	}
	c, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	s, err := open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()

	ws := run(exitOK, "workspace", "create", "--name", "imported")
	type state struct {
		Accounts  []domain.Account
		Transfers []domain.Transfer
		Events    int64
	}
	importAndRead := func() (importv1.Report, state) {
		t.Helper()
		var report importv1.Report
		if err := json.Unmarshal([]byte(run(exitOK, "import-v1", "--workspace", ws)), &report); err != nil {
			t.Fatal(err)
		}
		accounts, err := s.ledger.ListAccounts(ctx, operator(ws), domain.AccountFilter{})
		if err != nil {
			t.Fatal(err)
		}
		transfers, err := s.ledger.ListTransfers(ctx, operator(ws), domain.TransferFilter{})
		if err != nil {
			t.Fatal(err)
		}
		status, err := s.audit.Status(ctx, operator(ws)) // nothing is sealed yet
		if err != nil {
			t.Fatal(err)
		}
		return report, state{accounts.Data, transfers.Data, status.Unsealed}
	}
	report, first := importAndRead()
	if report.Ledgers != 1 || report.Accounts != 3 || report.Verified != 3 || report.Posted != 2 || report.Holds != 2 ||
		report.KeysNotImported != 1 || len(report.Unbounded) != 1 || !reflect.DeepEqual(report.Skipped, map[string]int{"void": 1, "finished hold": 1}) {
		t.Errorf("report %+v", report)
	}

	accounts := map[string]string{}
	for _, a := range first.Accounts {
		b, floor := a.Balances, "none"
		if a.Floor != nil {
			floor = a.Floor.String()
		}
		accounts[a.Code] = strings.Join([]string{b.PostedCredits.String(), b.PostedDebits.String(), b.HeldCredits.String(), b.HeldDebits.String(), floor}, " ")
	}
	if want := map[string]string{"v1:bln_world": "0 10000 0 0 none", "v1:bln_cash": "10000 500 0 2500 0", "v1:bln_vendor": "500 0 2500 0 0"}; !reflect.DeepEqual(accounts, want) {
		t.Errorf("accounts %v, want %v", accounts, want)
	}
	transfers := map[string]string{}
	for _, x := range first.Transfers {
		transfers[x.Reference] = string(x.Status) + " " + x.Legs[0].Amount.String()
	}
	if want := map[string]string{"fund": "posted 10000", "partial-capture": "posted 500", "open": "held 1000", "partial": "held 1500"}; !reflect.DeepEqual(transfers, want) {
		t.Errorf("transfers %v, want %v", transfers, want)
	}

	again, second := importAndRead()
	if !reflect.DeepEqual(again, report) {
		t.Errorf("the second report differs: %+v", again)
	}
	before, _ := json.Marshal(first)
	after, _ := json.Marshal(second)
	if !bytes.Equal(before, after) {
		t.Errorf("the second run changed the workspace:\n%s\n%s", before, after)
	}
	if _, err := s.audit.Seal(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	run(exitOK, "verify", "--workspace", ws)

	// A counter that history does not explain must fail the import.
	if _, err := v1.Pool.Exec(ctx, `UPDATE ledgerforge.balances SET credit_balance = 501 WHERE balance_id = 'bln_vendor'`); err != nil {
		t.Fatal(err)
	}
	run(exitFailed, "import-v1", "--workspace", run(exitOK, "workspace", "create", "--name", "wrong"))
	if !strings.Contains(stderr.String(), "bln_vendor credits: v1 has 501, v2 has 500") {
		t.Errorf("stderr %s", &stderr)
	}
}
