package ledger_test

import (
	"strings"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func TestAssetsAndLedgers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, err := e.svc.PutAsset(e.ctx, e.actor, "JPY", 0)
	must(t, err)
	again, err := e.svc.PutAsset(e.ctx, e.actor, "JPY", 0)
	must(t, err)
	if again != a {
		t.Errorf("repeated PutAsset returned %+v, want %+v", again, a)
	}
	_, err = e.svc.PutAsset(e.ctx, e.actor, "JPY", 2)
	wantCode(t, err, domain.CodeConflict)
	_, err = e.svc.PutAsset(e.ctx, e.actor, "jpy", 0)
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = e.svc.PutAsset(e.ctx, e.actor, "BTC", 19)
	wantCode(t, err, domain.CodeInvalidRequest)
	assets, err := e.svc.ListAssets(e.ctx, e.actor)
	must(t, err)
	if len(assets) != 3 || assets[0].Code != "EUR" {
		t.Errorf("assets: %+v", assets)
	}

	var ids []string
	for range 3 {
		l, err := e.svc.CreateLedger(e.ctx, e.actor, domain.CreateLedger{Name: "ops", Metadata: domain.Metadata{"team": "x"}})
		must(t, err)
		got, err := e.svc.GetLedger(e.ctx, e.actor, l.ID)
		must(t, err)
		if asJSON(t, got) != asJSON(t, l) {
			t.Errorf("read %s, created %s", asJSON(t, got), asJSON(t, l))
		}
		ids = append(ids, l.ID)
	}
	p1, err := e.svc.ListLedgers(e.ctx, e.actor, domain.ListOptions{Limit: 2})
	must(t, err)
	p2, err := e.svc.ListLedgers(e.ctx, e.actor, domain.ListOptions{Limit: 2, Cursor: p1.NextCursor})
	must(t, err)
	if len(p1.Data) != 2 || len(p2.Data) != 1 || p1.Data[0].ID != ids[2] || p2.Data[0].ID != ids[0] || p2.NextCursor != "" {
		t.Errorf("pages: %+v %+v", p1, p2)
	}
	_, err = e.svc.GetLedger(e.ctx, e.actor, "led_none")
	wantCode(t, err, domain.CodeNotFound)
	_, err = e.svc.CreateLedger(e.ctx, e.actor, domain.CreateLedger{})
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = e.svc.CreateLedger(e.ctx, e.actor, domain.CreateLedger{Name: "nul \x00"})
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = e.svc.CreateLedger(e.ctx, e.actor, domain.CreateLedger{Name: "x", Metadata: domain.Metadata{"k": "\x00"}})
	wantCode(t, err, domain.CodeInvalidRequest)
}

func TestCreateAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	l, err := e.svc.CreateLedger(e.ctx, e.actor, domain.CreateLedger{Name: "ops"})
	must(t, err)
	base := func() domain.CreateAccount {
		return domain.CreateAccount{LedgerID: l.ID, Asset: "USD", Name: "Cash"}
	}

	req := base()
	req.Code = "ops:cash"
	acc, err := e.svc.CreateAccount(e.ctx, e.actor, req)
	must(t, err)
	got, err := e.svc.GetAccount(e.ctx, e.actor, "@ops:cash")
	must(t, err)
	if asJSON(t, got) != asJSON(t, acc) || got.Kind != domain.KindLiability || got.Floor.String() != "0" {
		t.Errorf("read %s, created %s", asJSON(t, got), asJSON(t, acc))
	}
	unbounded := base()
	unbounded.Unbounded = true
	open, err := e.svc.CreateAccount(e.ctx, e.actor, unbounded)
	must(t, err)
	if open, err = e.svc.GetAccount(e.ctx, e.actor, open.ID); err != nil || open.Floor != nil {
		t.Errorf("unbounded account: floor %v, err %v", open.Floor, err)
	}

	for name, tc := range map[string]struct {
		change func(*domain.CreateAccount)
		code   domain.Code
	}{
		"duplicate code":    {func(c *domain.CreateAccount) { c.Code = "ops:cash" }, domain.CodeConflict},
		"unknown ledger":    {func(c *domain.CreateAccount) { c.LedgerID = "led_none" }, domain.CodeNotFound},
		"unknown asset":     {func(c *domain.CreateAccount) { c.Asset = "XAU" }, domain.CodeNotFound},
		"no ledger":         {func(c *domain.CreateAccount) { c.LedgerID = "" }, domain.CodeInvalidRequest},
		"no name":           {func(c *domain.CreateAccount) { c.Name = "" }, domain.CodeInvalidRequest},
		"long name":         {func(c *domain.CreateAccount) { c.Name = strings.Repeat("é", 201) }, domain.CodeInvalidRequest},
		"code with @":       {func(c *domain.CreateAccount) { c.Code = "@x" }, domain.CodeInvalidRequest},
		"bad kind":          {func(c *domain.CreateAccount) { c.Kind = "wallet" }, domain.CodeInvalidRequest},
		"floor & unbounded": {func(c *domain.CreateAccount) { c.Unbounded, c.Floor = true, amt(0) }, domain.CodeInvalidRequest},
		"huge metadata":     {func(c *domain.CreateAccount) { c.Metadata = domain.Metadata{"k": strings.Repeat("x", 17000)} }, domain.CodeInvalidRequest},
	} {
		c := base()
		tc.change(&c)
		if _, err := e.svc.CreateAccount(e.ctx, e.actor, c); !domain.IsCode(err, tc.code) {
			t.Errorf("%s: got %v, want %s", name, err, tc.code)
		}
	}

	page, err := e.svc.ListAccounts(e.ctx, e.actor, domain.AccountFilter{LedgerID: l.ID, Asset: "USD", Search: "OPS:"})
	must(t, err)
	if len(page.Data) != 1 || page.Data[0].ID != acc.ID {
		t.Errorf("search found %+v", page.Data)
	}
	page, err = e.svc.ListAccounts(e.ctx, e.actor, domain.AccountFilter{ListOptions: domain.ListOptions{Limit: 1}})
	must(t, err)
	if len(page.Data) != 1 || page.Data[0].ID != open.ID || page.NextCursor != open.ID {
		t.Errorf("first page %+v", page)
	}
}

func TestUpdateAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src := e.funded(100)
	update := func(id string, in domain.UpdateAccount) (domain.Account, error) {
		return e.svc.UpdateAccount(e.ctx, e.actor, id, in)
	}
	_, err := update(src, domain.UpdateAccount{Metadata: domain.Metadata{"a": "1", "b": "2"}})
	must(t, err)
	acc, err := update(src, domain.UpdateAccount{Name: new("renamed"), Metadata: domain.Metadata{"a": nil}})
	must(t, err)
	got, err := e.svc.GetAccount(e.ctx, e.actor, src)
	must(t, err)
	if asJSON(t, got) != asJSON(t, acc) || got.Name != "renamed" || asJSON(t, got.Metadata) != `{"b":"2"}` {
		t.Errorf("updated account: %s", asJSON(t, got))
	}

	// A raised floor is accepted below the current balance and stops only later debits.
	_, err = update(src, domain.UpdateAccount{Floor: amt(150)})
	must(t, err)
	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, transfer(src, e.account("0"), 1))
	wantCode(t, err, domain.CodeInsufficientFunds)
	acc, err = update(src, domain.UpdateAccount{Unbounded: new(true)})
	must(t, err)
	if acc.Floor != nil {
		t.Errorf("floor is %s, want none", acc.Floor)
	}
	acc, err = update(src, domain.UpdateAccount{Unbounded: new(false)})
	must(t, err)
	if acc.Floor == nil || !acc.Floor.IsZero() {
		t.Errorf("floor is %v, want 0", acc.Floor)
	}

	status := func(s domain.AccountStatus) domain.UpdateAccount { return domain.UpdateAccount{Status: &s} }
	_, err = update(src, status(domain.AccountClosed))
	wantCode(t, err, domain.CodeInvalidState)
	_, err = update(src, status("gone"))
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = update(src, domain.UpdateAccount{})
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = update(src, domain.UpdateAccount{Unbounded: new(true), Floor: amt(1)})
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = update("acc_none", status(domain.AccountFrozen))
	wantCode(t, err, domain.CodeNotFound)

	// An account whose balance is zero still cannot close while a hold is coming in.
	sink := e.account("0")
	h := e.create(hold(src, sink, 100))
	_, err = update(sink, status(domain.AccountClosed))
	wantCode(t, err, domain.CodeInvalidState)
	_, err = e.svc.CaptureTransfer(e.ctx, e.actor, h.ID, domain.CaptureTransfer{})
	must(t, err)
	_, err = update(src, status(domain.AccountClosed))
	must(t, err)
	_, err = update(src, status(domain.AccountOpen))
	wantCode(t, err, domain.CodeInvalidState)
	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, transfer(sink, src, 1))
	wantCode(t, err, domain.CodeAccountNotOpen)
}

func TestFrozenAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	h1, h2 := e.create(hold(src, dst, 30)), e.create(hold(src, dst, 20))
	frozen, open := domain.AccountFrozen, domain.AccountOpen
	_, err := e.svc.UpdateAccount(e.ctx, e.actor, dst, domain.UpdateAccount{Status: &frozen})
	must(t, err)

	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, transfer(src, dst, 1))
	if d := wantCode(t, err, domain.CodeAccountNotOpen); d.Details["account_id"] != dst {
		t.Errorf("details %v", d.Details)
	}
	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, hold(dst, src, 1))
	wantCode(t, err, domain.CodeAccountNotOpen)
	_, err = e.svc.CaptureTransfer(e.ctx, e.actor, h1.ID, domain.CaptureTransfer{})
	wantCode(t, err, domain.CodeAccountNotOpen)
	_, err = e.svc.ReleaseTransfer(e.ctx, e.actor, h1.ID)
	must(t, err)
	e.balances(src, "100", "80", "0")

	_, err = e.svc.UpdateAccount(e.ctx, e.actor, dst, domain.UpdateAccount{Status: &open})
	must(t, err)
	_, err = e.svc.CaptureTransfer(e.ctx, e.actor, h2.ID, domain.CaptureTransfer{})
	must(t, err)
	e.balances(dst, "20", "20", "0")
}

func TestBalancesAtAndEntries(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.account(""), e.account("0")
	past := transfer(src, dst, 70)
	past.EffectiveAt = in(-48 * time.Hour)
	e.create(past)
	e.create(transfer(src, dst, 30))
	e.create(hold(dst, src, 10))

	at := func(when time.Time) string {
		b, err := e.svc.BalancesAt(e.ctx, e.actor, dst, when)
		must(t, err)
		return b.Balance.String() + "/" + b.Available.String()
	}
	if a, b, c := at(time.Now().Add(-72*time.Hour)), at(time.Now().Add(-24*time.Hour)), at(time.Now()); a != "0/0" || b != "70/70" || c != "100/100" {
		t.Errorf("balances over time: %s %s %s", a, b, c)
	}
	_, err := e.svc.BalancesAt(e.ctx, e.actor, "acc_none", time.Now())
	wantCode(t, err, domain.CodeNotFound)

	p1, err := e.svc.ListEntries(e.ctx, e.actor, dst, domain.ListOptions{Limit: 2})
	must(t, err)
	p2, err := e.svc.ListEntries(e.ctx, e.actor, dst, domain.ListOptions{Limit: 2, Cursor: p1.NextCursor})
	must(t, err)
	if len(p1.Data) != 2 || len(p2.Data) != 1 || p1.Data[0].Bucket != "held" || p1.Data[0].Side != "debit" || p2.Data[0].Amount.String() != "70" {
		t.Errorf("entries: %+v %+v", p1, p2)
	}
	_, err = e.svc.ListEntries(e.ctx, e.actor, dst, domain.ListOptions{Cursor: "x"})
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = e.svc.ListEntries(e.ctx, e.actor, "acc_none", domain.ListOptions{})
	wantCode(t, err, domain.CodeNotFound)
}

func TestTenantIsolation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	mine := e.create(hold(src, dst, 10))

	otherWS := storetest.Workspace(t, e.db)
	other := storetest.Actor(t, e.db, otherWS, domain.PrincipalService, nil, domain.ScopeAll)
	theirs := storetest.Account(t, e.db, otherWS, "USD", "")

	for name, err := range map[string]error{
		"get account":    second(e.svc.GetAccount(e.ctx, other, src)),
		"update account": second(e.svc.UpdateAccount(e.ctx, other, src, domain.UpdateAccount{Name: new("stolen")})),
		"balances":       second(e.svc.BalancesAt(e.ctx, other, src, time.Now())),
		"entries":        second(e.svc.ListEntries(e.ctx, other, src, domain.ListOptions{})),
		"get transfer":   second(e.svc.GetTransfer(e.ctx, other, mine.ID)),
		"get by ref":     second(e.svc.GetTransfer(e.ctx, other, "ref:"+mine.Reference)),
		"capture":        second(e.svc.CaptureTransfer(e.ctx, other, mine.ID, domain.CaptureTransfer{})),
		"release":        second(e.svc.ReleaseTransfer(e.ctx, other, mine.ID)),
		"reverse":        third(e.svc.ReverseTransfer(e.ctx, other, mine.ID, domain.ReverseTransfer{Reference: "r"})),
		"transfer":       third(e.svc.CreateTransfer(e.ctx, other, transfer(src, theirs, 1))),
		"create account": second(e.svc.CreateAccount(e.ctx, other, domain.CreateAccount{LedgerID: ledgerOf(e, src), Asset: "USD", Name: "x"})),
	} {
		if !domain.IsCode(err, domain.CodeNotFound) {
			t.Errorf("%s across tenants: got %v, want not_found", name, err)
		}
	}
	page, err := e.svc.ListTransfers(e.ctx, other, domain.TransferFilter{})
	must(t, err)
	if len(page.Data) != 0 {
		t.Errorf("another tenant lists %d transfers", len(page.Data))
	}
	// The same reference is free in another workspace.
	in := transfer(theirs, storetest.Account(t, e.db, otherWS, "USD", "0"), 5)
	in.Reference = mine.Reference
	_, replayed, err := e.svc.CreateTransfer(e.ctx, other, in)
	if err != nil || replayed {
		t.Errorf("reuse of a reference in another workspace: replayed=%v err=%v", replayed, err)
	}
}

func TestScopes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	none := storetest.Actor(t, e.db, e.ws, domain.PrincipalService, nil, domain.ScopeAuditRead)
	for name, err := range map[string]error{
		"PutAsset":          second(e.svc.PutAsset(e.ctx, none, "GBP", 2)),
		"ListAssets":        second(e.svc.ListAssets(e.ctx, none)),
		"CreateLedger":      second(e.svc.CreateLedger(e.ctx, none, domain.CreateLedger{Name: "x"})),
		"GetLedger":         second(e.svc.GetLedger(e.ctx, none, "x")),
		"ListLedgers":       second(e.svc.ListLedgers(e.ctx, none, domain.ListOptions{})),
		"CreateAccount":     second(e.svc.CreateAccount(e.ctx, none, domain.CreateAccount{})),
		"GetAccount":        second(e.svc.GetAccount(e.ctx, none, "x")),
		"ListAccounts":      second(e.svc.ListAccounts(e.ctx, none, domain.AccountFilter{})),
		"UpdateAccount":     second(e.svc.UpdateAccount(e.ctx, none, "x", domain.UpdateAccount{})),
		"BalancesAt":        second(e.svc.BalancesAt(e.ctx, none, "x", time.Now())),
		"ListEntries":       second(e.svc.ListEntries(e.ctx, none, "x", domain.ListOptions{})),
		"CreateTransfer":    third(e.svc.CreateTransfer(e.ctx, none, domain.CreateTransfer{})),
		"CreateBatch":       second(e.svc.CreateBatch(e.ctx, none, []domain.CreateTransfer{{}})),
		"PreviewTransfer":   second(e.svc.PreviewTransfer(e.ctx, none, domain.CreateTransfer{})),
		"GetTransfer":       second(e.svc.GetTransfer(e.ctx, none, "x")),
		"ListTransfers":     second(e.svc.ListTransfers(e.ctx, none, domain.TransferFilter{})),
		"CaptureTransfer":   second(e.svc.CaptureTransfer(e.ctx, none, "x", domain.CaptureTransfer{})),
		"ReleaseTransfer":   second(e.svc.ReleaseTransfer(e.ctx, none, "x")),
		"ReverseTransfer":   third(e.svc.ReverseTransfer(e.ctx, none, "x", domain.ReverseTransfer{})),
		"PreviewReversal":   second(e.svc.PreviewReversal(e.ctx, none, "x", domain.ReverseTransfer{})),
		"operator captures": second(e.svc.CaptureTransfer(e.ctx, domain.Actor{WorkspaceID: e.ws, Operator: true}, "x", domain.CaptureTransfer{})),
		"bare operator":     third(e.svc.CreateTransfer(e.ctx, domain.Actor{WorkspaceID: e.ws, Operator: true}, domain.CreateTransfer{})),
	} {
		if !domain.IsCode(err, domain.CodeForbidden) {
			t.Errorf("%s: got %v, want forbidden", name, err)
		}
	}
}

func second[T any](_ T, err error) error        { return err }
func third[T, U any](_ T, _ U, err error) error { return err }

func ledgerOf(e *env, account string) string {
	a, err := e.svc.GetAccount(e.ctx, e.actor, account)
	must(e, err)
	return a.LedgerID
}
