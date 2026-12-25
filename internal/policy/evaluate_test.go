package policy

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

var testNow = time.Date(2026, 3, 14, 15, 9, 26, 0, time.UTC)

func amt(n int64) *domain.Amount { a := domain.NewAmount(n); return &a }
func num(n int64) *int64         { return &n }

func leg(amount int64) domain.Leg {
	return domain.Leg{Source: "acc_s", Destination: "acc_d", Asset: "USD", Amount: domain.NewAmount(amount)}
}

func usd(change func(*domain.Rule)) domain.PolicyDocument {
	r := domain.Rule{Asset: "USD"}
	if change != nil {
		change(&r)
	}
	return domain.PolicyDocument{Rules: []domain.Rule{r}}
}

func at(id string, kind domain.PrincipalKind, doc *domain.PolicyDocument) node {
	n := node{Principal: domain.Principal{ID: id, Kind: kind, Status: domain.PrincipalActive}}
	if doc != nil {
		n.Policy = &domain.Policy{PrincipalID: id, Version: 1, Document: *doc}
	}
	return n
}

func with(doc domain.PolicyDocument, change func(*domain.PolicyDocument)) domain.PolicyDocument {
	change(&doc)
	return doc
}

func TestEvaluate(t *testing.T) {
	open := usd(nil)
	agent, service := domain.PrincipalAgent, domain.PrincipalService
	path := func(docs ...domain.PolicyDocument) []node {
		var out []node
		for i := range docs {
			out = append(out, at(fmt.Sprintf("p%d", i), agent, &docs[i]))
		}
		return out
	}
	status := func(p []node, i int, s domain.PrincipalStatus) []node {
		p[i].Principal.Status = s
		return p
	}
	halted := domain.Workspace{HaltedAt: &testNow, HaltedBy: "prn_h", HaltReason: "incident"}
	usage := func(id, window string, used, count int64) map[usageKey]usageValue {
		return map[usageKey]usageValue{{id, "USD", window}: {domain.NewAmount(used), count}}
	}
	d := func(kv ...any) map[string]any {
		out := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	tests := []struct {
		name    string
		in      evaluation
		code    domain.Code // empty means allowed
		details map[string]any
	}{
		{"allowed", evaluation{Path: path(open)}, "", nil},
		{"halt comes first", evaluation{Workspace: halted, Path: status(path(open), 0, domain.PrincipalFrozen)}, domain.CodePolicyWorkspaceHalted, d("halted_by", "prn_h", "reason", "incident")},
		{"halt stops operators", evaluation{Workspace: halted, Operator: true}, domain.CodePolicyWorkspaceHalted, nil},
		{"operator bypasses policy", evaluation{Operator: true, Path: path(domain.PolicyDocument{DenyAll: true})}, "", nil},
		{"own freeze", evaluation{Path: status(path(open, open), 1, domain.PrincipalFrozen)}, domain.CodePolicyFrozen, d("principal_id", "p1")},
		{"inherited freeze", evaluation{Path: status(path(open, open), 0, domain.PrincipalFrozen)}, domain.CodePolicyFrozen, d("principal_id", "p0")},
		{"root-most freeze reported", evaluation{Path: status(status(path(open, open), 0, domain.PrincipalFrozen), 1, domain.PrincipalFrozen)}, domain.CodePolicyFrozen, d("principal_id", "p0")},
		{"revoked ancestor", evaluation{Path: status(path(open, open), 0, domain.PrincipalRevoked)}, domain.CodePolicyDenied, d("principal_id", "p0", "rule", "revoked")},
		{"freeze before deny_all", evaluation{Path: status(path(domain.PolicyDocument{DenyAll: true}, open), 1, domain.PrincipalFrozen)}, domain.CodePolicyFrozen, nil},
		{"agent without policy", evaluation{Path: []node{at("a", agent, nil)}}, domain.CodePolicyDenied, d("principal_id", "a", "rule", "policy_required")},
		{"agent inherits a policy", evaluation{Path: []node{at("a", agent, &open), at("b", agent, nil)}}, "", nil},
		{"agent below a service without policy", evaluation{Path: []node{at("s", service, nil), at("a", agent, nil)}}, domain.CodePolicyDenied, d("principal_id", "a")},
		{"service without policy", evaluation{Path: []node{at("s", service, nil)}}, "", nil},
		{"service below an agent without policy", evaluation{Path: []node{at("a", agent, nil), at("s", service, nil)}}, domain.CodePolicyDenied, d("principal_id", "a")},
		{"own policy cannot outrank an agent without one", evaluation{Path: []node{at("a", agent, nil), at("b", agent, &open)}}, domain.CodePolicyDenied, d("principal_id", "a")},
		{"service with a policy is bound", evaluation{Path: []node{at("s", service, &domain.PolicyDocument{DenyAll: true})}}, domain.CodePolicyDenied, d("rule", "deny_all")},
		{"deny_all above", evaluation{Path: path(domain.PolicyDocument{DenyAll: true}, open)}, domain.CodePolicyDenied, d("principal_id", "p0", "rule", "deny_all")},
		{"intent missing", evaluation{Path: path(with(open, func(p *domain.PolicyDocument) { p.RequireIntent = true }))}, domain.CodePolicyIntentRequired, d("rule", "require_intent")},
		{"blank rationale", evaluation{Intent: &domain.Intent{Rationale: " \n", TaskID: "t"}, Path: path(with(open, func(p *domain.PolicyDocument) { p.RequireIntent = true }))}, domain.CodePolicyIntentRequired, nil},
		{"intent given", evaluation{Intent: &domain.Intent{Rationale: "pay"}, Path: path(with(open, func(p *domain.PolicyDocument) { p.RequireIntent = true }))}, "", nil},
		{"intent before asset", evaluation{Path: path(domain.PolicyDocument{RequireIntent: true, Rules: []domain.Rule{{Asset: "EUR"}}})}, domain.CodePolicyIntentRequired, nil},
		{"asset missing above", evaluation{Path: path(domain.PolicyDocument{Rules: []domain.Rule{{Asset: "EUR"}}}, open)}, domain.CodePolicyAssetNotAllowed, d("principal_id", "p0", "asset", "USD", "requested", "100")},
		{"source account", evaluation{Path: path(with(open, func(p *domain.PolicyDocument) { p.SourceAccounts = []string{"acc_x"} }))}, domain.CodePolicyAccountNotAllowed, d("rule", "source_accounts", "account_id", "acc_s")},
		{"destination account", evaluation{Path: path(with(open, func(p *domain.PolicyDocument) { p.DestinationAccounts = []string{"acc_s"} }))}, domain.CodePolicyAccountNotAllowed, d("rule", "destination_accounts", "account_id", "acc_d")},
		{"source ledger", evaluation{Path: path(with(open, func(p *domain.PolicyDocument) { p.SourceLedgers = []string{"led_x"} }))}, domain.CodePolicyAccountNotAllowed, d("rule", "source_ledgers")},
		{"ledger is an alternative to accounts", evaluation{Path: path(with(open, func(p *domain.PolicyDocument) {
			p.SourceAccounts, p.SourceLedgers = []string{"acc_x"}, []string{"led_s"}
		}))}, "", nil},
		{"unknown ledger never matches", evaluation{Legs: []domain.Leg{{Source: "acc_q", Destination: "acc_d", Asset: "USD", Amount: domain.NewAmount(1)}},
			Path: path(with(open, func(p *domain.PolicyDocument) { p.SourceLedgers = []string{""} }))}, domain.CodePolicyAccountNotAllowed, nil},
		{"max transfer reached exactly", evaluation{Path: path(usd(func(r *domain.Rule) { r.MaxTransfer = amt(100) }))}, "", nil},
		{"max transfer", evaluation{Path: path(usd(func(r *domain.Rule) { r.MaxTransfer = amt(99) }))}, domain.CodePolicyMaxTransfer, d("rule", "max_transfer", "limit", "99", "used", "0", "requested", "100", "remaining", "99")},
		{"splitting gains nothing", evaluation{Legs: []domain.Leg{leg(60), leg(60)}, Path: path(usd(func(r *domain.Rule) { r.MaxTransfer = amt(100) }))}, domain.CodePolicyMaxTransfer, d("requested", "120")},
		{"zero is a real limit", evaluation{Path: path(usd(func(r *domain.Rule) { r.MaxTransfer = amt(0) }))}, domain.CodePolicyMaxTransfer, nil},
		{"hourly exact", evaluation{Usage: usage("p0", "hour", 400, 1), Path: path(usd(func(r *domain.Rule) { r.HourlyLimit = amt(500) }))}, "", nil},
		{"hourly", evaluation{Usage: usage("p0", "hour", 401, 1), Path: path(usd(func(r *domain.Rule) { r.HourlyLimit = amt(500) }))}, domain.CodePolicyHourlyLimit,
			d("principal_id", "p0", "rule", "hourly_limit", "asset", "USD", "limit", "500", "used", "401", "requested", "100", "remaining", "99", "resets_at", "2026-03-14T16:00:00Z")},
		{"daily of the parent", evaluation{Usage: usage("p0", "day", 450, 1), Path: path(usd(func(r *domain.Rule) { r.DailyLimit = amt(500) }), open)}, domain.CodePolicyDailyLimit, d("principal_id", "p0", "remaining", "50", "resets_at", "2026-03-15T00:00:00Z")},
		{"lifetime, already overspent", evaluation{Usage: usage("p0", "lifetime", 900, 1), Path: path(usd(func(r *domain.Rule) { r.LifetimeLimit = amt(500) }))}, domain.CodePolicyLifetimeLimit, d("remaining", "0", "used", "900")},
		{"max transfer before windows", evaluation{Path: path(usd(func(r *domain.Rule) { r.MaxTransfer, r.HourlyLimit = amt(1), amt(1) }))}, domain.CodePolicyMaxTransfer, nil},
		{"root-most limit reported", evaluation{Path: path(usd(func(r *domain.Rule) { r.DailyLimit = amt(50) }), usd(func(r *domain.Rule) { r.HourlyLimit = amt(10) }))}, domain.CodePolicyDailyLimit, d("principal_id", "p0")},
		{"velocity hour", evaluation{Usage: usage("p0", "hour", 0, 3), Path: path(usd(func(r *domain.Rule) { r.MaxTransfersPerHour = num(3) }))}, domain.CodePolicyVelocity, d("rule", "max_transfers_per_hour", "limit", int64(3), "used", int64(3), "remaining", int64(0))},
		{"velocity day", evaluation{Usage: usage("p0", "day", 0, 3), Path: path(usd(func(r *domain.Rule) { r.MaxTransfersPerDay = num(3) }))}, domain.CodePolicyVelocity, d("rule", "max_transfers_per_day")},
		{"velocity room left", evaluation{Usage: usage("p0", "day", 0, 2), Path: path(usd(func(r *domain.Rule) { r.MaxTransfersPerDay = num(3) }))}, "", nil},
		{"approval exactly at the threshold", evaluation{Path: path(usd(func(r *domain.Rule) { r.ApprovalAbove = amt(100) }))}, "", nil},
		{"approval", evaluation{Path: path(usd(func(r *domain.Rule) { r.ApprovalAbove, r.ApprovalTTLSeconds = amt(99), num(7200) }), usd(func(r *domain.Rule) { r.ApprovalTTLSeconds = num(60) }))},
			"approval_required", d("principal_id", "p0", "limit", "99", "approval_ttl_seconds", int64(60))},
		{"approval lifetime defaults to a day", evaluation{Path: path(usd(func(r *domain.Rule) { r.ApprovalAbove = amt(1) }))}, "approval_required", d("approval_ttl_seconds", int64(86400))},
		{"a limit beats approval", evaluation{Path: path(usd(func(r *domain.Rule) { r.ApprovalAbove, r.HourlyLimit = amt(1), amt(1) }))}, domain.CodePolicyHourlyLimit, nil},
		{"recheck ignores budget, intent and threshold", evaluation{Recheck: true, Path: path(with(usd(func(r *domain.Rule) {
			r.HourlyLimit, r.MaxTransfersPerDay, r.ApprovalAbove = amt(0), num(0), amt(0)
		}), func(p *domain.PolicyDocument) { p.RequireIntent = true }))}, "", nil},
		{"recheck keeps max transfer", evaluation{Recheck: true, Path: path(usd(func(r *domain.Rule) { r.MaxTransfer = amt(1) }))}, domain.CodePolicyMaxTransfer, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			in.Now = testNow
			if in.Legs == nil {
				in.Legs = []domain.Leg{leg(100)}
			}
			in.Ledgers = map[string]string{"acc_s": "led_s", "acc_d": "led_d"}
			out := evaluate(in)
			want := domain.DecisionDenied
			switch tt.code {
			case "":
				want = domain.DecisionAllowed
			case "approval_required":
				want = domain.DecisionApprovalRequired
			}
			if out.Decision != want || out.Code != tt.code {
				t.Fatalf("got %s %q (%s), want %s %q", out.Decision, out.Code, out.Message, want, tt.code)
			}
			for k, v := range tt.details {
				if out.Details[k] != v {
					t.Errorf("details[%s] = %v (%T), want %v", k, out.Details[k], out.Details[k], v)
				}
			}
		})
	}
}

// strictness orders outcomes. Narrowing may only raise it.
func strictness(d domain.Decision) int {
	return slices.Index([]domain.Decision{domain.DecisionAllowed, domain.DecisionApprovalRequired, domain.DecisionDenied}, d)
}

type generator struct{ *rand.Rand }

func (g generator) amount() *domain.Amount {
	if g.IntN(2) == 0 {
		return nil
	}
	return amt(g.Int64N(900))
}

func (g generator) threshold() *domain.Amount { // low, so that approvals are common
	if g.IntN(2) == 0 {
		return nil
	}
	return amt(g.Int64N(80))
}

func (g generator) count() *int64 {
	if g.IntN(2) == 0 {
		return nil
	}
	return num(g.Int64N(9))
}

func (g generator) list(items ...string) []string {
	if g.IntN(9) > 0 {
		return nil
	}
	return slices.DeleteFunc(items, func(string) bool { return g.IntN(3) == 0 })
}

func (g generator) document() domain.PolicyDocument {
	doc := domain.PolicyDocument{
		DenyAll: g.IntN(30) == 0, RequireIntent: g.IntN(20) == 0,
		SourceAccounts: g.list("acc_1", "acc_2", "acc_3"), DestinationAccounts: g.list("acc_1", "acc_2", "acc_3"),
		SourceLedgers: g.list("led_1", "led_2"), DestinationLedgers: g.list("led_1", "led_2"),
	}
	for _, asset := range []string{"USD", "EUR"} {
		if g.IntN(30) > 0 {
			doc.Rules = append(doc.Rules, domain.Rule{Asset: asset, MaxTransfer: g.amount(), HourlyLimit: g.amount(), DailyLimit: g.amount(),
				LifetimeLimit: g.amount(), MaxTransfersPerHour: g.count(), MaxTransfersPerDay: g.count(), ApprovalAbove: g.threshold()})
		}
	}
	return doc
}

func (g generator) node(i int) node {
	kinds := []domain.PrincipalKind{domain.PrincipalAgent, domain.PrincipalAgent, domain.PrincipalService, domain.PrincipalHuman}
	n := at(fmt.Sprintf("p%d", i), kinds[g.IntN(len(kinds))], nil)
	if g.IntN(9) > 0 {
		doc := g.document()
		n = at(n.Principal.ID, n.Principal.Kind, &doc)
	}
	if g.IntN(30) == 0 {
		n.Principal.Status = domain.PrincipalFrozen
	}
	return n
}

func (g generator) use(in *evaluation, id string) {
	for _, asset := range []string{"USD", "EUR"} {
		for _, k := range windowKeys(id, asset) {
			if g.IntN(2) == 0 {
				in.Usage[k] = usageValue{domain.NewAmount(g.Int64N(80)), g.Int64N(3)}
			}
		}
	}
}

func (g generator) evaluation() evaluation {
	in := evaluation{Now: testNow, Usage: map[usageKey]usageValue{}, Ledgers: map[string]string{"acc_1": "led_1", "acc_2": "led_1", "acc_3": "led_2"}, Recheck: g.IntN(5) == 0}
	for i := range 1 + g.IntN(4) {
		n := g.node(i)
		in.Path = append(in.Path, n)
		g.use(&in, n.Principal.ID)
	}
	for range 1 + g.IntN(3) {
		in.Legs = append(in.Legs, domain.Leg{Source: fmt.Sprintf("acc_%d", 1+g.IntN(3)), Destination: fmt.Sprintf("acc_%d", 1+g.IntN(3)),
			Asset: []string{"USD", "EUR"}[g.IntN(2)], Amount: domain.NewAmount(1 + g.Int64N(60))})
	}
	if g.IntN(2) == 0 {
		in.Intent = &domain.Intent{Rationale: "because"}
	}
	return in
}

func (g generator) lower(a *domain.Amount) *domain.Amount {
	if a == nil {
		return amt(g.Int64N(900))
	}
	return amt(g.Int64N(1 + mustInt(*a)))
}

func mustInt(a domain.Amount) (n int64) {
	fmt.Sscan(a.String(), &n)
	return n
}

// tighten returns a copy with one thing made stricter in the policy of one principal.
func (g generator) tighten(in evaluation) (evaluation, string) {
	in.Path = slices.Clone(in.Path)
	i := g.IntN(len(in.Path))
	n := &in.Path[i]
	if n.Policy == nil || g.IntN(12) == 0 {
		n.Principal.Status = domain.PrincipalFrozen
		return in, "freeze"
	}
	p := *n.Policy
	n.Policy = &p
	doc := &p.Document
	doc.Rules = slices.Clone(doc.Rules)
	switch op := g.IntN(6); {
	case op == 0:
		doc.DenyAll = true
		return in, "deny_all"
	case op == 1:
		doc.RequireIntent = true
		return in, "require_intent"
	case op == 2:
		pairs := [2][2]*[]string{{&doc.SourceAccounts, &doc.SourceLedgers}, {&doc.DestinationAccounts, &doc.DestinationLedgers}}
		pair := pairs[g.IntN(2)]
		if len(*pair[0])+len(*pair[1]) == 0 {
			*pair[0] = []string{"acc_1"}
			return in, "new list"
		}
		for _, list := range pair { // drop one entry, but never empty a side: that would remove the restriction
			if len(*list) > 0 && len(*pair[0])+len(*pair[1]) > 1 {
				*list = slices.Clone((*list)[1:])
				return in, "shorter list"
			}
		}
		return in, "nothing"
	case len(doc.Rules) == 0:
		return in, "nothing"
	case op == 3:
		doc.Rules = doc.Rules[1:]
		return in, "drop asset"
	}
	r := &doc.Rules[g.IntN(len(doc.Rules))]
	amounts := []**domain.Amount{&r.MaxTransfer, &r.HourlyLimit, &r.DailyLimit, &r.LifetimeLimit, &r.ApprovalAbove}
	if k := g.IntN(7); k < 5 {
		*amounts[k] = g.lower(*amounts[k])
	} else {
		c := []**int64{&r.MaxTransfersPerHour, &r.MaxTransfersPerDay}[k-5]
		if *c == nil {
			*c = num(3)
		} else if **c > 0 {
			*c = num(**c - 1)
		}
	}
	return in, "lower limit"
}

func TestNarrowingNeverLoosens(t *testing.T) {
	g := generator{rand.New(rand.NewPCG(1, 2))}
	seen, refused := map[string]int{}, 0
	for i := range 60_000 {
		in := g.evaluation()
		before := evaluate(in)
		after, change := g.tighten(in)
		if out := evaluate(after); strictness(out.Decision) < strictness(before.Decision) {
			t.Fatalf("case %d: %s turned %s (%s) into %s", i, change, before.Decision, before.Message, out.Decision)
		}
		seen[change]++
		seen[string(before.Decision)]++
		if before.Decision == domain.DecisionAllowed {
			continue
		}
		refused++
		// Default deny is the one refusal an ancestor's policy is meant to lift: an agent without
		// a policy inherits it. So the property holds for agents that are already covered.
		if uncoveredAgent(in.Path) != nil {
			continue
		}
		in.Path = append([]node{g.node(100)}, in.Path...)
		g.use(&in, "p100")
		if out := evaluate(in); strictness(out.Decision) < strictness(before.Decision) {
			t.Fatalf("case %d: an ancestor turned %s (%s) into %s", i, before.Decision, before.Message, out.Decision)
		}
	}
	for _, k := range []string{"allowed", "approval_required", "denied", "freeze", "deny_all", "require_intent", "new list", "shorter list", "drop asset", "lower limit"} {
		if seen[k] < 500 {
			t.Errorf("only %d cases of %q: the generator is too narrow", seen[k], k)
		}
	}
	t.Logf("%d refusals, coverage %v", refused, seen)
}

// A document that checkNarrows accepts can never allow what an ancestor would refuse, and the
// displayed intersection agrees with real decisions about lists and per-transfer limits.
func TestIntersectionAgreesWithEvaluate(t *testing.T) {
	g := generator{rand.New(rand.NewPCG(3, 4))}
	allowed, narrowed := 0, 0
	for i := range 60_000 {
		in := g.evaluation()
		in.Recheck = true
		if !hasPolicy(in.Path) || uncoveredAgent(in.Path) != nil {
			continue
		}
		for j := range in.Path {
			in.Path[j].Principal.Status = domain.PrincipalActive
		}
		real := evaluate(in)
		merged := in
		doc := intersect(in.Path, in.Ledgers)
		merged.Path = []node{at("merged", domain.PrincipalAgent, &doc)}
		if got := evaluate(merged); got.Decision != real.Decision {
			t.Fatalf("case %d: the path gives %s (%s) but the intersection gives %s (%s)", i, real.Decision, real.Message, got.Decision, got.Message)
		}
		if real.Decision == domain.DecisionAllowed {
			allowed++
		}
		last := len(in.Path) - 1
		if last == 0 || in.Path[last].Policy == nil || checkNarrows(in.Path[last].Policy.Document, in.Path[:last], in.Ledgers, nil) != nil {
			continue
		}
		narrowed++
		own := in
		own.Path = []node{in.Path[last]}
		above := in
		above.Path = in.Path[:last]
		if evaluate(own).Decision == domain.DecisionAllowed && evaluate(above).Decision != domain.DecisionAllowed {
			t.Fatalf("case %d: a document accepted as narrower allows what its ancestors refuse", i)
		}
	}
	if allowed < 500 || narrowed < 500 {
		t.Errorf("too few cases: %d allowed, %d narrowed", allowed, narrowed)
	}
}

func TestCheckNarrows(t *testing.T) {
	parent := with(usd(func(r *domain.Rule) {
		r.MaxTransfer, r.HourlyLimit, r.MaxTransfersPerDay, r.ApprovalAbove, r.ApprovalTTLSeconds = amt(100), amt(500), num(5), amt(50), num(3600)
	}), func(p *domain.PolicyDocument) { p.SourceLedgers = []string{"led_1"} })
	good := func() domain.PolicyDocument {
		return with(usd(func(r *domain.Rule) {
			r.MaxTransfer, r.HourlyLimit, r.MaxTransfersPerDay, r.ApprovalAbove = amt(100), amt(1), num(5), amt(0)
		}), func(p *domain.PolicyDocument) { p.SourceAccounts = []string{"acc_1"} })
	}
	tests := []struct {
		field  string // empty means accepted
		change func(*domain.PolicyDocument)
	}{
		{"", func(p *domain.PolicyDocument) {}},
		{"", func(p *domain.PolicyDocument) { *p = domain.PolicyDocument{DenyAll: true} }},
		{"", func(p *domain.PolicyDocument) { p.Rules[0].LifetimeLimit = amt(1 << 40) }}, // the parent sets none
		{"max_transfer", func(p *domain.PolicyDocument) { p.Rules[0].MaxTransfer = amt(101) }},
		{"max_transfer", func(p *domain.PolicyDocument) { p.Rules[0].MaxTransfer = nil }},
		{"hourly_limit", func(p *domain.PolicyDocument) { p.Rules[0].HourlyLimit = amt(501) }},
		{"max_transfers_per_day", func(p *domain.PolicyDocument) { p.Rules[0].MaxTransfersPerDay = num(6) }},
		{"approval_above", func(p *domain.PolicyDocument) { p.Rules[0].ApprovalAbove = nil }},
		{"approval_ttl_seconds", func(p *domain.PolicyDocument) { p.Rules[0].ApprovalTTLSeconds = num(3601) }},
		{"rules", func(p *domain.PolicyDocument) { p.Rules = append(p.Rules, domain.Rule{Asset: "EUR"}) }},
		{"source_ledgers", func(p *domain.PolicyDocument) { p.SourceAccounts = nil }},
		{"source_accounts", func(p *domain.PolicyDocument) { p.SourceAccounts = []string{"acc_3"} }},
		{"source_ledgers", func(p *domain.PolicyDocument) { p.SourceLedgers = []string{"led_2"} }},
	}
	for i, tt := range tests {
		doc := good()
		tt.change(&doc)
		// The restricting policy sits two levels up, behind an ancestor without a policy.
		ancestors := []node{at("root", domain.PrincipalAgent, &parent), at("mid", domain.PrincipalAgent, nil)}
		err := checkNarrows(doc, ancestors, map[string]string{"acc_1": "led_1", "acc_3": "led_2"}, nil)
		if tt.field == "" {
			if err != nil {
				t.Errorf("case %d: %v", i, err)
			}
			continue
		}
		if !domain.IsCode(err, domain.CodePolicyExceedsParent) || domain.AsError(err).Details["field"] != tt.field || domain.AsError(err).Status != 422 {
			t.Errorf("case %d: got %v, want policy_exceeds_parent for %s", i, err, tt.field)
		}
	}
	if err := checkNarrows(good(), []node{at("a", domain.PrincipalAgent, nil)}, nil, nil); !domain.IsCode(err, domain.CodePolicyExceedsParent) {
		t.Errorf("below an agent without a policy: %v", err)
	}
	deny := domain.PolicyDocument{DenyAll: true}
	if err := checkNarrows(good(), []node{at("a", domain.PrincipalAgent, &deny)}, nil, nil); !domain.IsCode(err, domain.CodePolicyExceedsParent) {
		t.Errorf("below deny_all: %v", err)
	}
}

func TestWindowsAreUTCClockHoursAndDays(t *testing.T) {
	local := time.Date(2026, 3, 1, 1, 45, 0, 0, time.FixedZone("half", 5*3600+1800)) // 2026-02-28 20:15 UTC
	for kind, want := range map[string]string{windowHour: "2026-02-28T20:00:00Z", windowDay: "2026-02-28T00:00:00Z", windowLifetime: "1970-01-01T00:00:00Z"} {
		if got := windowStart(kind, local).Format(time.RFC3339); got != want {
			t.Errorf("%s starts %s, want %s", kind, got, want)
		}
	}
	if got := resetsAt(windowDay, local).Format(time.RFC3339); got != "2026-03-01T00:00:00Z" {
		t.Errorf("day resets %s", got)
	}
}

func TestParseCredential(t *testing.T) {
	id, secret := "01hzy3v9k2m4n6p8q0r2s4t6v8", newSecret()
	good := "lfk_" + id + "_" + secret
	if k, s, ok := parseCredential(good); !ok || k != "key_"+id || s != secret {
		t.Fatalf("rejected a good credential: %q %q %v", k, s, ok)
	}
	for _, bad := range []string{
		"", "lfk_", good + "x", good[:len(good)-1], " " + good[1:], "LFK" + good[3:],
		"lfk_" + "I" + id[1:] + "_" + secret, "lfk_" + id + "-" + secret,
		"lfk_" + id + "_" + "=" + secret[1:], "lfk_" + id + "_" + "\n" + secret[1:],
		"lfk_" + id + "_" + secret[:42] + "B", // non-zero trailing bits decode to the same bytes
	} {
		if _, _, ok := parseCredential(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestEffectiveScopes(t *testing.T) {
	path := func(scopes ...[]string) (out []node) {
		for _, s := range scopes {
			out = append(out, node{Principal: domain.Principal{Scopes: s}})
		}
		return out
	}
	tests := []struct {
		path []node
		want []string
	}{
		{path([]string{"*", "agents:manage"}, []string{"*", "agents:manage"}), []string{"*", "agents:manage"}},
		{path([]string{"*"}, []string{"approvals:decide", "ledger:read"}), []string{"ledger:read"}},
		{path([]string{"ledger:read"}, []string{"*"}), []string{"ledger:read"}},
		{path([]string{"ledger:read"}, []string{"audit:read"}), []string{}},
	}
	below := path([]string{"*", "agents:manage", "approvals:decide"}, []string{"agents:manage", "approvals:decide", "ledger:read"})
	for i := range below { // an agent anywhere on the path drops both scopes
		p := slices.Clone(below)
		p[i].Principal.Kind = domain.PrincipalAgent
		if got := effectiveScopes(p); !slices.Equal(got, []string{"ledger:read"}) {
			t.Errorf("agent at level %d: %v", i, got)
		}
	}
	if !slices.Contains(below[0].Principal.Scopes, "agents:manage") {
		t.Error("effectiveScopes changed its input")
	}
	for i, tt := range tests {
		if got := effectiveScopes(tt.path); !slices.Equal(got, tt.want) {
			t.Errorf("case %d: got %v, want %v", i, got, tt.want)
		}
	}
}

func TestMoneyIsFormattedForReaders(t *testing.T) {
	s := scales{"USD": 2, "JPY": 0, "BTC": 8}
	for _, tt := range []struct {
		amount int64
		asset  string
		want   string
	}{
		{3000000, "USD", "30,000.00 USD"}, {100, "USD", "1.00 USD"}, {5, "USD", "0.05 USD"}, {0, "USD", "0.00 USD"}, {-123456, "USD", "-1,234.56 USD"},
		{1234567, "JPY", "1,234,567 JPY"}, {999, "JPY", "999 JPY"}, {1, "BTC", "0.00000001 BTC"}, {1500, "XXX", "1,500 minor units of XXX"},
	} {
		if got := s.money(domain.NewAmount(tt.amount), tt.asset); got != tt.want {
			t.Errorf("got %q, want %q", got, tt.want)
		}
	}
	n := at("prn_1", domain.PrincipalAgent, ptr(usd(func(r *domain.Rule) { r.MaxTransfer = amt(2000000) })))
	n.Principal.Name = "Supplier payments agent"
	out := evaluate(evaluation{Path: []node{n}, Legs: []domain.Leg{leg(3000000)}, Scales: s, Now: testNow})
	if want := "30,000.00 USD is over the limit of 20,000.00 USD per transfer set by the policy of Supplier payments agent"; out.Message != want {
		t.Errorf("got %q, want %q", out.Message, want)
	}
	if out.Details["requested"] != "3000000" || out.Details["limit"] != "2000000" || out.Details["principal_id"] != "prn_1" {
		t.Errorf("details %v", out.Details)
	}
}
