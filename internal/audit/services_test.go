package audit_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/audit"
	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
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
	_, err = agents.PutPolicy(ctx, op, bot.ID(), short)
	ok(err)
	ok(agents.DeletePolicy(ctx, op, child.ID()))
	_, err = agents.PutPolicy(ctx, op, child.ID(), short)
	ok(err)
	ok(agents.DeletePolicy(ctx, op, hurried.ID()))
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
