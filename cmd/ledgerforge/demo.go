package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// demo fills a workspace with a fictional travel company whose agents pay suppliers and
// refund customers. Everything goes through the real services, so refusals, approvals and
// the audit trail are genuine; only the company is invented.
func (a *app) demo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	workspace := fs.String("workspace", "", "ID of an empty workspace; a new one is created without it")
	if _, err := a.parse(fs, args, 0); err != nil {
		return err
	}
	s, _, _, err := a.connect(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	if *workspace == "" {
		w, err := s.agents.CreateWorkspace(ctx, operator(""), "Demo: Harbor Travel", nil)
		if err != nil {
			return err
		}
		*workspace = w.ID
	}
	d := &seeder{ctx: ctx, s: s, op: operator(*workspace), run: time.Now().UTC().Format("0102-150405")}
	d.seed()
	if d.err != nil {
		return d.err
	}
	fmt.Fprintln(a.stderr, "Created a demo workspace. The company and its data are fictional.")
	fmt.Fprintln(a.stderr, "Key of the supplier payments agent, for trying the API or MCP:")
	fmt.Fprintln(a.stderr, "  "+d.agentKey)
	fmt.Fprintln(a.stderr, "Key of the finance desk, which approves larger payments. Do not give it to an agent:")
	fmt.Fprintln(a.stderr, "  "+d.approverKey)
	fmt.Fprintln(a.stdout, *workspace)
	return nil
}

// seeder stops at the first error, so seed reads as a story.
type seeder struct {
	ctx context.Context
	s   services
	op  domain.Actor
	run string // makes references unique per run
	n   int
	err error

	agentKey, approverKey string
}

func (d *seeder) seed() {
	finance := d.human("demo-finance", "Mara Lindqvist (demo)", domain.ScopeLedgerRead, domain.ScopeLedgerWrite,
		domain.ScopeTransfersRead, domain.ScopeTransfersWrite, domain.ScopeApprovalsRead, domain.ScopeApprovalsDecide)
	d.asset("USD", 2)
	d.asset("EUR", 2)
	d.asset("JPY", 0)

	operating := d.ledger("Operating", "Company funds")
	customers := d.ledger("Customers", "Money held for travellers")
	bank := d.account(operating, "USD", "Settlement bank", "bank-usd", domain.KindAsset, true)
	cash := d.account(operating, "USD", "Operating cash", "cash-usd", domain.KindAsset, false)
	hotels := d.account(operating, "USD", "Hotel payables", "hotels-usd", domain.KindLiability, false)
	airlines := d.account(operating, "USD", "Airline payables", "airlines-usd", domain.KindLiability, false)
	fees := d.account(operating, "USD", "Service fees", "fees-usd", domain.KindRevenue, false)
	reserve := d.account(customers, "USD", "Refund reserve", "refunds-usd", domain.KindLiability, false)
	wallets := d.account(customers, "USD", "Traveller wallets", "wallets-usd", domain.KindLiability, false)
	euBank := d.account(operating, "EUR", "Settlement bank (EUR)", "bank-eur", domain.KindAsset, true)
	euCash := d.account(operating, "EUR", "Operating cash (EUR)", "cash-eur", domain.KindAsset, false)
	jpBank := d.account(operating, "JPY", "Settlement bank (JPY)", "bank-jpy", domain.KindAsset, true)
	jpCash := d.account(operating, "JPY", "Operating cash (JPY)", "cash-jpy", domain.KindAsset, false)

	d.pay(finance, bank, cash, "USD", 48_000_000, "Opening funding", "")
	d.pay(finance, bank, reserve, "USD", 6_000_000, "Fund the refund reserve", "")
	d.pay(finance, euBank, euCash, "EUR", 9_500_000, "Opening funding", "")
	d.pay(finance, jpBank, jpCash, "JPY", 12_000_000, "Opening funding", "")

	limit := func(asset string, perTransfer, daily, approveAbove int64) domain.Rule {
		amount := func(n int64) *domain.Amount { v := domain.NewAmount(n); return &v }
		return domain.Rule{Asset: asset, MaxTransfer: amount(perTransfer), DailyLimit: amount(daily), ApprovalAbove: amount(approveAbove)}
	}
	treasury := d.agent("Treasury agent", nil, domain.PolicyDocument{
		Rules:         []domain.Rule{limit("USD", 5_000_000, 12_000_000, 2_500_000), limit("EUR", 2_000_000, 5_000_000, 1_000_000)},
		RequireIntent: true,
	})
	suppliers := d.agent("Supplier payments agent", &treasury, domain.PolicyDocument{
		Rules:          []domain.Rule{limit("USD", 2_000_000, 6_000_000, 500_000)},
		SourceAccounts: []string{cash}, DestinationAccounts: []string{hotels, airlines}, RequireIntent: true,
	})
	refunds := d.agent("Refunds agent", &treasury, domain.PolicyDocument{
		Rules:          []domain.Rule{limit("USD", 200_000, 1_000_000, 75_000)},
		SourceAccounts: []string{reserve}, DestinationAccounts: []string{wallets}, RequireIntent: true,
	})
	research := d.agent("Fare research agent", &treasury, domain.PolicyDocument{
		Rules:          []domain.Rule{limit("USD", 10_000, 50_000, 5_000)},
		SourceAccounts: []string{cash}, DestinationAccounts: []string{airlines}, RequireIntent: true,
	})

	for i, p := range []struct {
		to     string
		amount int64
		why    string
	}{
		{hotels, 184_250, "Invoice HT-2207, 6 nights, matches booking 55120"},
		{airlines, 412_900, "Ticket batch 1183, 9 passengers"},
		{hotels, 96_400, "Invoice HT-2211, 3 nights, matches booking 55134"},
		{airlines, 238_675, "Ticket batch 1184, 5 passengers"},
		{hotels, 321_000, "Invoice HT-2219, group booking 55160, deposit"},
	} {
		d.pay(suppliers, cash, p.to, "USD", p.amount, fmt.Sprintf("Supplier payment %d", i+1), p.why)
	}
	for i, amount := range []int64{12_900, 48_000, 7_450, 63_100} {
		d.pay(refunds, reserve, wallets, "USD", amount, fmt.Sprintf("Refund %d", i+1), "Cancelled inside the free cancellation window")
	}
	duplicate := d.pay(refunds, reserve, wallets, "USD", 31_500, "Refund 5", "Cancelled inside the free cancellation window")
	if d.err == nil {
		_, _, d.err = d.s.ledger.ReverseTransfer(d.ctx, finance, duplicate.ID, domain.ReverseTransfer{
			Reference: d.ref(), Description: "Refund 5 was issued twice",
		})
	}
	d.pay(finance, wallets, fees, "USD", 4_300, "Change fee, booking 55098", "")

	// One approval already decided, and several waiting in the inbox.
	approved := d.pay(suppliers, cash, hotels, "USD", 915_000, "Supplier payment 6", "Invoice HT-2230, conference block of 22 rooms")
	d.approve(finance, approved, "Checked against the signed contract")
	d.pay(suppliers, cash, airlines, "USD", 1_248_000, "Supplier payment 7", "Ticket batch 1190, charter deposit due today")
	d.pay(refunds, reserve, wallets, "USD", 142_000, "Refund 6", "Medical cancellation, documents received for booking 55071")
	d.pay(suppliers, cash, hotels, "USD", 640_000, "Supplier payment 8", "Invoice HT-2241, annual prepayment with 8% discount")

	hold := d.transfer(suppliers, domain.CreateTransfer{
		Mode: domain.ModeHold, Source: cash, Destination: airlines, Asset: "USD", Description: "Fare hold, booking 55177",
		Intent: &domain.Intent{Rationale: "Hold the fare until the traveller confirms"},
	}, 88_000)
	if d.err == nil && hold.Status != domain.StatusHeld {
		d.err = fmt.Errorf("demo: the fare hold ended as %s", hold.Status)
	}

	// Refusals: over the per-transfer limit, a destination that is not allowed, and no reason given.
	d.refused(suppliers, cash, hotels, 2_600_000, "Pay the full season in advance", domain.CodePolicyMaxTransfer)
	d.refused(refunds, reserve, fees, 20_000, "Move the remainder to fees", domain.CodePolicyAccountNotAllowed)
	d.refused(suppliers, cash, airlines, 50_000, "", domain.CodePolicyIntentRequired)

	d.pay(research, cash, airlines, "USD", 2_400, "Fare data", "Refresh fares for 14 routes")
	if d.err == nil {
		_, d.err = d.s.agents.FreezePrincipal(d.ctx, d.op, research.Principal.ID, "Unusual request pattern, under review")
	}
	d.agentKey = d.key(suppliers.Principal.ID)
	d.approverKey = d.key(d.approver("Finance desk"))
}

func (d *seeder) approver(name string) string {
	if d.err != nil {
		return ""
	}
	var p domain.Principal
	p, d.err = d.s.agents.CreatePrincipal(d.ctx, d.op, domain.CreatePrincipal{Kind: domain.PrincipalHuman, Name: name,
		Scopes: []string{domain.ScopeLedgerRead, domain.ScopeTransfersRead, domain.ScopeApprovalsRead, domain.ScopeApprovalsDecide}})
	return p.ID
}

func (d *seeder) key(principalID string) string {
	if d.err != nil {
		return ""
	}
	var k domain.APIKey
	k, d.err = d.s.agents.CreateKey(d.ctx, d.op, principalID, domain.CreateKey{Name: "demo"})
	return k.Secret
}

func (d *seeder) ref() string {
	d.n++
	return fmt.Sprintf("demo-%s-%03d", d.run, d.n)
}

func (d *seeder) human(id, name string, scopes ...string) (a domain.Actor) {
	if d.err == nil {
		a, d.err = d.s.agents.ActAsHuman(d.ctx, d.op, id, name, scopes)
	}
	return a
}

func (d *seeder) asset(code string, scale int) {
	if d.err == nil {
		_, d.err = d.s.ledger.PutAsset(d.ctx, d.op, code, scale)
	}
}

func (d *seeder) ledger(name, description string) string {
	var l domain.Ledger
	if d.err == nil {
		l, d.err = d.s.ledger.CreateLedger(d.ctx, d.op, domain.CreateLedger{Name: name, Description: description})
	}
	return l.ID
}

func (d *seeder) account(ledger, asset, name, code string, kind domain.AccountKind, unbounded bool) string {
	var a domain.Account
	if d.err == nil {
		a, d.err = d.s.ledger.CreateAccount(d.ctx, d.op, domain.CreateAccount{
			LedgerID: ledger, Asset: asset, Name: name, Code: code, Kind: kind, Unbounded: unbounded,
		})
	}
	return a.ID
}

func (d *seeder) agent(name string, parent *domain.Actor, policy domain.PolicyDocument) domain.Actor {
	in := domain.CreatePrincipal{Kind: domain.PrincipalAgent, Name: name, Policy: &policy, Scopes: []string{
		domain.ScopeLedgerRead, domain.ScopeTransfersRead, domain.ScopeTransfersWrite, domain.ScopeApprovalsRead,
	}}
	if parent != nil {
		in.ParentID = parent.Principal.ID
	}
	var p domain.Principal
	if d.err == nil {
		p, d.err = d.s.agents.CreatePrincipal(d.ctx, d.op, in)
	}
	return domain.Actor{WorkspaceID: d.op.WorkspaceID, Principal: p}
}

func (d *seeder) transfer(who domain.Actor, in domain.CreateTransfer, amount int64) (t domain.Transfer) {
	if d.err != nil {
		return t
	}
	v := domain.NewAmount(amount)
	in.Reference, in.Amount = d.ref(), &v
	t, _, d.err = d.s.ledger.CreateTransfer(d.ctx, who, in)
	if d.err != nil {
		d.err = fmt.Errorf("demo: %s: %w", in.Description, d.err)
	}
	return t
}

func (d *seeder) pay(who domain.Actor, from, to, asset string, amount int64, description, why string) domain.Transfer {
	in := domain.CreateTransfer{Source: from, Destination: to, Asset: asset, Description: description}
	if why != "" {
		in.Intent = &domain.Intent{Rationale: why}
	}
	return d.transfer(who, in, amount)
}

// refused checks that the ledger says no for the expected reason.
func (d *seeder) refused(who domain.Actor, from, to string, amount int64, why string, want domain.Code) {
	if d.err != nil {
		return
	}
	d.pay(who, from, to, "USD", amount, "Refused payment", why)
	if domain.IsCode(d.err, want) {
		d.err = nil
	} else {
		d.err = fmt.Errorf("demo: expected %s, got %v", want, d.err)
	}
}

func (d *seeder) approve(who domain.Actor, t domain.Transfer, reason string) {
	if d.err != nil {
		return
	}
	page, err := d.s.agents.ListApprovals(d.ctx, who, domain.ApprovalFilter{Status: domain.ApprovalPending})
	if err != nil {
		d.err = err
		return
	}
	for _, ap := range page.Data {
		if ap.TransferID == t.ID {
			_, d.err = d.s.agents.DecideApproval(d.ctx, who, ap.ID, domain.DecideApproval{Approve: true, Reason: reason})
			return
		}
	}
	d.err = fmt.Errorf("demo: transfer %s is %s, with no pending approval", t.ID, t.Status)
}
