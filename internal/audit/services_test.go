package audit_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/audit"
	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
	"github.com/devaccuracy/ledgerforge/v2/internal/webhook"
)

// Verify knows how the services write, so every path through the real ones must be clean.
func TestRealServicesGiveNoFindings(t *testing.T) {
	ctx, db := context.Background(), storetest.New(t)
	agents := policy.New(db)
	money := ledger.New(db, agents)
	agents.UseSettler(money)
	auditor := audit.New(db, nil)

	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(err error) {
		t.Helper()
		if e := (*domain.Error)(nil); !errors.As(err, &e) {
			t.Fatalf("want a refusal, got %v", err)
		}
	}
	amount := func(n int64) *domain.Amount { return new(domain.NewAmount(n)) }
	ago := func(d time.Duration) *time.Time { return new(time.Now().Add(-d)) }

	w, err := agents.CreateWorkspace(ctx, domain.Actor{Operator: true}, "Test", domain.Metadata{"n": 1.5})
	ok(err)
	op := domain.Actor{Operator: true, WorkspaceID: w.ID}
	_, err = money.PutAsset(ctx, op, "USD", 2)
	ok(err)
	l, err := money.CreateLedger(ctx, op, domain.CreateLedger{Name: "Main"})
	ok(err)
	account := func(code string, unbounded bool) domain.Account {
		a, err := money.CreateAccount(ctx, op, domain.CreateAccount{LedgerID: l.ID, Asset: "USD", Name: code, Code: code, Unbounded: unbounded,
			Metadata: domain.Metadata{"tags": []any{"a", 12345678901234567}, "empty": map[string]any{}}})
		ok(err)
		return a
	}
	bank, cash, shop := account("bank", true), account("cash", false), account("shop", false)

	human := func(id, name string, scopes ...string) domain.Actor {
		a, err := agents.ActAsHuman(ctx, op, id, name, scopes)
		ok(err)
		return a
	}
	human("ann", "Ann", domain.ScopeTransfersWrite)
	ann := human("ann", "Ann Lee", domain.ScopeLedgerRead, domain.ScopeTransfersRead, domain.ScopeTransfersWrite)
	ben := human("ben", "Ben", domain.ScopeApprovalsRead, domain.ScopeApprovalsDecide)
	agent := func(parent string, doc *domain.PolicyDocument) domain.Actor {
		p, err := agents.CreatePrincipal(ctx, op, domain.CreatePrincipal{Kind: domain.PrincipalAgent, Name: "bot", ParentID: parent,
			Scopes: []string{domain.ScopeTransfersRead, domain.ScopeTransfersWrite}, Policy: doc})
		ok(err)
		return domain.Actor{WorkspaceID: w.ID, Principal: p}
	}
	doc := domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD", MaxTransfer: amount(500), DailyLimit: amount(100_000), ApprovalAbove: amount(100)}}}
	bot := agent("", &doc)
	child := agent(bot.ID(), &doc)

	in := func(src, dst domain.Account, n int64) domain.CreateTransfer {
		return domain.CreateTransfer{Reference: store.NewID("ref"), Source: src.ID, Destination: dst.ID, Asset: "USD", Amount: amount(n),
			Metadata: domain.Metadata{"big": 98765432109876543, "none": nil}, Intent: &domain.Intent{Rationale: "test <&> é"}}
	}
	create := func(a domain.Actor, c domain.CreateTransfer) domain.Transfer {
		t.Helper()
		tr, _, err := money.CreateTransfer(ctx, a, c)
		ok(err)
		return tr
	}
	hold := func(a domain.Actor, n int64) domain.Transfer {
		c := in(cash, shop, n)
		c.Mode = domain.ModeHold
		return create(a, c)
	}
	create(ann, in(bank, cash, 100_000))

	// Posting, also backdated and with several legs; reversing in parts.
	past := in(cash, shop, 70)
	past.EffectiveAt = ago(48 * time.Hour)
	create(ann, past)
	split := domain.CreateTransfer{Reference: "split", Legs: []domain.LegInput{
		{Source: cash.ID, Destination: shop.ID, Asset: "USD", Amount: domain.NewAmount(30)},
		{Source: cash.ID, Destination: bank.ID, Asset: "USD", Amount: domain.NewAmount(20)},
	}}
	legs := create(ann, split)
	_, _, err = money.ReverseTransfer(ctx, ann, legs.ID, domain.ReverseTransfer{Reference: "back1", Legs: []domain.LegAmount{{Leg: 1, Amount: domain.NewAmount(5)}}})
	ok(err)
	_, _, err = money.ReverseTransfer(ctx, ann, legs.ID, domain.ReverseTransfer{Reference: "back2"})
	ok(err)
	_, err = money.CreateBatch(ctx, ann, []domain.CreateTransfer{in(cash, shop, 1), in(cash, shop, 2)})
	ok(err)

	// Holds: captured in parts, captured at once, released, released after a capture, left open.
	capture := func(id, ref string, n int64, open bool) {
		t.Helper()
		_, err := money.CaptureTransfer(ctx, ann, id, domain.CaptureTransfer{Reference: ref, Legs: []domain.LegAmount{{Amount: domain.NewAmount(n)}}, KeepOpen: open})
		ok(err)
	}
	parts := hold(ann, 90)
	capture(parts.ID, "1", 20, true)
	capture(parts.ID, "2", 30, true)
	capture(parts.ID, "3", 40, false)
	capture(hold(ann, 90).ID, "1", 50, false)
	_, err = money.ReleaseTransfer(ctx, ann, hold(ann, 60).ID)
	ok(err)
	half := hold(bot, 80)
	capture(half.ID, "1", 25, true)
	_, err = money.ReleaseTransfer(ctx, bot, half.ID)
	ok(err)
	capture(hold(ann, 50).ID, "1", 10, true)

	// Refusals, and approvals that end every way.
	_, _, err = money.CreateTransfer(ctx, child, in(cash, shop, 501))
	refused(err)
	_, _, err = money.CreateTransfer(ctx, op, in(cash, shop, 5))
	refused(err)
	_, _, err = money.CreateTransfer(ctx, ann, in(cash, shop, 10_000_000))
	refused(err)
	decide := func(tr domain.Transfer, approve bool) {
		t.Helper()
		page, err := agents.ListApprovals(ctx, ben, domain.ApprovalFilter{Status: domain.ApprovalPending})
		ok(err)
		for _, a := range page.Data {
			if a.TransferID == tr.ID {
				_, err = agents.DecideApproval(ctx, ben, a.ID, domain.DecideApproval{Approve: approve, Reason: "because"})
				ok(err)
				return
			}
		}
		t.Fatalf("%s has no approval", tr.ID)
	}
	decide(create(child, in(cash, shop, 200)), true)
	backdated := in(cash, shop, 210)
	backdated.EffectiveAt = ago(72 * time.Hour)
	decide(create(bot, backdated), true)
	decide(create(bot, in(cash, shop, 220)), false)
	bigHold := hold(bot, 230)
	decide(bigHold, true)
	capture(bigHold.ID, "1", 100, false)
	_, err = money.ReleaseTransfer(ctx, bot, create(bot, in(cash, shop, 240)).ID)
	ok(err)
	create(bot, in(cash, shop, 250)) // stays pending

	// The worker: scheduled transfers that post, fail and wait, expired holds and approvals.
	due := func(a domain.Actor, n int64) domain.CreateTransfer {
		c := in(cash, shop, n)
		c.ExecuteAt = new(time.Now().Add(300 * time.Millisecond))
		return c
	}
	create(ann, due(ann, 5))
	create(ann, due(ann, 10_000_000))
	create(bot, due(bot, 150))
	create(bot, due(bot, 499))
	later := due(ann, 6)
	later.ExecuteAt = new(time.Now().Add(time.Hour))
	create(ann, later)
	canceled := due(ann, 7)
	canceled.ExecuteAt = later.ExecuteAt
	_, err = money.ReleaseTransfer(ctx, ann, create(ann, canceled).ID)
	ok(err)
	for _, a := range []domain.Actor{ann, bot} {
		c := in(cash, shop, 90)
		c.Mode, c.ExpiresAt = domain.ModeHold, new(time.Now().Add(300*time.Millisecond))
		create(a, c)
	}
	short := doc
	short.Rules = []domain.Rule{{Asset: "USD", ApprovalAbove: amount(10), ApprovalTTLSeconds: new(int64(60))}}
	hurried := agent("", &short)
	create(hurried, in(cash, shop, 11))
	time.Sleep(400 * time.Millisecond)
	for {
		n, err := money.RunDue(ctx, 100)
		ok(err)
		if n == 0 {
			break
		}
	}

	// Accounts, principals, keys, policies and the halt.
	_, err = money.UpdateAccount(ctx, op, shop.ID, domain.UpdateAccount{Name: new("Shop"), Floor: amount(-50), Metadata: domain.Metadata{"empty": nil, "x": "y"}})
	ok(err)
	_, err = money.UpdateAccount(ctx, op, bank.ID, domain.UpdateAccount{Status: new(domain.AccountFrozen)})
	ok(err)
	_, err = agents.PutPolicy(ctx, op, bot.ID(), short, nil)
	ok(err)
	_, err = agents.PutPolicy(ctx, op, child.ID(), short, nil)
	ok(err)
	ok(agents.DeletePolicy(ctx, op, child.ID(), nil))
	again, err := agents.PutPolicy(ctx, op, child.ID(), short, nil)
	ok(err)
	if again.Version != 3 {
		t.Errorf("version %d after create, change, delete and create, want 3", again.Version)
	}
	ok(agents.DeletePolicy(ctx, op, hurried.ID(), nil))
	hooks := webhook.New(db, webhook.Options{})
	endpoint, err := hooks.CreateEndpoint(ctx, op, domain.CreateWebhook{URL: "https://example.com/token"})
	ok(err)
	_, err = hooks.SetEndpointEnabled(ctx, op, endpoint.ID, false)
	ok(err)
	key, err := agents.CreateKey(ctx, op, bot.ID(), domain.CreateKey{Name: "k", ExpiresAt: new(time.Now().Add(time.Hour))})
	ok(err)
	_, err = agents.Authenticate(ctx, key.Secret)
	ok(err)
	_, err = agents.RevokeKey(ctx, op, key.ID)
	ok(err)
	_, err = agents.CreateKey(ctx, op, child.ID(), domain.CreateKey{Name: "k2"})
	ok(err)
	_, err = agents.FreezePrincipal(ctx, op, bot.ID(), "odd")
	ok(err)
	_, err = agents.UnfreezePrincipal(ctx, op, bot.ID())
	ok(err)
	_, err = agents.FreezePrincipal(ctx, op, hurried.ID(), "still odd")
	ok(err)
	_, err = agents.RevokePrincipal(ctx, op, child.ID())
	ok(err)

	check := func(when string) {
		t.Helper()
		for {
			n, err := auditor.Seal(ctx, 7)
			ok(err)
			if n == 0 {
				break
			}
		}
		r, err := auditor.Verify(ctx, op, nil)
		ok(err)
		if !r.OK {
			for _, f := range r.Findings {
				t.Errorf("%s: %+v", when, f)
			}
		}
	}
	check("after everything")
	_, err = agents.HaltWorkspace(ctx, op, "drill")
	ok(err)
	_, _, err = money.CreateTransfer(ctx, bot, in(cash, shop, 5))
	refused(err)
	check("halted")
	_, err = agents.ResumeWorkspace(ctx, op)
	ok(err)
	check("resumed")

	auditor = audit.New(db, nil) // nothing below may depend on what the first one remembers
	check("restarted")

	statuses := map[string]bool{}
	page, err := money.ListTransfers(ctx, ann, domain.TransferFilter{ListOptions: domain.ListOptions{Limit: 100}})
	ok(err)
	for _, tr := range page.Data {
		statuses[string(tr.Status)] = true
	}
	for _, s := range []string{"scheduled", "awaiting_approval", "held", "posted", "released", "expired", "rejected", "failed"} {
		if !statuses[s] {
			t.Errorf("no transfer ended %s", s)
		}
	}
}

// Everything here was once possible without Verify noticing. Each change is undone before the next.
func TestTamperingWithRealData(t *testing.T) {
	ctx, db := context.Background(), storetest.New(t)
	agents := policy.New(db)
	money := ledger.New(db, agents)
	agents.UseSettler(money)
	hooks := webhook.New(db, webhook.Options{})
	auditor := audit.New(db, nil)
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	w, err := agents.CreateWorkspace(ctx, domain.Actor{Operator: true}, "Test", nil)
	ok(err)
	op := domain.Actor{Operator: true, WorkspaceID: w.ID}
	_, err = money.PutAsset(ctx, op, "USD", 2)
	ok(err)
	l, err := money.CreateLedger(ctx, op, domain.CreateLedger{Name: "Main"})
	ok(err)
	var accounts []string
	for _, code := range []string{"bank", "shop", "fees"} {
		a, err := money.CreateAccount(ctx, op, domain.CreateAccount{LedgerID: l.ID, Asset: "USD", Name: code, Code: code, Unbounded: code == "bank"})
		ok(err)
		accounts = append(accounts, a.ID)
	}
	amount := func(n int64) *domain.Amount { return new(domain.NewAmount(n)) }
	doc := domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD", DailyLimit: amount(100_000), ApprovalAbove: amount(100)}}}
	p, err := agents.CreatePrincipal(ctx, op, domain.CreatePrincipal{Kind: domain.PrincipalAgent, Name: "bot",
		Scopes: []string{domain.ScopeTransfersRead, domain.ScopeTransfersWrite}, Policy: &doc})
	ok(err)
	bot := domain.Actor{WorkspaceID: w.ID, Principal: p}
	ben, err := agents.ActAsHuman(ctx, op, "ben", "Ben", []string{domain.ScopeApprovalsRead, domain.ScopeApprovalsDecide})
	ok(err)
	keys := make([]domain.APIKey, 2)
	for i := range keys {
		keys[i], err = agents.CreateKey(ctx, op, p.ID, domain.CreateKey{Name: "k"})
		ok(err)
	}
	_, err = hooks.CreateEndpoint(ctx, op, domain.CreateWebhook{URL: "https://example.com/token", EventTypes: []string{"transfer.posted"}})
	ok(err)

	leg := func(to string, n int64) domain.LegInput {
		return domain.LegInput{Source: accounts[0], Destination: to, Asset: "USD", Amount: domain.NewAmount(n)}
	}
	hold, _, err := money.CreateTransfer(ctx, bot, domain.CreateTransfer{Reference: "hold", Mode: domain.ModeHold, Legs: []domain.LegInput{leg(accounts[1], 40), leg(accounts[2], 40)}})
	ok(err)
	for i := range 2 {
		_, err = money.CaptureTransfer(ctx, bot, hold.ID, domain.CaptureTransfer{Reference: []string{"first", "second"}[i], KeepOpen: i == 0, Legs: []domain.LegAmount{{Leg: i, Amount: domain.NewAmount(30)}}})
		ok(err)
	}
	waiting, _, err := money.CreateTransfer(ctx, bot, domain.CreateTransfer{Reference: "big", Legs: []domain.LegInput{leg(accounts[1], 200)}})
	ok(err)
	_, err = agents.DecideApproval(ctx, ben, waiting.ApprovalID, domain.DecideApproval{Approve: true})
	ok(err)
	for {
		n, err := auditor.Seal(ctx, 0)
		ok(err)
		if n == 0 {
			break
		}
	}
	verify := func() []domain.Finding {
		t.Helper()
		r, err := auditor.Verify(ctx, op, nil)
		ok(err)
		return r.Findings
	}
	if f := verify(); len(f) > 0 {
		t.Fatalf("before tampering: %+v", f)
	}

	raw := func(statements ...string) {
		t.Helper()
		ok(pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
			for _, sql := range append([]string{`SET LOCAL session_replication_role = replica`}, statements...) {
				if tag, err := tx.Exec(ctx, sql); err != nil || tag.Update() && tag.RowsAffected() == 0 {
					return fmt.Errorf("%s: %v %w", sql, tag, err)
				}
			}
			return nil
		}))
	}
	for _, c := range []struct{ name, table, sql, kind string }{
		{"key secret replaced", "api_keys", `UPDATE lf.api_keys SET secret_hash = (SELECT secret_hash FROM lf.api_keys WHERE id = '` + keys[1].ID + `') WHERE id = '` + keys[0].ID + `'`, "key_event"},
		{"capture reference deleted", "captures", `DELETE FROM lf.captures WHERE reference = 'first'`, "capture"},
		{"capture reference changed", "captures", `UPDATE lf.captures SET reference = 'x' WHERE reference = 'first'`, "capture"},
		{"capture reference invented", "captures", `INSERT INTO lf.captures SELECT workspace_id, transfer_id, 'third', fingerprint, created_at FROM lf.captures LIMIT 1`, "capture"},
		{"capture of a missing transfer", "captures", `INSERT INTO lf.captures SELECT workspace_id, 'trf_none', 'third', fingerprint, created_at FROM lf.captures LIMIT 1`, "capture"},
		{"asset scale", "assets", `UPDATE lf.assets SET scale = 0`, "asset_event"},
		{"asset invented", "assets", `INSERT INTO lf.assets SELECT workspace_id, 'EUR', scale, created_at FROM lf.assets`, "asset_event"},
		{"ledger renamed", "ledgers", `UPDATE lf.ledgers SET name = 'x'`, "ledger_event"},
		{"workspace renamed", "workspaces", `UPDATE lf.workspaces SET name = 'x'`, "workspace_event"},
		{"endpoint URL", "webhook_endpoints", `UPDATE lf.webhook_endpoints SET url = 'https://example.com/other'`, "webhook_event"},
		{"endpoint secret", "webhook_endpoints", `UPDATE lf.webhook_endpoints SET secret = 'whsec_x'`, "webhook_event"},
		{"endpoint types", "webhook_endpoints", `UPDATE lf.webhook_endpoints SET event_types = '{}'`, "webhook_event"},
		{"endpoint disabled", "webhook_endpoints", `UPDATE lf.webhook_endpoints SET enabled = false`, "webhook_event"},
		{"endpoint deleted", "webhook_endpoints", `DELETE FROM lf.webhook_endpoints`, "webhook_event"},
		{"capture times swapped between legs", "entries", `UPDATE lf.entries e SET effective_at = (SELECT max(effective_at) FROM lf.entries o WHERE o.transfer_id = e.transfer_id AND o.bucket = 'posted' AND o.leg_no = 1 - e.leg_no)
			WHERE transfer_id = '` + hold.ID + `' AND bucket = 'posted'`, "entry_time"},
		{"approved posting moved to the request", "entries", `UPDATE lf.entries e SET effective_at = t.effective_at FROM lf.transfers t WHERE t.id = e.transfer_id AND t.reference = 'big'`, "entry_time"},
		{"budget reset", "policy_usage", `UPDATE lf.policy_usage SET used = 0, transfers = 0`, "budget"},
		{"budget count", "policy_usage", `UPDATE lf.policy_usage SET transfers = 0 WHERE window_kind = 'hour'`, "budget"},
		{"budget window deleted", "policy_usage", `DELETE FROM lf.policy_usage WHERE window_kind = 'day'`, "budget"},
		{"charge lowered", "admission_charges", `UPDATE lf.admission_charges SET amount = amount - 1`, "charge"},
		{"charge released", "admission_charges", `UPDATE lf.admission_charges SET released = released + 1`, "charge"},
	} {
		raw(`CREATE TABLE public.saved AS SELECT * FROM lf.`+c.table, c.sql)
		found := verify()
		if !slices.ContainsFunc(found, func(f domain.Finding) bool { return f.Kind == c.kind }) {
			t.Errorf("%s: no %s finding: %+v", c.name, c.kind, found)
		}
		for _, f := range found {
			if strings.Contains(f.Expected+f.Actual+f.Message, "whsec_") || strings.Contains(f.Expected+f.Actual+f.Message, "example.com") {
				t.Errorf("%s: a finding reveals a secret: %+v", c.name, f)
			}
		}
		raw(`DELETE FROM lf.`+c.table, `INSERT INTO lf.`+c.table+` OVERRIDING SYSTEM VALUE SELECT * FROM public.saved`, `DROP TABLE public.saved`)
	}
	if f := verify(); len(f) > 0 {
		t.Fatalf("after restoring: %+v", f)
	}
	var leaked int
	ok(db.Pool.QueryRow(ctx, `SELECT count(*) FROM lf.events e WHERE payload::text LIKE '%whsec_%' OR payload::text LIKE '%/token%'
		OR EXISTS (SELECT 1 FROM lf.api_keys k WHERE payload::text LIKE '%' || encode(k.secret_hash, 'hex') || '%')`).Scan(&leaked))
	if leaked > 0 {
		t.Errorf("%d events reveal a secret", leaked)
	}
}
