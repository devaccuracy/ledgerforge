package ledger_test

import (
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
