package policy

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func TestManagerCannotEscapeItsOwnPolicy(t *testing.T) {
	f := setup(t)
	service := domain.PrincipalService
	m := f.actor(service, nil, domain.ScopeAgentsManage, domain.ScopeApprovalsDecide, domain.ScopeTransfersWrite)
	child := f.agent(&m, domain.ScopeTransfersWrite)
	free := f.actor(service, nil, domain.ScopeTransfersWrite) // unrestricted, and not below m
	f.policy(m, usd(func(r *domain.Rule) { r.MaxTransfer = amt(200) }))
	key := func(a, target domain.Actor) error {
		_, err := f.s.CreateKey(f.ctx, a, target.Principal.ID, domain.CreateKey{Name: "k"})
		return err
	}
	create := func(a domain.Actor, parent string, scopes ...string) error {
		_, err := f.s.CreatePrincipal(f.ctx, a, domain.CreatePrincipal{Kind: service, Name: "puppet", ParentID: parent, Scopes: scopes})
		return err
	}
	put := func(a, target domain.Actor) error {
		_, err := f.s.PutPolicy(f.ctx, a, target.Principal.ID, usd(func(r *domain.Rule) { r.MaxTransfer = amt(100) }))
		return err
	}
	f.code(key(m, free), domain.CodeForbidden)
	f.code(create(m, ""), domain.CodeForbidden)
	f.code(create(m, free.Principal.ID), domain.CodeForbidden)
	f.code(put(m, free), domain.CodeForbidden)
	f.code(f.s.DeletePolicy(f.ctx, m, free.Principal.ID), domain.CodeForbidden)
	f.must(create(m, child.Principal.ID))
	f.must(key(m, child))
	f.must(put(m, child))
	_, err := f.s.FreezePrincipal(f.ctx, m, free.Principal.ID, "") // only reduces authority
	f.must(err)

	// The policy of an ancestor binds just as much.
	below := f.actor(service, &m, domain.ScopeAgentsManage)
	f.code(create(below, ""), domain.CodeForbidden)
	f.code(create(below, m.Principal.ID), domain.CodeForbidden)

	// Without a policy a manager may do all of it, but never make an approver.
	open := f.actor(service, nil, domain.ScopeAgentsManage, domain.ScopeApprovalsDecide)
	approver := f.actor(service, nil, domain.ScopeApprovalsDecide)
	f.must(create(open, ""))
	f.code(create(open, "", domain.ScopeApprovalsDecide), domain.CodeForbidden)
	f.code(create(open, open.Principal.ID, domain.ScopeApprovalsDecide), domain.CodeForbidden)
	f.code(key(open, approver), domain.CodeForbidden)
	f.code(key(open, open), domain.CodeForbidden)
	f.must(key(f.op, approver))
}

func TestStoredAgentScopesAreIgnored(t *testing.T) {
	f := setup(t)
	agent := f.agent(nil, domain.ScopeAgentsManage, domain.ScopeApprovalsDecide, domain.ScopeLedgerRead)
	below := f.actor(domain.PrincipalHuman, &agent, domain.ScopeAgentsManage, domain.ScopeApprovalsDecide, domain.ScopeLedgerRead)
	requester := f.agent(nil)
	f.policy(requester, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(1) }))
	tr, err := f.spend(requester, 5)
	f.must(err)
	for _, a := range []domain.Actor{agent, below} {
		k, err := f.s.CreateKey(f.ctx, f.op, a.Principal.ID, domain.CreateKey{Name: "k"})
		f.must(err)
		got, err := f.s.Authenticate(f.ctx, k.Secret)
		f.must(err)
		if got.Can(domain.ScopeAgentsManage) || got.Can(domain.ScopeApprovalsDecide) || !got.Can(domain.ScopeLedgerRead) {
			t.Errorf("%s holds %v", a.Principal.Kind, got.Principal.Scopes)
		}
		// Even an actor that still claims the scopes gets nowhere: services look again.
		_, err = f.s.CreatePrincipal(f.ctx, a, domain.CreatePrincipal{Name: "x"})
		f.code(err, domain.CodeForbidden)
		_, err = f.s.HaltWorkspace(f.ctx, a, "")
		f.code(err, domain.CodeForbidden)
		_, err = f.s.DecideApproval(f.ctx, a, tr.ApprovalID, domain.DecideApproval{Approve: true})
		f.code(err, domain.CodeForbidden)
	}
}

// waits runs fn while a transaction holds what hold took, checks that fn waits, and then lets go.
func (f *fixture) waits(what string, hold func(tx pgx.Tx) error, fn func() error) error {
	f.Helper()
	done := make(chan error, 1)
	f.must(f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error {
		if err := hold(tx); err != nil {
			return err
		}
		go func() { done <- fn() }()
		select {
		case err := <-done:
			done <- err
			f.Errorf("%s did not wait: %v", what, err)
		case <-time.After(250 * time.Millisecond):
		}
		return nil
	}))
	return <-done
}

func TestRevocationWaitsForActionsOfTheCaller(t *testing.T) {
	f := setup(t)
	for name, action := range map[string]func(m, x domain.Actor) error{
		"create key": func(m, x domain.Actor) error {
			_, err := f.s.CreateKey(f.ctx, m, x.Principal.ID, domain.CreateKey{Name: "k"})
			return err
		},
		"create child": func(m, x domain.Actor) error {
			_, err := f.s.CreatePrincipal(f.ctx, m, domain.CreatePrincipal{Name: "c", ParentID: x.Principal.ID})
			return err
		},
	} {
		for kind, stop := range map[string]func(id string) error{
			"revoke": func(id string) error { _, err := f.s.RevokePrincipal(f.ctx, f.op, id); return err },
			"freeze": func(id string) error { _, err := f.s.FreezePrincipal(f.ctx, f.op, id, ""); return err },
		} {
			m := f.actor(domain.PrincipalService, nil, domain.ScopeAgentsManage)
			x := f.actor(domain.PrincipalService, nil)
			acted := make(chan error, 1)
			// The row lock stalls the action after it checked its caller. The stop must then wait.
			err := f.waits(kind+" during "+name, func(tx pgx.Tx) error {
				if _, err := tx.Exec(f.ctx, `SELECT 1 FROM lf.principals WHERE id = $1 FOR UPDATE`, x.Principal.ID); err != nil {
					return err
				}
				go func() { acted <- action(m, x) }()
				time.Sleep(250 * time.Millisecond)
				return nil
			}, func() error { return stop(m.Principal.ID) })
			f.must(err)
			f.must(<-acted) // it finished first
			f.code(action(m, x), domain.CodeForbidden)
		}
	}
}

func TestPolicyChangeWaitsForAdmittedTransfers(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	child := f.agent(&root)
	f.policy(root, usd(nil))
	admit := func(tx pgx.Tx) error { _, err := f.s.Admit(f.ctx, tx, f.request(child, 50)); return err }
	f.must(f.waits("put policy", admit, func() error {
		_, err := f.s.PutPolicy(f.ctx, f.op, root.Principal.ID, usd(func(r *domain.Rule) { r.MaxTransfer = amt(10) }))
		return err
	}))
	_, err := f.spend(child, 50)
	f.code(err, domain.CodePolicyMaxTransfer)
	f.policy(root, usd(nil))
	f.must(f.waits("delete policy", admit, func() error { return f.s.DeletePolicy(f.ctx, f.op, root.Principal.ID) }))
	_, err = f.spend(child, 50)
	f.code(err, domain.CodePolicyDenied)
}

// Callers that stop each other take the same gates in opposite roles.
func TestManagersFreezingEachOther(t *testing.T) {
	f := setup(t)
	a := f.actor(domain.PrincipalService, nil, domain.ScopeAgentsManage)
	b := f.actor(domain.PrincipalService, nil, domain.ScopeAgentsManage)
	for range 15 {
		var wg sync.WaitGroup
		var ok atomic.Int64
		for _, pair := range [][2]domain.Actor{{a, b}, {b, a}} {
			wg.Go(func() {
				_, err := f.s.FreezePrincipal(f.ctx, pair[0], pair[1].Principal.ID, "")
				if err == nil {
					ok.Add(1)
				} else if !domain.IsCode(err, domain.CodeForbidden) {
					t.Errorf("unexpected: %v", err)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 1 {
			t.Fatalf("%d of two managers froze the other, want exactly 1: a frozen one cannot act", ok.Load())
		}
		for _, x := range []domain.Actor{a, b} {
			_, err := f.s.UnfreezePrincipal(f.ctx, f.op, x.Principal.ID)
			f.must(err)
		}
	}
	f.noDeadlocks()
}

// noDeadlocks fails if PostgreSQL broke a deadlock, which a retry would otherwise hide.
func (f *fixture) noDeadlocks() {
	f.Helper()
	time.Sleep(1200 * time.Millisecond) // backends report their statistics once a second
	if n := f.count(`SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`); n != 0 {
		f.Errorf("%d deadlocks", n)
	}
}

func TestTheStrongestFreezeIsKept(t *testing.T) {
	f := setup(t)
	service, manage, delegate := domain.PrincipalService, domain.ScopeAgentsManage, domain.ScopeAgentsDelegate
	root := f.actor(service, nil, delegate, manage)
	mid := f.actor(service, &root, delegate, manage)
	target := f.agent(&mid)
	admin := f.actor(domain.PrincipalHuman, nil, manage)
	peer := f.actor(domain.PrincipalHuman, nil, manage)
	id := target.Principal.ID
	freeze := func(a domain.Actor) (domain.Principal, error) { return f.s.FreezePrincipal(f.ctx, a, id, "r") }
	unfreeze := func(a domain.Actor) error { _, err := f.s.UnfreezePrincipal(f.ctx, a, id); return err }
	events := func() int64 {
		return f.count(`SELECT count(*) FROM lf.events WHERE type = 'agent.frozen' AND subject_id = $1`, id)
	}
	takes := func(a domain.Actor, takeOver bool) {
		t.Helper()
		before := events()
		p, err := freeze(a)
		if !takeOver {
			if e := f.code(err, domain.CodeInvalidState); e.Status != 409 || e.Details["frozen_by"] == "" || e.Details["frozen_by"] == actorID(a) || events() != before {
				t.Errorf("refused take-over: %v, details %v, %d events", e, e.Details, events()-before)
			}
			return
		}
		f.must(err)
		if p.FrozenBy != actorID(a) || events() != before+1 {
			t.Errorf("frozen by %s with %d new events, want %s and 1", p.FrozenBy, events()-before, actorID(a))
		}
	}
	_, err := freeze(target) // itself
	f.must(err)
	takes(mid, true)
	_, err = freeze(mid) // repeating changes nothing
	f.must(err)
	if n := events(); n != 2 {
		t.Errorf("%d events after a repeat, want 2", n)
	}
	takes(peer, false) // managers do not outrank each other
	takes(target, false)
	takes(root, true) // the ancestor of mid
	f.code(unfreeze(mid), domain.CodeForbidden)
	takes(mid, false)
	takes(admin, false)
	f.must(unfreeze(admin)) // though any manager may lift another's freeze

	boss := f.agent(nil, delegate)
	id = f.agent(&boss).Principal.ID
	takes(boss, true)
	takes(admin, true) // a manager outranks a delegate
	takes(boss, false)
	takes(peer, false)
	f.code(unfreeze(boss), domain.CodeForbidden)
	takes(f.op, true)
	takes(admin, false)
	f.code(unfreeze(admin), domain.CodeForbidden)
	f.must(unfreeze(f.op))

	// The same for halts.
	halt := func(a domain.Actor) error { _, err := f.s.HaltWorkspace(f.ctx, a, "r"); return err }
	f.must(halt(admin))
	if e := f.code(halt(peer), domain.CodeInvalidState); e.Details["halted_by"] != admin.Principal.ID {
		t.Errorf("details %v", e.Details)
	}
	f.must(halt(f.op))
	f.code(halt(admin), domain.CodeInvalidState)
	_, err = f.s.ResumeWorkspace(f.ctx, admin)
	f.code(err, domain.CodeForbidden)
	if n := f.count(`SELECT count(*) FROM lf.events WHERE type = 'workspace.halted'`); n != 2 {
		t.Errorf("%d halts recorded, want 2", n)
	}
}

func TestActAsHumanLeavesADelegatedPersonAlone(t *testing.T) {
	f := setup(t)
	parent := f.actor(domain.PrincipalService, nil, domain.ScopeAll)
	h, err := f.s.CreatePrincipal(f.ctx, f.op, domain.CreatePrincipal{
		Kind: domain.PrincipalHuman, Name: "Ada", ExternalID: "u1", ParentID: parent.Principal.ID, Scopes: []string{domain.ScopeTransfersRead}})
	f.must(err)
	_, err = f.s.ActAsHuman(f.ctx, f.op, "u1", "Eve", []string{domain.ScopeAll})
	f.code(err, domain.CodeConflict)
	got, err := f.s.GetPrincipal(f.ctx, f.op, h.ID)
	f.must(err)
	if got.Name != h.Name || !reflect.DeepEqual(got.Scopes, h.Scopes) || f.count(`SELECT count(*) FROM lf.events WHERE type = $1`, eventAgentUpdated) != 0 {
		t.Errorf("a refused call changed %+v into %+v", h, got)
	}
}

func TestReleaseReturnsTheCountOnce(t *testing.T) {
	f := setup(t)
	a := f.agent(nil)
	f.policy(a, usd(nil))
	held, _, err := f.submit(f.request(a, 10), domain.ModeHold)
	f.must(err)
	_, err = f.spend(a, 7)
	f.must(err)
	for range 3 {
		for _, back := range []map[string]domain.Amount{{"USD": domain.NewAmount(10)}, nil, {"USD": {}}} {
			err := f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error { return f.s.Release(f.ctx, tx, held, back, true) })
			if back["USD"].IsZero() {
				f.must(err)
			}
			f.wantUsed(a, "lifetime", store.Now(), "7/1")
		}
	}
}

func TestPreviewAgreesWithAdmitInFull(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	mid := f.agent(&root)
	leaf := f.agent(&mid)
	f.policy(root, usd(func(r *domain.Rule) {
		r.DailyLimit, r.HourlyLimit, r.ApprovalAbove, r.MaxTransfersPerHour = amt(700), amt(500), amt(40), num(16)
	}))
	f.policy(leaf, with(usd(func(r *domain.Rule) {
		r.MaxTransfer, r.HourlyLimit, r.ApprovalAbove, r.ApprovalTTLSeconds = amt(60), amt(300), amt(30), num(60)
		r.DailyLimit, r.MaxTransfersPerHour = amt(700), num(16)
	}), func(p *domain.PolicyDocument) { p.RequireIntent = true }))
	check := func(req domain.AdmissionRequest) domain.PolicyOutcome {
		t.Helper()
		preview, previewErr := f.s.Preview(f.ctx, f.db.Pool, req)
		_, adm, err := f.submit(req, domain.ModePost)
		got := domain.PolicyOutcome{Decision: adm.Decision, Code: adm.Code, Message: preview.Message, Details: adm.Details}
		if err != nil {
			e := domain.AsError(err)
			got = domain.PolicyOutcome{Decision: domain.DecisionDenied, Code: e.Code, Message: e.Message, Details: e.Details}
			if previewErr != nil {
				if p := domain.AsError(previewErr); p.Code != e.Code || p.Message != e.Message {
					t.Errorf("preview failed with %v, admit with %v", p, e)
				}
				return got
			}
		}
		if previewErr != nil || !reflect.DeepEqual(got, preview) {
			t.Errorf("preview %+v (%v)\nadmit   %+v", preview, previewErr, got)
		}
		return got
	}
	rng := rand.New(rand.NewPCG(5, 6))
	seen := map[domain.Code]int{}
	for i := range 90 {
		req := f.request([]domain.Actor{root, mid, leaf}[i%3], 1+rng.Int64N(70))
		req.Now = testNow
		if i%5 > 0 {
			req.Intent = &domain.Intent{Rationale: "r"}
		}
		out := check(req)
		seen[out.Code]++
		if out.Decision != domain.DecisionAllowed && out.Details["principal_id"] != root.Principal.ID && out.Details["principal_id"] != leaf.Principal.ID {
			t.Errorf("names %v", out.Details["principal_id"])
		}
	}
	for _, code := range []domain.Code{"", "approval_required", domain.CodePolicyIntentRequired, domain.CodePolicyMaxTransfer} {
		if seen[code] == 0 {
			t.Errorf("no case of %q: %v", code, seen)
		}
	}
	if seen[domain.CodePolicyVelocity]+seen[domain.CodePolicyHourlyLimit] == 0 {
		t.Errorf("the budget never ran out: %v", seen)
	}
	if out := check(f.request(f.op, 5)); out.Code != domain.CodeInvalidRequest { // a bare operator
		t.Errorf("bare operator: %+v", out)
	}
	person := f.actor(domain.PrincipalHuman, nil)
	person.Operator = true
	check(f.request(person, 5))
}

func TestDeadlinesAreEnforcedWhenDeciding(t *testing.T) {
	f := setup(t)
	a := f.agent(nil)
	f.policy(a, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(1) }))
	for name, expire := range map[string]string{
		"approval": `UPDATE lf.approvals SET expires_at = now() - interval '1 millisecond' WHERE transfer_id = $1`,
		"hold":     `UPDATE lf.transfers SET expires_at = now() - interval '1 millisecond' WHERE id = $1`,
	} {
		tr, err := f.spend(a, 5)
		f.must(err)
		_, err = f.db.Pool.Exec(f.ctx, expire, tr.ID)
		f.must(err)
		for _, approve := range []bool{true, false} {
			_, err = f.s.DecideApproval(f.ctx, f.op, tr.ApprovalID, domain.DecideApproval{Approve: approve})
			if !domain.IsCode(err, domain.CodeInvalidState) || domain.AsError(err).Details["expired"] != true {
				t.Errorf("%s expired, approve=%v: %v", name, approve, err)
			}
		}
	}
}

// brokenSettler does its work and then fails, the given number of times.
type brokenSettler struct {
	fakeSettler
	left *atomic.Int64
	err  error
}

func (b brokenSettler) SettleApproved(ctx context.Context, tx pgx.Tx, t domain.Transfer, a domain.Actor) (domain.Transfer, error) {
	t, err := b.fakeSettler.SettleApproved(ctx, tx, t, a)
	if b.left.Add(-1) >= 0 {
		return t, b.err
	}
	return t, err
}

func TestFailedSettlementUndoesTheDecision(t *testing.T) {
	f := setup(t)
	a := f.agent(nil)
	f.policy(a, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(1) }))
	tr, err := f.spend(a, 5)
	f.must(err)
	broken := func(times int64, err error) {
		left := new(atomic.Int64)
		left.Store(times)
		f.s.UseSettler(brokenSettler{fakeSettler{f.s}, left, err})
	}
	approved := func() int64 { return f.count(`SELECT count(*) FROM lf.events WHERE type = 'approval.approved'`) }
	boom := errors.New("boom")
	broken(1, boom)
	_, err = f.s.DecideApproval(f.ctx, f.op, tr.ApprovalID, domain.DecideApproval{Approve: true})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	v, err := f.s.GetApproval(f.ctx, f.op, tr.ApprovalID)
	f.must(err)
	if v.Status != domain.ApprovalPending || v.DecidedBy != "" || v.Transfer.Status != domain.StatusAwaitingApproval || approved() != 0 {
		t.Errorf("half a decision stayed: %+v", v)
	}
	broken(2, &pgconn.PgError{Code: "40001"}) // a serialization failure is retried as a whole
	_, err = f.s.DecideApproval(f.ctx, f.op, tr.ApprovalID, domain.DecideApproval{Approve: true})
	f.must(err)
	if approved() != 1 {
		t.Errorf("%d approvals recorded, want 1", approved())
	}
}

// The real ledger and the real policy engine together, with money and budgets checked.
func TestApprovalsWithTheRealLedger(t *testing.T) {
	f := setup(t)
	l := ledger.New(f.db, f.s)
	f.s.UseSettler(l)
	agent := f.agent(nil, domain.ScopeTransfersWrite)
	f.policy(agent, usd(func(r *domain.Rule) { r.ApprovalAbove, r.DailyLimit = amt(100), amt(1000) }))
	person, err := f.s.ActAsHuman(f.ctx, f.op, "u1", "Ada", []string{domain.ScopeApprovalsDecide, domain.ScopeApprovalsRead})
	f.must(err)
	cash := storetest.Account(t, f.db, f.ws, "USD", "0")
	bank := f.actor(domain.PrincipalService, nil, domain.ScopeTransfersWrite)
	pay := func(a domain.Actor, from, to string, amount int64, mode domain.TransferMode) domain.Transfer {
		t.Helper()
		tr, _, err := l.CreateTransfer(f.ctx, a, domain.CreateTransfer{Reference: store.NewID("ref"), Source: from, Destination: to, Asset: "USD", Amount: amt(amount), Mode: mode})
		f.must(err)
		return tr
	}
	balance := func(want string) {
		t.Helper()
		var got string
		f.must(f.db.Pool.QueryRow(f.ctx, `SELECT (posted_credits - posted_debits) || '/' || held_debits FROM lf.accounts WHERE id = $1`, cash).Scan(&got))
		if got != want {
			t.Errorf("balance/held %s, want %s", got, want)
		}
	}
	decide := func(tr domain.Transfer, approve bool) domain.Approval {
		t.Helper()
		if tr.Status != domain.StatusAwaitingApproval {
			t.Fatalf("status %s", tr.Status)
		}
		v, err := f.s.DecideApproval(f.ctx, person, tr.ApprovalID, domain.DecideApproval{Approve: approve})
		f.must(err)
		return v
	}
	now := store.Now()
	pay(bank, f.src, cash, 1000, domain.ModePost)

	first := pay(agent, cash, f.dst, 150, domain.ModePost)
	balance("1000/150")
	if v := decide(first, true); v.Transfer.Status != domain.StatusPosted || v.Transfer.Legs[0].Captured.String() != "150" {
		t.Errorf("approved %+v", v.Transfer)
	}
	balance("850/0")
	if v, err := f.s.DecideApproval(f.ctx, person, first.ApprovalID, domain.DecideApproval{Approve: true}); err != nil || v.Transfer.Status != domain.StatusPosted {
		t.Errorf("repeat: %+v %v", v, err)
	}
	balance("850/0")

	if v := decide(pay(agent, cash, f.dst, 200, domain.ModePost), false); v.Transfer.Status != domain.StatusRejected {
		t.Errorf("rejected %+v", v.Transfer)
	}
	balance("850/0")
	f.wantUsed(agent, "day", now, "150/1")

	hold := pay(agent, cash, f.dst, 300, domain.ModeHold)
	_, err = l.CaptureTransfer(f.ctx, agent, hold.ID, domain.CaptureTransfer{})
	f.code(err, domain.CodePolicyApprovalPending)
	if v := decide(hold, true); v.Transfer.Status != domain.StatusHeld {
		t.Errorf("approved hold %+v", v.Transfer)
	}
	// Part captured, then released: the money comes back, the transfer still counts.
	part := domain.CaptureTransfer{Reference: "part", KeepOpen: true, Legs: []domain.LegAmount{{Amount: domain.NewAmount(100)}}}
	_, err = l.CaptureTransfer(f.ctx, agent, hold.ID, part)
	f.must(err)
	f.wantUsed(agent, "day", now, "450/2")
	_, err = l.ReleaseTransfer(f.ctx, agent, hold.ID)
	f.must(err)
	balance("750/0")
	f.wantUsed(agent, "day", now, "250/2")

	// Part captured, and the last part captured too: nothing is released, so nothing comes back.
	hold = pay(agent, cash, f.dst, 90, domain.ModeHold)
	part.Legs[0].Amount = domain.NewAmount(40)
	_, err = l.CaptureTransfer(f.ctx, agent, hold.ID, part)
	f.must(err)
	_, err = l.CaptureTransfer(f.ctx, agent, hold.ID, domain.CaptureTransfer{})
	f.must(err)
	balance("660/0")
	f.wantUsed(agent, "day", now, "340/3")

	// A hold released untouched gives back both money and count.
	_, err = l.ReleaseTransfer(f.ctx, agent, pay(agent, cash, f.dst, 80, domain.ModeHold).ID)
	f.must(err)
	f.wantUsed(agent, "day", now, "340/3")

	// Releasing while the approval waits cancels it.
	waiting := pay(agent, cash, f.dst, 120, domain.ModePost)
	_, err = l.ReleaseTransfer(f.ctx, agent, waiting.ID)
	f.must(err)
	_, err = f.s.DecideApproval(f.ctx, person, waiting.ApprovalID, domain.DecideApproval{Approve: true})
	f.code(err, domain.CodeInvalidState)
	balance("660/0")
	f.wantUsed(agent, "day", now, "340/3")
}
