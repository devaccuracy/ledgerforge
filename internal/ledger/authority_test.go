package ledger_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// Every write must refuse a caller that was stopped after it authenticated, and a stop must wait
// for a write that is already open.
func TestStoppedCallersWriteNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	engine := policy.New(e.db)
	svc := ledger.New(e.db, engine)
	op := domain.Actor{Operator: true, WorkspaceID: e.ws}
	acc, to := e.account(""), e.account("")
	led, err := svc.CreateLedger(e.ctx, op, domain.CreateLedger{Name: "l"})
	must(t, err)
	login := func() domain.Actor {
		a := storetest.Actor(t, e.db, e.ws, domain.PrincipalService, nil, domain.ScopeAll)
		k, err := engine.CreateKey(e.ctx, op, a.Principal.ID, domain.CreateKey{Name: "k"})
		must(t, err)
		a, err = engine.Authenticate(e.ctx, k.Secret)
		must(t, err)
		return a
	}
	update := func(a domain.Actor) error {
		_, err := svc.UpdateAccount(e.ctx, a, acc, domain.UpdateAccount{Unbounded: new(true)})
		return err
	}
	writes := map[string]func(a domain.Actor) error{
		"update account": update,
		"create account": func(a domain.Actor) error {
			_, err := svc.CreateAccount(e.ctx, a, domain.CreateAccount{LedgerID: led.ID, Asset: "USD", Name: "a"})
			return err
		},
		"create ledger": func(a domain.Actor) error {
			_, err := svc.CreateLedger(e.ctx, a, domain.CreateLedger{Name: "l"})
			return err
		},
		"put asset": func(a domain.Actor) error { _, err := svc.PutAsset(e.ctx, a, "GBP", 2); return err },
		"schedule": func(a domain.Actor) error {
			later := transfer(acc, to, 5)
			later.ExecuteAt = in(time.Hour)
			_, _, err := svc.CreateTransfer(e.ctx, a, later)
			return err
		},
	}
	stops := map[string]func(a domain.Actor) error{
		"freeze": func(a domain.Actor) error {
			_, err := engine.FreezePrincipal(e.ctx, op, a.Principal.ID, "")
			return err
		},
		"revoke":     func(a domain.Actor) error { _, err := engine.RevokePrincipal(e.ctx, op, a.Principal.ID); return err },
		"revoke key": func(a domain.Actor) error { _, err := engine.RevokeKey(e.ctx, op, a.KeyID); return err },
	}
	for name, write := range writes {
		must(t, write(login()))
		for kind, stop := range stops {
			a := login()
			must(t, stop(a))
			if err := write(a); err == nil || domain.AsError(err).Status != 401 && domain.AsError(err).Status != 403 {
				t.Errorf("%s after %s: %v", name, kind, err)
			}
		}
	}

	stopped, wrote := make(chan error, 1), make(chan error, 1)
	stall := map[string]string{
		"update account": `SELECT 1 FROM lf.accounts WHERE id = $1 FOR UPDATE`,
		"schedule":       `SELECT 1 FROM lf.accounts WHERE id = $1 FOR UPDATE`, // its legs refer to the account
	}
	for name, lock := range stall {
		a := login()
		must(t, pgx.BeginFunc(e.ctx, e.db.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(e.ctx, lock, acc); err != nil {
				return err
			}
			go func() { wrote <- writes[name](a) }()
			time.Sleep(250 * time.Millisecond)
			go func() { stopped <- stops["revoke key"](a) }()
			select {
			case err := <-stopped:
				t.Errorf("revoke key did not wait for an open %s: %v", name, err)
				stopped <- err
			case <-time.After(250 * time.Millisecond):
			}
			return nil
		}))
		must(t, <-stopped)
		must(t, <-wrote)
	}
}

// Act-As scopes belong to one request, so a later request with fewer must not cancel a payment.
func TestScheduledPaymentsOfPeople(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	engine := policy.New(e.db)
	svc := ledger.New(e.db, engine)
	op := domain.Actor{Operator: true, WorkspaceID: e.ws}
	from, to := e.account(""), e.account("")
	person := func(id string, scopes ...string) domain.Actor {
		a, err := engine.ActAsHuman(e.ctx, op, id, id, scopes)
		must(t, err)
		return a
	}
	schedule := func(id string) domain.Transfer {
		later := transfer(from, to, 5)
		later.ExecuteAt = in(time.Minute)
		tr, _, err := svc.CreateTransfer(e.ctx, person(id, domain.ScopeTransfersWrite), later)
		must(t, err)
		return tr
	}
	reader, frozen, revoked, limited := schedule("reader"), schedule("frozen"), schedule("revoked"), schedule("limited")
	_, _, err := svc.CreateTransfer(e.ctx, person("reader", domain.ScopeTransfersRead), transfer(from, to, 5))
	wantCode(t, err, domain.CodeForbidden)
	_, err = engine.FreezePrincipal(e.ctx, op, frozen.InitiatedBy, "")
	must(t, err)
	_, err = engine.RevokePrincipal(e.ctx, op, revoked.InitiatedBy)
	must(t, err)
	_, err = engine.PutPolicy(e.ctx, op, limited.InitiatedBy, domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD", MaxTransfer: amt(4)}}}, nil)
	must(t, err)
	e.elapse()
	_, err = svc.RunDue(e.ctx, 10)
	must(t, err)
	wantStatus(t, e.get(reader.ID), domain.StatusPosted)
	for _, tr := range []domain.Transfer{frozen, revoked, limited} {
		wantStatus(t, e.get(tr.ID), domain.StatusFailed)
	}
}

// Whoever may pay but not read the ledger must not learn a balance from a refusal.
func TestRefusalsDoNotShowBalances(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	engine := policy.New(e.db)
	svc := ledger.New(e.db, engine)
	engine.UseSettler(svc)
	src, dst := e.funded(777), e.account("0")
	mover := func(approvalAbove int64, scopes ...string) domain.Actor {
		a := storetest.Actor(t, e.db, e.ws, domain.PrincipalService, nil, append(scopes, domain.ScopeTransfersWrite)...)
		_, err := engine.PutPolicy(e.ctx, domain.Actor{Operator: true, WorkspaceID: e.ws}, a.Principal.ID,
			domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD", ApprovalAbove: amt(approvalAbove)}}}, nil)
		must(t, err)
		return a
	}
	const plenty = 1_000_000
	for name, c := range map[string]struct {
		actor domain.Actor
		reads bool
	}{
		"writer":                 {mover(plenty), false},
		"writer, needs approval": {mover(4000), false},
		"reader":                 {mover(plenty, domain.ScopeLedgerRead), true},
	} {
		own, _, err := svc.CreateTransfer(e.ctx, c.actor, transfer(src, dst, 10))
		must(t, err)
		e.create(transfer(dst, src, 3)) // so that 7 are left, too few to reverse 10
		_, _, create := svc.CreateTransfer(e.ctx, c.actor, transfer(src, dst, 5000))
		_, batch := svc.CreateBatch(e.ctx, c.actor, []domain.CreateTransfer{transfer(src, dst, 1), transfer(src, dst, 5000)})
		_, _, reverse := svc.ReverseTransfer(e.ctx, c.actor, own.ID, domain.ReverseTransfer{Reference: own.ID})
		p, err := svc.PreviewTransfer(e.ctx, c.actor, transfer(src, dst, 5000))
		must(t, err)
		for path, err := range map[string]error{"create": create, "batch": batch, "reverse": reverse, "preview": p.Error} {
			got := wantCode(t, err, domain.CodeInsufficientFunds)
			_, available := got.Details["available"]
			_, floor := got.Details["floor"]
			if available != c.reads || floor != c.reads || strings.Contains(got.Message, " available") != c.reads {
				t.Errorf("%s by a %s: %s %v", path, name, got.Message, got.Details)
			}
			if got.Details["account_id"] == nil || got.Details["requested"] == nil || path == "batch" && got.Details["index"] != 1 {
				t.Errorf("%s by a %s lacks details: %v", path, name, got.Details)
			}
		}
		_, _, err = svc.ReverseTransfer(e.ctx, c.actor, own.ID, domain.ReverseTransfer{Reference: "part-" + own.ID, Legs: []domain.LegAmount{leg(0, 7)}})
		must(t, err)
	}

	// The worker stores only a code, in the transfer and its event.
	late := transfer(src, dst, 5000)
	late.ExecuteAt = in(time.Minute)
	tr, _, err := svc.CreateTransfer(e.ctx, mover(plenty), late)
	must(t, err)
	e.elapse()
	_, err = svc.RunDue(e.ctx, 10)
	must(t, err)
	var stored string
	must(t, e.db.Pool.QueryRow(e.ctx, `SELECT failure_code || (SELECT string_agg(payload::text, '') FROM lf.events WHERE subject_id = $1)
		|| (SELECT count(*) FROM lf.admissions WHERE transfer_id = $1) FROM lf.transfers WHERE id = $1`, tr.ID).Scan(&stored))
	if !strings.HasPrefix(stored, string(domain.CodeInsufficientFunds)) || strings.Contains(stored, "available") || strings.Contains(stored, "floor") {
		t.Errorf("stored failure: %s", stored)
	}
}
