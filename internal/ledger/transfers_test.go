package ledger_test

import (
	"strings"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func TestPostedTransfer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	req := transfer(src, dst, 60)
	req.Description, req.Metadata = "rent", domain.Metadata{"order": "7"}
	req.Intent = &domain.Intent{Rationale: "pay rent", TaskID: "t1"}
	created := e.create(req)
	wantStatus(t, created, domain.StatusPosted)
	if created.SettledAt == nil || created.Legs[0].Captured.String() != "60" || created.AdmissionID == "" || len(created.IntentHash) != 64 {
		t.Errorf("created: %s", asJSON(t, created))
	}
	for _, id := range []string{created.ID, "ref:" + created.Reference} {
		if got := e.get(id); asJSON(t, got) != asJSON(t, created) {
			t.Errorf("read by %s:\n got %s\nwant %s", id, asJSON(t, got), asJSON(t, created))
		}
	}
	e.balances(src, "40", "40", "0")
	e.balances(dst, "60", "60", "0")

	_, _, err := e.svc.CreateTransfer(e.ctx, e.actor, transfer(src, dst, 41))
	d := wantCode(t, err, domain.CodeInsufficientFunds)
	if d.Status != 422 || d.Details["account_id"] != src || d.Details["available"] != "40" || d.Details["requested"] != "41" || d.Details["floor"] != "0" {
		t.Errorf("refusal: %d %v", d.Status, d.Details)
	}
	e.create(transfer(src, dst, 40)) // exactly down to the floor
	_, err = e.svc.GetTransfer(e.ctx, e.actor, "trf_none")
	wantCode(t, err, domain.CodeNotFound)
}

func TestInvalidTransfers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.account(""), e.account("0")
	eur := storetest.Account(t, e.db, e.ws, "EUR", "0")
	huge, err := domain.ParseAmount(strings.Repeat("9", 36))
	must(t, err)
	huge = huge.Add(domain.NewAmount(1))
	many := make([]domain.LegInput, 101)
	for i := range many {
		many[i] = domain.LegInput{Source: src, Destination: dst, Asset: "USD", Amount: domain.NewAmount(1)}
	}
	for name, tc := range map[string]struct {
		change func(*domain.CreateTransfer)
		code   domain.Code
	}{
		"no reference":        {func(c *domain.CreateTransfer) { c.Reference = "" }, domain.CodeInvalidRequest},
		"long reference":      {func(c *domain.CreateTransfer) { c.Reference = strings.Repeat("x", 201) }, domain.CodeInvalidRequest},
		"long description":    {func(c *domain.CreateTransfer) { c.Description = strings.Repeat("x", 1001) }, domain.CodeInvalidRequest},
		"long rationale":      {func(c *domain.CreateTransfer) { c.Intent = &domain.Intent{Rationale: strings.Repeat("x", 4001)} }, domain.CodeInvalidRequest},
		"bad mode":            {func(c *domain.CreateTransfer) { c.Mode = "maybe" }, domain.CodeInvalidRequest},
		"no amount":           {func(c *domain.CreateTransfer) { c.Amount = nil }, domain.CodeInvalidRequest},
		"zero amount":         {func(c *domain.CreateTransfer) { c.Amount = amt(0) }, domain.CodeInvalidRequest},
		"negative amount":     {func(c *domain.CreateTransfer) { c.Amount = amt(-1) }, domain.CodeInvalidRequest},
		"too many digits":     {func(c *domain.CreateTransfer) { c.Amount = &huge }, domain.CodeInvalidRequest},
		"no source":           {func(c *domain.CreateTransfer) { c.Source = "" }, domain.CodeInvalidRequest},
		"no destination":      {func(c *domain.CreateTransfer) { c.Destination = "" }, domain.CodeInvalidRequest},
		"bad asset":           {func(c *domain.CreateTransfer) { c.Asset = "usd" }, domain.CodeInvalidRequest},
		"same account":        {func(c *domain.CreateTransfer) { c.Destination = src }, domain.CodeInvalidRequest},
		"legs and shorthand":  {func(c *domain.CreateTransfer) { c.Legs = many[:1] }, domain.CodeInvalidRequest},
		"nothing":             {func(c *domain.CreateTransfer) { *c = domain.CreateTransfer{Reference: "r"} }, domain.CodeInvalidRequest},
		"too many legs":       {func(c *domain.CreateTransfer) { *c = domain.CreateTransfer{Reference: "r", Legs: many} }, domain.CodeInvalidRequest},
		"execute in the past": {func(c *domain.CreateTransfer) { c.ExecuteAt = in(-time.Minute) }, domain.CodeInvalidRequest},
		"execute too late":    {func(c *domain.CreateTransfer) { c.ExecuteAt = in(20 * 366 * 24 * time.Hour) }, domain.CodeInvalidRequest},
		"expired hold":        {func(c *domain.CreateTransfer) { c.Mode, c.ExpiresAt = "hold", in(-time.Minute) }, domain.CodeInvalidRequest},
		"expiry without hold": {func(c *domain.CreateTransfer) { c.ExpiresAt = in(time.Hour) }, domain.CodeInvalidRequest},
		"expiry before start": {func(c *domain.CreateTransfer) {
			c.Mode, c.ExecuteAt, c.ExpiresAt = "hold", in(2*time.Hour), in(time.Hour)
		}, domain.CodeInvalidRequest},
		"effective in future":   {func(c *domain.CreateTransfer) { c.EffectiveAt = in(time.Hour) }, domain.CodeInvalidRequest},
		"effective before 1970": {func(c *domain.CreateTransfer) { c.EffectiveAt = &time.Time{} }, domain.CodeInvalidRequest},
		"huge metadata":         {func(c *domain.CreateTransfer) { c.Metadata = domain.Metadata{"k": strings.Repeat("x", 17000)} }, domain.CodeInvalidRequest},
		"NUL in reference":      {func(c *domain.CreateTransfer) { c.Reference = "a\x00" }, domain.CodeInvalidRequest},
		"unknown account":       {func(c *domain.CreateTransfer) { c.Source = "acc_none" }, domain.CodeNotFound},
		"unknown code":          {func(c *domain.CreateTransfer) { c.Destination = "@nope" }, domain.CodeNotFound},
		"asset of destination":  {func(c *domain.CreateTransfer) { c.Destination = eur }, domain.CodeAssetMismatch},
		"asset of leg":          {func(c *domain.CreateTransfer) { c.Asset = "EUR" }, domain.CodeAssetMismatch},
	} {
		c := transfer(src, dst, 5)
		tc.change(&c)
		if _, _, err := e.svc.CreateTransfer(e.ctx, e.actor, c); !domain.IsCode(err, tc.code) {
			t.Errorf("%s: got %v, want %s", name, err, tc.code)
		}
	}
	if len(e.fake.admitted) != 0 {
		t.Errorf("invalid requests reached the policy engine %d times", len(e.fake.admitted))
	}
}

func TestMultiLeg(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b, c := e.funded(100), e.account("0"), e.account("0")
	e.exec(`UPDATE lf.accounts SET code = 'mid' WHERE id = $1`, b)
	legs := func(x, y int64) domain.CreateTransfer {
		return domain.CreateTransfer{Reference: store.NewID("ref"), Legs: []domain.LegInput{
			{Source: "@mid", Destination: c, Asset: "USD", Amount: domain.NewAmount(y)},
			{Source: a, Destination: "@mid", Asset: "USD", Amount: domain.NewAmount(x)},
		}}
	}
	// b is empty and is debited by the first leg, but its net position after both legs is fine.
	e.create(legs(50, 45))
	e.balances(b, "5", "5", "0")
	_, _, err := e.svc.CreateTransfer(e.ctx, e.actor, legs(10, 16))
	if d := wantCode(t, err, domain.CodeInsufficientFunds); d.Details["account_id"] != b || d.Details["requested"] != "6" {
		t.Errorf("details %v", d.Details)
	}
	// Incoming held funds are not available, so the same shape fails as a hold.
	held := legs(10, 10)
	held.Mode = domain.ModeHold
	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, held)
	wantCode(t, err, domain.CodeInsufficientFunds)

	// Exchange: two assets in one transfer.
	eurIn, eurOut := storetest.Account(t, e.db, e.ws, "EUR", ""), storetest.Account(t, e.db, e.ws, "EUR", "0")
	fx := e.create(domain.CreateTransfer{Reference: "fx", Legs: []domain.LegInput{
		{Source: a, Destination: c, Asset: "USD", Amount: domain.NewAmount(11)},
		{Source: eurIn, Destination: eurOut, Asset: "EUR", Amount: domain.NewAmount(10)},
	}})
	e.balances(eurOut, "10", "10", "0")

	// A partial reversal of only the second leg keeps its leg number.
	r, _, err := e.svc.ReverseTransfer(e.ctx, e.actor, fx.ID, domain.ReverseTransfer{Reference: "fx-back", Legs: []domain.LegAmount{leg(1, 4)}})
	must(t, err)
	if len(r.Legs) != 1 || r.Legs[0].Asset != "EUR" || r.Legs[0].Source != eurOut {
		t.Errorf("reversal legs: %+v", r.Legs)
	}
	if got := e.get(fx.ID); got.Legs[0].Reversed.String() != "0" || got.Legs[1].Reversed.String() != "4" {
		t.Errorf("original legs: %+v", got.Legs)
	}
}

func TestIdempotency(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	req := transfer(src, dst, 80)
	first := e.create(req)

	req.Description, req.Metadata, req.Intent = "other words", domain.Metadata{"n": "2"}, &domain.Intent{Rationale: "again"}
	e.fake.deny(domain.CodePolicyDenied) // a replay needs neither policy nor funds
	again, replayed, err := e.svc.CreateTransfer(e.ctx, e.actor, req)
	must(t, err)
	if !replayed || asJSON(t, again) != asJSON(t, first) {
		t.Errorf("replayed=%v\n got %s\nwant %s", replayed, asJSON(t, again), asJSON(t, first))
	}
	e.fake.allow()

	other := storetest.Actor(t, e.db, e.ws, domain.PrincipalService, nil, domain.ScopeAll)
	_, _, err = e.svc.CreateTransfer(e.ctx, other, req)
	wantCode(t, err, domain.CodeReferenceConflict)
	for name, change := range map[string]func(*domain.CreateTransfer){
		"amount":      func(c *domain.CreateTransfer) { c.Amount = amt(81) },
		"destination": func(c *domain.CreateTransfer) { c.Destination = e.account("0") },
		"mode":        func(c *domain.CreateTransfer) { c.Mode = domain.ModeHold },
		"execute_at":  func(c *domain.CreateTransfer) { c.ExecuteAt = in(time.Hour) },
	} {
		c := req
		change(&c)
		_, _, err := e.svc.CreateTransfer(e.ctx, e.actor, c)
		if !domain.IsCode(err, domain.CodeReferenceConflict) || domain.AsError(err).Status != 409 {
			t.Errorf("changed %s: got %v, want reference_conflict", name, err)
		}
	}

	// A refused request does not consume its reference.
	small := transfer(src, dst, 21)
	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, small)
	wantCode(t, err, domain.CodeInsufficientFunds)
	small.Amount = amt(20)
	e.create(small)

	// A scheduled transfer still replays once its execute_at is in the past.
	later := transfer(src, dst, 1)
	later.ExecuteAt = in(30*time.Minute + 150*time.Millisecond)
	scheduled := e.create(later)
	e.elapse()
	again, replayed, err = e.svc.CreateTransfer(e.ctx, e.actor, later)
	if err != nil || !replayed || again.ID != scheduled.ID {
		t.Errorf("replay after execute_at: %v %v %s", replayed, err, again.ID)
	}

	// Reversals replay too, although "everything left" is nothing by now.
	rev := domain.ReverseTransfer{Reference: "rev"}
	r1, _, err := e.svc.ReverseTransfer(e.ctx, e.actor, first.ID, rev)
	must(t, err)
	r2, replayed, err := e.svc.ReverseTransfer(e.ctx, e.actor, first.ID, rev)
	if err != nil || !replayed || asJSON(t, r1) != asJSON(t, r2) {
		t.Errorf("reversal replay: %v %v", replayed, err)
	}
	rev.Legs = []domain.LegAmount{leg(0, 3)}
	_, _, err = e.svc.ReverseTransfer(e.ctx, e.actor, first.ID, rev)
	wantCode(t, err, domain.CodeReferenceConflict)
}

func TestPolicyRefusal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	e.fake.deny(domain.CodePolicyDailyLimit)
	req := transfer(src, dst, 10)
	_, _, err := e.svc.CreateTransfer(e.ctx, e.actor, req)
	wantCode(t, err, domain.CodePolicyDailyLimit)
	if n := len(e.fake.denials); n != 1 || e.fake.denials[0].req.Reference != req.Reference {
		t.Fatalf("recorded %d denials", n)
	}
	e.balances(src, "100", "100", "0")
	_, err = e.svc.GetTransfer(e.ctx, e.actor, "ref:"+req.Reference)
	wantCode(t, err, domain.CodeNotFound)

	// Scheduling is not admitted yet, but a halt or a freeze still stops it.
	later := transfer(src, dst, 10)
	later.ExecuteAt = in(time.Hour)
	e.create(later)
	for _, code := range []domain.Code{domain.CodePolicyFrozen, domain.CodePolicyWorkspaceHalted} {
		e.fake.deny(code)
		blocked := transfer(src, dst, 10)
		blocked.ExecuteAt = in(time.Hour)
		_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, blocked)
		wantCode(t, err, code)
	}
	if n := len(e.fake.denials); n != 3 {
		t.Errorf("recorded %d denials, want 3", n)
	}
}

func TestBatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	batch := []domain.CreateTransfer{transfer(src, dst, 60), hold(dst, src, 50), transfer(src, dst, 40)}
	out, err := e.svc.CreateBatch(e.ctx, e.actor, batch)
	must(t, err)
	if len(out) != 3 || out[1].Status != domain.StatusHeld || out[2].Reference != batch[2].Reference {
		t.Errorf("batch: %s", asJSON(t, out))
	}
	e.balances(dst, "100", "50", "0")
	again, err := e.svc.CreateBatch(e.ctx, e.actor, batch)
	must(t, err)
	if asJSON(t, again) != asJSON(t, out) {
		t.Error("a repeated batch did not replay")
	}

	fails := func(name string, code domain.Code, index int, batch ...domain.CreateTransfer) {
		t.Helper()
		_, err := e.svc.CreateBatch(e.ctx, e.actor, batch)
		if d := wantCode(t, err, code); d.Details["index"] != index {
			t.Errorf("%s: details %v, want index %d", name, d.Details, index)
		}
		if _, err := e.svc.GetTransfer(e.ctx, e.actor, "ref:"+batch[0].Reference); !domain.IsCode(err, domain.CodeNotFound) {
			t.Errorf("%s: the first transfer survived: %v", name, err)
		}
	}
	fails("funds", domain.CodeInsufficientFunds, 2, transfer(dst, src, 30), transfer(dst, src, 20), transfer(dst, src, 1))
	bad := transfer(dst, src, 0)
	fails("validation", domain.CodeInvalidRequest, 1, transfer(dst, src, 1), bad)
	fails("unknown account", domain.CodeNotFound, 1, transfer(dst, src, 1), transfer("acc_none", src, 1))
	dup := transfer(dst, src, 1)
	fails("duplicate", domain.CodeInvalidRequest, 1, dup, dup)

	target := transfer(dst, src, 2)
	e.fake.set(func(r domain.AdmissionRequest) domain.PolicyOutcome {
		if r.Reference == target.Reference {
			return domain.PolicyOutcome{Decision: domain.DecisionDenied, Code: domain.CodePolicyMaxTransfer}
		}
		return domain.PolicyOutcome{Decision: domain.DecisionAllowed}
	})
	fails("policy", domain.CodePolicyMaxTransfer, 1, transfer(dst, src, 1), target)
	if len(e.fake.denials) != 1 || e.fake.denials[0].req.Reference != target.Reference {
		t.Errorf("denials: %+v", e.fake.denials)
	}

	_, err = e.svc.CreateBatch(e.ctx, e.actor, nil)
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = e.svc.CreateBatch(e.ctx, e.actor, make([]domain.CreateTransfer, 501))
	wantCode(t, err, domain.CodeInvalidRequest)

	e.fake.allow()
	big := make([]domain.CreateTransfer, 500)
	open := e.account("")
	for i := range big {
		big[i] = transfer(open, dst, 1)
	}
	start := time.Now()
	out, err = e.svc.CreateBatch(e.ctx, e.actor, big)
	must(t, err)
	t.Logf("500 transfers in one batch: %v", time.Since(start))
	if len(out) != 500 {
		t.Errorf("got %d transfers", len(out))
	}
}

func TestPreview(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	preview := func(in domain.CreateTransfer) domain.Preview {
		t.Helper()
		p, err := e.svc.PreviewTransfer(e.ctx, e.actor, in)
		must(t, err)
		if p.WouldSucceed != (p.Error == nil) {
			t.Errorf("would_succeed=%v with error %v", p.WouldSucceed, p.Error)
		}
		return p
	}
	p := preview(transfer(src, dst, 30))
	if !p.WouldSucceed || p.Status != domain.StatusPosted || len(p.Effects) != 2 {
		t.Fatalf("preview: %s", asJSON(t, p))
	}
	for _, f := range p.Effects {
		if f.AccountID == src && (f.Before.Available.String() != "100" || f.After.Available.String() != "70") {
			t.Errorf("effect on the source: %s", asJSON(t, f))
		}
	}
	if p := preview(hold(src, dst, 30)); p.Status != domain.StatusHeld {
		t.Errorf("hold preview: %s", p.Status)
	}
	later := transfer(src, dst, 3000)
	later.ExecuteAt = in(time.Hour)
	if p := preview(later); p.Status != domain.StatusScheduled || !p.WouldSucceed {
		t.Errorf("scheduled preview: %s", asJSON(t, p))
	}
	if p := preview(transfer(src, dst, 101)); p.Error == nil || p.Error.Code != domain.CodeInsufficientFunds || p.Status != "" {
		t.Errorf("overdraft preview: %s", asJSON(t, p))
	}
	e.fake.requireApproval()
	if p := preview(transfer(src, dst, 1)); p.Status != domain.StatusAwaitingApproval {
		t.Errorf("approval preview: %s", p.Status)
	}
	e.fake.deny(domain.CodePolicyVelocity)
	if p := preview(transfer(src, dst, 101)); p.Error == nil || p.Error.Code != domain.CodePolicyVelocity || p.Policy.Decision != domain.DecisionDenied {
		t.Errorf("denied preview: %s", asJSON(t, p))
	}
	e.fake.allow()

	if p := preview(transfer(src, storetest.Account(t, e.db, e.ws, "EUR", "0"), 1)); p.Error == nil ||
		p.Error.Code != domain.CodeAssetMismatch || p.Policy.Decision != domain.DecisionNotEvaluated {
		t.Errorf("asset mismatch preview: %s", asJSON(t, p))
	}

	done := transfer(src, dst, 10)
	original := e.create(done)
	if p := preview(done); !p.WouldSucceed || p.Status != domain.StatusPosted || len(p.Effects) != 0 {
		t.Errorf("replay preview: %s", asJSON(t, p))
	}
	done.Amount = amt(11)
	if p := preview(done); p.Error == nil || p.Error.Code != domain.CodeReferenceConflict || p.Policy.Decision != domain.DecisionNotEvaluated {
		t.Errorf("conflict preview: %s", asJSON(t, p))
	}
	_, err := e.svc.PreviewTransfer(e.ctx, e.actor, transfer("acc_none", dst, 1))
	wantCode(t, err, domain.CodeNotFound)

	r, err := e.svc.PreviewReversal(e.ctx, e.actor, original.ID, domain.ReverseTransfer{Reference: "r1"})
	must(t, err)
	if !r.WouldSucceed || r.Status != domain.StatusPosted || len(r.Effects) != 2 {
		t.Errorf("reversal preview: %s", asJSON(t, r))
	}
	r, err = e.svc.PreviewReversal(e.ctx, e.actor, original.ID, domain.ReverseTransfer{Reference: "r1", Legs: []domain.LegAmount{leg(0, 11)}})
	must(t, err)
	if r.Error == nil || r.Error.Code != domain.CodeReversalExceedsPosted || r.Policy.Decision != domain.DecisionNotEvaluated {
		t.Errorf("excess reversal preview: %s", asJSON(t, r))
	}
	_, err = e.svc.PreviewReversal(e.ctx, e.actor, "trf_none", domain.ReverseTransfer{Reference: "r1"})
	wantCode(t, err, domain.CodeNotFound)
	e.balances(src, "90", "90", "0")
	if len(e.fake.denials) != 0 {
		t.Error("a preview recorded a denial")
	}
}

func TestListTransfers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst, third := e.account(""), e.account("0"), e.account("0")
	a := e.create(transfer(src, dst, 1))
	h := e.create(hold(src, third, 2))
	named := transfer(src, dst, 3)
	named.Description = "Invoice 100%_x"
	c := e.create(named)

	for name, tc := range map[string]struct {
		filter domain.TransferFilter
		want   []domain.Transfer
	}{
		"all":         {domain.TransferFilter{}, []domain.Transfer{c, h, a}},
		"status":      {domain.TransferFilter{Status: domain.StatusHeld}, []domain.Transfer{h}},
		"account":     {domain.TransferFilter{AccountID: dst}, []domain.Transfer{c, a}},
		"source":      {domain.TransferFilter{AccountID: src, ListOptions: domain.ListOptions{Cursor: c.ID}}, []domain.Transfer{h, a}},
		"initiator":   {domain.TransferFilter{InitiatedBy: "prn_none"}, nil},
		"description": {domain.TransferFilter{Search: "invoice 100%_"}, []domain.Transfer{c}},
		"id":          {domain.TransferFilter{Search: a.ID}, []domain.Transfer{a}},
		"since":       {domain.TransferFilter{Since: &h.CreatedAt}, []domain.Transfer{c, h}},
		"until":       {domain.TransferFilter{Until: &h.CreatedAt}, []domain.Transfer{a}},
	} {
		page, err := e.svc.ListTransfers(e.ctx, e.actor, tc.filter)
		must(t, err)
		if len(tc.want) == 0 && len(page.Data) == 0 {
			continue
		}
		if asJSON(t, page.Data) != asJSON(t, tc.want) {
			t.Errorf("%s: got %s\nwant %s", name, asJSON(t, page.Data), asJSON(t, tc.want))
		}
	}
	page, err := e.svc.ListTransfers(e.ctx, e.actor, domain.TransferFilter{ListOptions: domain.ListOptions{Limit: 2}})
	must(t, err)
	if len(page.Data) != 2 || page.NextCursor != h.ID {
		t.Errorf("page: %d rows, cursor %s", len(page.Data), page.NextCursor)
	}
}
