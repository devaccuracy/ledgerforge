package policy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// fakeSettler stands in for the ledger: it moves statuses and budget, not account balances.
type fakeSettler struct{ s *Service }

func (f fakeSettler) LockTransfer(ctx context.Context, tx pgx.Tx, ws, id string) (domain.Transfer, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM lf.transfers WHERE workspace_id = $1 AND id = $2 FOR UPDATE`, ws, id); err != nil {
		return domain.Transfer{}, err
	}
	one := []domain.Approval{{TransferID: id}}
	if err := attachTransfers(ctx, tx, ws, one); err != nil {
		return domain.Transfer{}, err
	}
	if one[0].Transfer == nil {
		return domain.Transfer{}, domain.NotFound("transfer", id)
	}
	return *one[0].Transfer, nil
}

func (f fakeSettler) set(ctx context.Context, tx pgx.Tx, t domain.Transfer, status domain.TransferStatus) (domain.Transfer, error) {
	t.Status = status
	_, err := tx.Exec(ctx, `UPDATE lf.transfers SET status = $2 WHERE id = $1`, t.ID, status)
	return t, err
}

func (f fakeSettler) SettleApproved(ctx context.Context, tx pgx.Tx, t domain.Transfer, a domain.Actor) (domain.Transfer, error) {
	return f.set(ctx, tx, t, domain.StatusPosted)
}

func (f fakeSettler) RejectHeld(ctx context.Context, tx pgx.Tx, t domain.Transfer, a domain.Actor) (domain.Transfer, error) {
	back := map[string]domain.Amount{}
	for _, sum := range totals(t.Legs) {
		back[sum.Asset] = sum.Total
	}
	if err := f.s.Release(ctx, tx, t, back, true); err != nil {
		return t, err
	}
	return f.set(ctx, tx, t, domain.StatusRejected)
}

type fixture struct {
	*testing.T
	ctx      context.Context
	db       *store.DB
	s        *Service
	ws       string
	op       domain.Actor
	src, dst string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	t.Parallel()
	db := storetest.New(t)
	s := New(db)
	s.UseSettler(fakeSettler{s})
	f := &fixture{T: t, ctx: context.Background(), db: db, s: s}
	f.ws = storetest.Workspace(t, db)
	f.op = domain.Actor{WorkspaceID: f.ws, Operator: true}
	f.src, f.dst = storetest.Account(t, db, f.ws, "USD", ""), storetest.Account(t, db, f.ws, "USD", "")
	return f
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) code(err error, want domain.Code) *domain.Error {
	f.Helper()
	if !domain.IsCode(err, want) {
		f.Fatalf("got %v, want %s", err, want)
	}
	return domain.AsError(err)
}

func (f *fixture) agent(parent *domain.Actor, scopes ...string) domain.Actor {
	f.Helper()
	return f.actor(domain.PrincipalAgent, parent, scopes...)
}

func (f *fixture) actor(kind domain.PrincipalKind, parent *domain.Actor, scopes ...string) domain.Actor {
	f.Helper()
	return storetest.Actor(f.T, f.db, f.ws, kind, parent, append([]string{}, scopes...)...)
}

func (f *fixture) policy(a domain.Actor, doc domain.PolicyDocument) {
	f.Helper()
	_, err := f.s.PutPolicy(f.ctx, f.op, a.Principal.ID, doc, nil)
	f.must(err)
}

func (f *fixture) request(a domain.Actor, amount int64) domain.AdmissionRequest {
	return domain.AdmissionRequest{
		Actor: a, TransferID: store.NewID(store.PrefixTransfer), Reference: store.NewID("ref"), Now: store.Now(),
		Legs: []domain.Leg{{Source: f.src, Destination: f.dst, Asset: "USD", Amount: domain.NewAmount(amount)}},
	}
}

// submit does what the ledger does: admit, insert the transfer, open an approval if needed,
// and record a refusal after the rollback.
func (f *fixture) submit(req domain.AdmissionRequest, mode domain.TransferMode) (domain.Transfer, domain.Admission, error) {
	t := domain.Transfer{ID: req.TransferID, Legs: req.Legs, InitiatedBy: req.Actor.Principal.ID, Reference: req.Reference}
	var adm domain.Admission
	err := f.db.InWorkspace(f.ctx, req.Actor.WorkspaceID, func(tx pgx.Tx) error {
		var err error
		if adm, err = f.s.Admit(f.ctx, tx, req); err != nil {
			return err
		}
		t.AdmissionID, t.Status = adm.ID, domain.StatusPosted
		if mode == domain.ModeHold {
			t.Status = domain.StatusHeld
		}
		if adm.Decision == domain.DecisionApprovalRequired {
			t.Status = domain.StatusAwaitingApproval
		}
		if _, err := tx.Exec(f.ctx, `INSERT INTO lf.transfers (id, workspace_id, reference, fingerprint, kind, mode, status, initiated_by, admission_id, effective_at)
			VALUES ($1, $2, $3, '\x00', 'transfer', $4, $5, $6, $7, now())`, t.ID, req.Actor.WorkspaceID, req.Reference, mode, t.Status, t.InitiatedBy, adm.ID); err != nil {
			return err
		}
		for i, l := range req.Legs {
			if _, err := tx.Exec(f.ctx, `INSERT INTO lf.transfer_legs (workspace_id, transfer_id, leg_no, source_account_id, destination_account_id, asset, amount)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, req.Actor.WorkspaceID, t.ID, i, l.Source, l.Destination, l.Asset, l.Amount); err != nil {
				return err
			}
		}
		if adm.Decision == domain.DecisionApprovalRequired {
			v, err := f.s.OpenApproval(f.ctx, tx, adm, t.ID)
			t.ApprovalID = v.ID
			return err
		}
		return nil
	})
	if e := (*domain.Error)(nil); errors.As(err, &e) && strings.HasPrefix(string(e.Code), "policy_") {
		err = errors.Join(err, f.s.RecordDenial(f.ctx, req, e))
	}
	return t, adm, err
}

func (f *fixture) spend(a domain.Actor, amount int64) (domain.Transfer, error) {
	t, _, err := f.submit(f.request(a, amount), domain.ModePost)
	return t, err
}

func (f *fixture) count(sql string, args ...any) (n int64) {
	f.Helper()
	f.must(f.db.Pool.QueryRow(f.ctx, sql, args...).Scan(&n))
	return n
}

// used reads one budget window as "amount/transfers".
func (f *fixture) used(a domain.Actor, window string, at time.Time) string {
	f.Helper()
	var amount domain.Amount
	var n int64
	err := f.db.Pool.QueryRow(f.ctx, `SELECT used, transfers FROM lf.policy_usage WHERE principal_id = $1 AND asset = 'USD' AND window_kind = $2 AND window_start = $3`,
		a.Principal.ID, window, windowStart(window, at)).Scan(&amount, &n)
	if errors.Is(err, pgx.ErrNoRows) {
		return "none"
	}
	f.must(err)
	return fmt.Sprintf("%s/%d", amount, n)
}

func (f *fixture) wantUsed(a domain.Actor, window string, at time.Time, want string) {
	f.Helper()
	if got := f.used(a, window, at); got != want {
		f.Errorf("%s of %s: used %s, want %s", window, a.Principal.Name, got, want)
	}
}

func TestEveryRefusalCodeIsRecorded(t *testing.T) {
	f := setup(t)
	yesterday := store.Now().Add(-48 * time.Hour)
	tests := []struct {
		name  string
		doc   *domain.PolicyDocument
		prior int64 // spent earlier in the same window
		setup func(a domain.Actor)
		code  domain.Code
	}{
		{"no policy", nil, 0, nil, domain.CodePolicyDenied},
		{"deny all", &domain.PolicyDocument{DenyAll: true}, 0, nil, domain.CodePolicyDenied},
		{"frozen", ptr(usd(nil)), 0, func(a domain.Actor) {
			_, err := f.s.FreezePrincipal(f.ctx, f.op, a.Principal.ID, "x")
			f.must(err)
		}, domain.CodePolicyFrozen},
		{"intent", ptr(with(usd(nil), func(p *domain.PolicyDocument) { p.RequireIntent = true })), 0, nil, domain.CodePolicyIntentRequired},
		{"asset", &domain.PolicyDocument{Rules: []domain.Rule{{Asset: "EUR"}}}, 0, nil, domain.CodePolicyAssetNotAllowed},
		{"account", ptr(with(usd(nil), func(p *domain.PolicyDocument) { p.SourceAccounts = []string{f.dst} })), 0, nil, domain.CodePolicyAccountNotAllowed},
		{"max", ptr(usd(func(r *domain.Rule) { r.MaxTransfer = amt(9) })), 0, nil, domain.CodePolicyMaxTransfer},
		{"hourly", ptr(usd(func(r *domain.Rule) { r.HourlyLimit = amt(19) })), 10, nil, domain.CodePolicyHourlyLimit},
		{"daily", ptr(usd(func(r *domain.Rule) { r.DailyLimit = amt(19) })), 10, nil, domain.CodePolicyDailyLimit},
		{"lifetime", ptr(usd(func(r *domain.Rule) { r.LifetimeLimit = amt(19) })), 10, nil, domain.CodePolicyLifetimeLimit},
		{"velocity", ptr(usd(func(r *domain.Rule) { r.MaxTransfersPerHour = num(1) })), 1, nil, domain.CodePolicyVelocity},
		{"halted", ptr(usd(nil)), 0, func(domain.Actor) {
			_, err := f.s.HaltWorkspace(f.ctx, f.op, "incident")
			f.must(err)
		}, domain.CodePolicyWorkspaceHalted},
	}
	for _, tt := range tests {
		a := f.agent(nil)
		if tt.doc != nil {
			f.policy(a, *tt.doc)
		}
		if tt.prior > 0 {
			req := f.request(a, tt.prior)
			req.Now = yesterday
			_, _, err := f.submit(req, domain.ModePost)
			f.must(err)
		}
		if tt.setup != nil {
			tt.setup(a)
		}
		req := f.request(a, 10)
		req.Now = yesterday
		preview, err := f.s.Preview(f.ctx, f.db.Pool, req)
		f.must(err)
		_, _, err = f.submit(req, domain.ModePost)
		e := f.code(err, tt.code)
		if preview.Code != tt.code || preview.Message != e.Message {
			t.Errorf("%s: preview said %s %q, the decision %s %q", tt.name, preview.Code, preview.Message, e.Code, e.Message)
		}
		list, err := f.s.ListAdmissions(f.ctx, a, domain.AdmissionFilter{Decision: domain.DecisionDenied})
		f.must(err)
		if len(list.Data) != 1 || list.Data[0].Code != tt.code || list.Data[0].Reference != req.Reference || list.Data[0].Details["rule"] == nil {
			t.Errorf("%s: recorded %+v", tt.name, list.Data)
		}
		if n := f.count(`SELECT count(*) FROM lf.events WHERE type = 'policy.denied' AND subject_id = $1`, a.Principal.ID); n != 1 {
			t.Errorf("%s: %d policy.denied events", tt.name, n)
		}
		if tt.prior > 0 {
			f.wantUsed(a, "day", yesterday, fmt.Sprintf("%d/1", tt.prior))
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestPathChargingAndReleaseAcrossWindows(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	child := f.agent(&root)
	leaf := f.agent(&child) // has no policy of its own and is still charged
	f.policy(root, usd(func(r *domain.Rule) { r.DailyLimit = amt(1000) }))
	f.policy(child, usd(func(r *domain.Rule) { r.DailyLimit = amt(500) }))

	then := time.Date(2026, 1, 31, 23, 59, 0, 0, time.UTC)
	req := f.request(leaf, 100)
	req.Now = then
	req.Legs = append(req.Legs, req.Legs[0]) // two legs, one transfer
	held, _, err := f.submit(req, domain.ModeHold)
	f.must(err)
	next := f.request(leaf, 7)
	next.Now = then.Add(2 * time.Minute) // the next hour, day and month
	_, _, err = f.submit(next, domain.ModePost)
	f.must(err)
	for _, a := range []domain.Actor{root, child, leaf} {
		f.wantUsed(a, "hour", then, "200/1")
		f.wantUsed(a, "day", then, "200/1")
		f.wantUsed(a, "day", next.Now, "7/1")
		f.wantUsed(a, "lifetime", then, "207/2")
	}

	release := func(t domain.Transfer, amount int64, final bool) error {
		return f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error {
			return f.s.Release(f.ctx, tx, t, map[string]domain.Amount{"USD": domain.NewAmount(amount)}, final)
		})
	}
	f.must(release(held, 50, false))
	for _, a := range []domain.Actor{root, child, leaf} {
		f.wantUsed(a, "hour", then, "150/1")
		f.wantUsed(a, "day", next.Now, "7/1") // the current window is untouched
	}
	if release(held, 151, true) == nil {
		t.Error("released more than was charged")
	}
	f.must(release(held, 150, true))
	for _, a := range []domain.Actor{root, child, leaf} {
		f.wantUsed(a, "hour", then, "0/0")
		f.wantUsed(a, "lifetime", then, "7/1")
	}

	// After a partial capture the amount comes back but the transfer still counts.
	req = f.request(leaf, 40)
	req.Now = then
	captured, _, err := f.submit(req, domain.ModeHold)
	f.must(err)
	f.must(release(captured, 30, true))
	f.wantUsed(root, "day", then, "10/1")

	// An unrestricted service has no budget to charge.
	service := f.actor(domain.PrincipalService, nil)
	_, err = f.spend(service, 5)
	f.must(err)
	f.wantUsed(service, "lifetime", then, "none")
}

func TestSiblingsRaceForTheLastOfASharedBudget(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	siblings := []domain.Actor{f.agent(&root), f.agent(&root)}
	f.policy(root, usd(func(r *domain.Rule) { r.DailyLimit = amt(100) }))
	var ok, refused atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 48 { // no usage row exists yet, so this also races for first use
		wg.Go(func() {
			<-start
			_, err := f.spend(siblings[i%2], 7)
			switch {
			case err == nil:
				ok.Add(1)
			case domain.IsCode(err, domain.CodePolicyDailyLimit):
				refused.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if ok.Load() != 14 || refused.Load() != 34 {
		t.Errorf("%d allowed and %d refused, want 14 and 34", ok.Load(), refused.Load())
	}
	f.wantUsed(root, "day", store.Now(), "98/14")
	if n := f.count(`SELECT sum(used)::bigint FROM lf.policy_usage WHERE window_kind = 'day' AND principal_id = ANY($1)`,
		[]string{siblings[0].Principal.ID, siblings[1].Principal.ID}); n != 98 {
		t.Errorf("siblings were charged %d in total, want 98", n)
	}
	if n := f.count(`SELECT count(*) FROM lf.admissions WHERE decision = 'denied'`); n != 34 {
		t.Errorf("%d refusals recorded, want 34", n)
	}
}

// stopDuringTraffic keeps many overlapping transfers going, stops them with stop, and checks
// that nothing commits after stop returned, and that it returned promptly.
func stopDuringTraffic(t *testing.T, code domain.Code, stop func(f *fixture, root domain.Actor) error) {
	f := setup(t)
	root := f.agent(nil)
	child := f.agent(&root)
	f.policy(root, usd(nil))
	var stopped atomic.Bool
	var late, before atomic.Int64
	quit := make(chan struct{})
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			for {
				select {
				case <-quit:
					return
				default:
				}
				err := f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error {
					// CheckSettle takes the same gates without the budget rows, so these
					// transactions overlap all the time.
					if err := f.s.CheckSettle(f.ctx, tx, domain.Transfer{ID: "trf_x", InitiatedBy: child.Principal.ID}, child); err != nil {
						return err
					}
					time.Sleep(15 * time.Millisecond)
					if stopped.Load() {
						late.Add(1)
					}
					return nil
				})
				if err == nil {
					before.Add(1)
				} else if !domain.IsCode(err, code) {
					t.Errorf("unexpected: %v", err)
				}
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-quit:
					return
				default:
				}
				if _, err := f.spend(child, 1); err != nil && !domain.IsCode(err, code) {
					t.Errorf("unexpected: %v", err)
				}
			}
		})
	}
	time.Sleep(300 * time.Millisecond)
	begin := time.Now()
	f.must(stop(f, root))
	stopped.Store(true)
	took := time.Since(begin)
	spent := f.used(child, "lifetime", store.Now())
	time.Sleep(200 * time.Millisecond)
	close(quit)
	wg.Wait()
	if late.Load() > 0 {
		t.Errorf("%d transactions were still open after the stop returned", late.Load())
	}
	if after := f.used(child, "lifetime", store.Now()); after != spent {
		t.Errorf("spending went from %s to %s after the stop returned", spent, after)
	}
	if before.Load() == 0 || spent == "none" {
		t.Error("no traffic before the stop, so the test proved nothing")
	}
	if took > 3*time.Second {
		t.Errorf("the stop waited %s for steady traffic", took)
	}
	t.Logf("stopped in %s after %d settlements and spending %s", took, before.Load(), spent)
}

func TestFreezeDuringTraffic(t *testing.T) {
	stopDuringTraffic(t, domain.CodePolicyFrozen, func(f *fixture, root domain.Actor) error {
		_, err := f.s.FreezePrincipal(f.ctx, f.op, root.Principal.ID, "stop")
		return err
	})
}

func TestHaltDuringTraffic(t *testing.T) {
	stopDuringTraffic(t, domain.CodePolicyWorkspaceHalted, func(f *fixture, _ domain.Actor) error {
		_, err := f.s.HaltWorkspace(f.ctx, f.op, "stop")
		return err
	})
}

func TestFreezeWaitsForAdmittedTransferAndStopsTheNext(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	child := f.agent(&root)
	f.policy(root, usd(nil))
	frozen := make(chan error, 1)
	err := f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error {
		if _, err := f.s.Admit(f.ctx, tx, f.request(child, 1)); err != nil {
			return err
		}
		go func() {
			_, err := f.s.FreezePrincipal(f.ctx, f.op, root.Principal.ID, "stop")
			frozen <- err
		}()
		select {
		case err := <-frozen:
			t.Errorf("the freeze returned while a transfer was open: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
		_, err := f.s.Admit(f.ctx, tx, f.request(child, 1)) // a batch goes on past the waiting freeze
		return err
	})
	f.must(err)
	f.must(<-frozen)
	_, err = f.spend(child, 1)
	if e := f.code(err, domain.CodePolicyFrozen); e.Details["principal_id"] != root.Principal.ID {
		t.Errorf("details %v do not name the frozen ancestor", e.Details)
	}
	f.wantUsed(root, "lifetime", store.Now(), "2/2")
}

func TestFreezeAuthority(t *testing.T) {
	f := setup(t)
	root := f.actor(domain.PrincipalService, nil, domain.ScopeAgentsDelegate)
	child := f.actor(domain.PrincipalService, &root, domain.ScopeAgentsDelegate)
	leaf := f.agent(&child)
	admin := f.actor(domain.PrincipalHuman, nil, domain.ScopeAgentsManage)
	managed := f.actor(domain.PrincipalService, &root, domain.ScopeAgentsManage) // manages the workspace from inside root's tree
	freeze := func(a, target domain.Actor) error {
		_, err := f.s.FreezePrincipal(f.ctx, a, target.Principal.ID, "why")
		return err
	}
	unfreeze := func(a, target domain.Actor) error {
		_, err := f.s.UnfreezePrincipal(f.ctx, a, target.Principal.ID)
		return err
	}
	by := func(target domain.Actor) string {
		p, err := f.s.GetPrincipal(f.ctx, f.op, target.Principal.ID)
		f.must(err)
		return p.FrozenBy
	}

	f.code(freeze(child, root), domain.CodeForbidden)
	f.code(freeze(leaf, child), domain.CodeForbidden)
	f.must(freeze(leaf, leaf)) // itself, without any scope
	f.code(unfreeze(leaf, leaf), domain.CodeForbidden)
	f.must(unfreeze(child, leaf))

	f.must(freeze(root, leaf))
	f.code(unfreeze(child, leaf), domain.CodeForbidden) // set by child's ancestor
	if e := f.code(freeze(child, leaf), domain.CodeInvalidState); e.Details["frozen_by"] != root.Principal.ID || by(leaf) != root.Principal.ID {
		t.Errorf("a weaker freeze: %v, frozen by %s", e, by(leaf))
	}
	f.must(freeze(f.op, leaf)) // a stronger one does replace it
	f.code(unfreeze(root, leaf), domain.CodeForbidden)
	f.code(unfreeze(admin, leaf), domain.CodeForbidden)
	f.must(unfreeze(f.op, leaf))

	f.must(freeze(admin, leaf))
	f.code(unfreeze(root, leaf), domain.CodeForbidden) // delegation does not outrank an admin
	f.must(unfreeze(admin, leaf))

	f.must(freeze(admin, root))
	f.code(unfreeze(managed, root), domain.CodeForbidden) // frozen itself, through its ancestor
	_, err := f.s.CreatePrincipal(f.ctx, managed, domain.CreatePrincipal{Name: "escape"})
	f.code(err, domain.CodeForbidden)
	f.must(unfreeze(admin, root))
	f.must(freeze(managed, managed))
	f.code(unfreeze(managed, managed), domain.CodeForbidden)

	// Halt follows the same rules.
	_, err = f.s.HaltWorkspace(f.ctx, root, "")
	f.code(err, domain.CodeForbidden)
	_, err = f.s.HaltWorkspace(f.ctx, f.op, "")
	f.must(err)
	_, err = f.s.ResumeWorkspace(f.ctx, admin)
	f.code(err, domain.CodeForbidden)
	_, err = f.s.ResumeWorkspace(f.ctx, f.op)
	f.must(err)
	_, err = f.s.HaltWorkspace(f.ctx, admin, "drill")
	f.must(err)
	w, err := f.s.ResumeWorkspace(f.ctx, admin)
	f.must(err)
	if w.HaltedAt != nil || w.HaltedBy != "" {
		t.Errorf("still halted: %+v", w)
	}
}

func TestCheckSettleAndHolds(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	child := f.agent(&root)
	other := f.actor(domain.PrincipalService, nil)
	f.policy(root, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(100) }))
	held, _, err := f.submit(f.request(child, 50), domain.ModeHold)
	f.must(err)
	waiting, _, err := f.submit(f.request(child, 101), domain.ModeHold)
	f.must(err)
	settle := func(tr domain.Transfer, a domain.Actor) error {
		return f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error { return f.s.CheckSettle(f.ctx, tx, tr, a) })
	}
	f.must(settle(held, child))
	f.code(settle(waiting, other), domain.CodePolicyApprovalPending)

	_, err = f.s.FreezePrincipal(f.ctx, f.op, root.Principal.ID, "")
	f.must(err)
	f.code(settle(held, other), domain.CodePolicyFrozen) // the initiator is frozen
	f.code(settle(held, f.op), domain.CodePolicyFrozen)
	// The hold itself can still be released, which returns its budget.
	f.must(f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error {
		return f.s.Release(f.ctx, tx, held, map[string]domain.Amount{"USD": domain.NewAmount(50)}, true)
	}))
	f.wantUsed(root, "lifetime", store.Now(), "101/1")
	_, err = f.s.UnfreezePrincipal(f.ctx, f.op, root.Principal.ID)
	f.must(err)
	_, err = f.s.FreezePrincipal(f.ctx, f.op, other.Principal.ID, "")
	f.must(err)
	f.code(settle(held, other), domain.CodePolicyFrozen) // the actor is frozen
	_, err = f.s.HaltWorkspace(f.ctx, f.op, "")
	f.must(err)
	f.code(settle(held, f.op), domain.CodePolicyWorkspaceHalted)

	close := func() error {
		return f.db.InWorkspace(f.ctx, f.ws, func(tx pgx.Tx) error {
			return f.s.CloseApproval(f.ctx, tx, waiting.ID, domain.ApprovalExpired, "system")
		})
	}
	f.must(close())
	f.must(close()) // no longer pending: nothing to do
	v, err := f.s.GetApproval(f.ctx, child, waiting.ApprovalID)
	f.must(err)
	if v.Status != domain.ApprovalExpired || v.Transfer == nil || v.Transfer.Legs[0].Amount.String() != "101" {
		t.Errorf("approval %+v", v)
	}
	if n := f.count(`SELECT count(*) FROM lf.events WHERE type = 'approval.expired'`); n != 1 {
		t.Errorf("%d approval.expired events, want 1", n)
	}
}

func TestApprovalIndependence(t *testing.T) {
	f := setup(t)
	decide := domain.ScopeApprovalsDecide
	root := f.actor(domain.PrincipalService, nil, decide)
	parent := f.actor(domain.PrincipalService, &root, decide)
	requester := f.actor(domain.PrincipalService, &parent, decide)
	child := f.actor(domain.PrincipalService, &requester, decide)
	sibling := f.actor(domain.PrincipalService, &parent, decide)
	other, third := f.actor(domain.PrincipalHuman, nil, decide), f.actor(domain.PrincipalHuman, nil, decide)
	noScope := f.actor(domain.PrincipalHuman, nil, domain.ScopeAll)
	f.policy(root, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(100) }))
	ask := func() string {
		tr, adm, err := f.submit(f.request(requester, 101), domain.ModePost)
		f.must(err)
		if tr.Status != domain.StatusAwaitingApproval || adm.Code != "approval_required" || adm.Details["principal_id"] != root.Principal.ID {
			t.Fatalf("admission %+v", adm)
		}
		return tr.ApprovalID
	}
	id := ask()
	for name, a := range map[string]domain.Actor{"self": requester, "child": child, "sibling": sibling, "parent": parent, "root": root} {
		for _, approve := range []bool{true, false} {
			_, err := f.s.DecideApproval(f.ctx, a, id, domain.DecideApproval{Approve: approve})
			if !domain.IsCode(err, domain.CodePolicySelfApproval) {
				t.Errorf("%s: got %v, want policy_self_approval", name, err)
			}
		}
		if n := f.count(`SELECT count(*) FROM lf.admissions WHERE principal_id = $1 AND code = 'policy_self_approval' AND transfer_id IS NOT NULL`, a.Principal.ID); n != 2 {
			t.Errorf("%s: %d refusals recorded, want 2", name, n)
		}
	}
	_, err := f.s.DecideApproval(f.ctx, noScope, id, domain.DecideApproval{Approve: true})
	f.code(err, domain.CodeForbidden)

	v, err := f.s.DecideApproval(f.ctx, other, id, domain.DecideApproval{Approve: true, Reason: "checked"})
	f.must(err)
	if v.Status != domain.ApprovalApproved || v.DecidedBy != other.Principal.ID || v.Transfer.Status != domain.StatusPosted {
		t.Errorf("approved %+v", v)
	}
	again, err := f.s.DecideApproval(f.ctx, other, id, domain.DecideApproval{Approve: true})
	f.must(err)
	if again.DecisionReason != "checked" || !again.DecidedAt.Equal(*v.DecidedAt) || again.Transfer.Status != domain.StatusPosted {
		t.Errorf("a repeated decision changed the result: %+v", again)
	}
	_, err = f.s.DecideApproval(f.ctx, other, id, domain.DecideApproval{Approve: false})
	f.code(err, domain.CodeInvalidState)
	_, err = f.s.DecideApproval(f.ctx, third, id, domain.DecideApproval{Approve: true}) // same decision, other actor
	f.code(err, domain.CodeInvalidState)
	if n := f.count(`SELECT count(*) FROM lf.events WHERE type LIKE 'approval.%' AND subject_id = $1`, id); n != 2 {
		t.Errorf("%d approval events, want requested and approved", n)
	}

	before := f.used(root, "lifetime", store.Now())
	id = ask()
	v, err = f.s.DecideApproval(f.ctx, third, id, domain.DecideApproval{Approve: false, Reason: "no"})
	f.must(err)
	if v.Status != domain.ApprovalRejected || v.DecidedBy != third.Principal.ID || v.Transfer.Status != domain.StatusRejected {
		t.Errorf("rejected %+v", v)
	}
	f.wantUsed(root, "lifetime", store.Now(), before) // rejecting returned the budget

	// Two people decide at once: exactly one decision stands.
	id = ask()
	second := f.actor(domain.PrincipalHuman, nil, decide)
	var won, lost atomic.Int64
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			_, err := f.s.DecideApproval(f.ctx, []domain.Actor{other, second}[i%2], id, domain.DecideApproval{Approve: i%2 == 0})
			if err == nil {
				won.Add(1)
			} else if domain.IsCode(err, domain.CodeInvalidState) {
				lost.Add(1)
			} else {
				t.Errorf("unexpected: %v", err)
			}
		})
	}
	wg.Wait()
	if won.Load() != 8 || lost.Load() != 8 {
		t.Errorf("%d and %d, want 8 repeats of the winner and 8 conflicts", won.Load(), lost.Load())
	}
}

func TestApprovalIsRecheckedWhenDecided(t *testing.T) {
	f := setup(t)
	agent := f.agent(nil)
	human := f.actor(domain.PrincipalHuman, nil, domain.ScopeApprovalsDecide)
	loose := usd(func(r *domain.Rule) { r.ApprovalAbove = amt(100); r.DailyLimit = amt(150) })
	f.policy(agent, loose)
	req := f.request(agent, 120)
	tr, _, err := f.submit(req, domain.ModePost)
	f.must(err)
	approve := func(a domain.Actor) error {
		_, err := f.s.DecideApproval(f.ctx, a, tr.ApprovalID, domain.DecideApproval{Approve: true})
		return err
	}
	pending := func() {
		t.Helper()
		v, err := f.s.GetApproval(f.ctx, f.op, tr.ApprovalID)
		f.must(err)
		if v.Status != domain.ApprovalPending || v.Transfer.Status != domain.StatusAwaitingApproval {
			t.Fatalf("a refused decision left %s / %s", v.Status, v.Transfer.Status)
		}
	}
	freeze := func(a domain.Actor, on bool) {
		t.Helper()
		change := f.s.UnfreezePrincipal
		if on {
			change = func(ctx context.Context, op domain.Actor, id string) (domain.Principal, error) {
				return f.s.FreezePrincipal(ctx, op, id, "")
			}
		}
		_, err := change(f.ctx, f.op, a.Principal.ID)
		f.must(err)
	}

	f.policy(agent, usd(func(r *domain.Rule) { r.MaxTransfer = amt(119) }))
	f.code(approve(human), domain.CodePolicyMaxTransfer)
	pending()
	f.policy(agent, domain.PolicyDocument{Rules: []domain.Rule{{Asset: "EUR"}}})
	f.code(approve(human), domain.CodePolicyAssetNotAllowed)
	f.must(f.s.DeletePolicy(f.ctx, f.op, agent.Principal.ID, nil))
	f.code(approve(human), domain.CodePolicyDenied)
	f.policy(agent, loose)

	freeze(agent, true)
	f.code(approve(human), domain.CodePolicyFrozen)
	freeze(agent, false)
	freeze(human, true)
	f.code(approve(human), domain.CodePolicyFrozen)
	freeze(human, false)
	_, err = f.s.HaltWorkspace(f.ctx, f.op, "")
	f.must(err)
	f.code(approve(human), domain.CodePolicyWorkspaceHalted)
	_, err = f.s.ResumeWorkspace(f.ctx, f.op)
	f.must(err)
	pending()
	if n := f.count(`SELECT count(*) FROM lf.admissions WHERE decision = 'denied' AND transfer_id = $1`, tr.ID); n != 6 {
		t.Errorf("%d refused decisions recorded, want 6", n)
	}

	_, err = f.db.Pool.Exec(f.ctx, `UPDATE lf.approvals SET expires_at = now() - interval '1 second' WHERE id = $1`, tr.ApprovalID)
	f.must(err)
	f.code(approve(human), domain.CodeInvalidState)
	_, err = f.s.DecideApproval(f.ctx, human, tr.ApprovalID, domain.DecideApproval{})
	f.code(err, domain.CodeInvalidState)
	pending()
	_, err = f.db.Pool.Exec(f.ctx, `UPDATE lf.approvals SET expires_at = now() + interval '1 hour' WHERE id = $1`, tr.ApprovalID)
	f.must(err)
	f.must(approve(human)) // the daily limit has no room for 120 more, but it was already charged
	f.wantUsed(agent, "day", req.Now, "120/1")

	// Rejecting only gives funds back, so a freeze of the requester or a halt does not stop it.
	f.policy(agent, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(100) }))
	tr, _, err = f.submit(atTime(f.request(agent, 130), req.Now), domain.ModePost)
	f.must(err)
	freeze(agent, true)
	_, err = f.s.HaltWorkspace(f.ctx, f.op, "")
	f.must(err)
	_, err = f.s.DecideApproval(f.ctx, human, tr.ApprovalID, domain.DecideApproval{})
	f.must(err)
	f.wantUsed(agent, "day", req.Now, "120/1")
}

// atTime moves a request to the same window as an earlier one.
func atTime(r domain.AdmissionRequest, now time.Time) domain.AdmissionRequest {
	r.Now = now
	return r
}

func TestKeysAndAuthentication(t *testing.T) {
	f := setup(t)
	root := f.actor(domain.PrincipalService, nil, domain.ScopeAll, domain.ScopeAgentsManage)
	child := f.agent(&root, domain.ScopeAll)
	k, err := f.s.CreateKey(f.ctx, f.op, child.Principal.ID, domain.CreateKey{Name: "ci"})
	f.must(err)
	rejected := func(secret string) {
		t.Helper()
		if _, err := f.s.Authenticate(f.ctx, secret); !domain.IsCode(err, domain.CodeUnauthenticated) || err.Error() != unauthenticated().Error() {
			t.Errorf("got %v, want the one unauthenticated error", err)
		}
	}
	a, err := f.s.Authenticate(f.ctx, k.Secret)
	f.must(err)
	if a.WorkspaceID != f.ws || a.Principal.ID != child.Principal.ID || a.KeyID != k.ID || a.Operator || !a.Can(domain.ScopeLedgerRead) || a.Can(domain.ScopeAgentsManage) {
		t.Errorf("actor %+v", a)
	}
	var first, second time.Time
	const lastUsed = `SELECT last_used_at FROM lf.api_keys WHERE id = $1`
	f.must(f.db.Pool.QueryRow(f.ctx, lastUsed, k.ID).Scan(&first))
	_, err = f.s.Authenticate(f.ctx, k.Secret)
	f.must(err)
	f.must(f.db.Pool.QueryRow(f.ctx, lastUsed, k.ID).Scan(&second))
	if !first.Equal(second) {
		t.Error("last_used_at was written twice within a minute")
	}

	var hash []byte
	f.must(f.db.Pool.QueryRow(f.ctx, `SELECT secret_hash FROM lf.api_keys WHERE id = $1`, k.ID).Scan(&hash))
	secret := k.Secret[len(k.Secret)-secretLength:]
	if want := sha256.Sum256([]byte(secret)); !slices.Equal(hash, want[:]) {
		t.Error("the stored hash is not SHA-256 of the secret")
	}
	if n := f.count(`SELECT count(*) FROM lf.events WHERE payload::text LIKE '%' || $1 || '%' OR payload::text LIKE '%"secret"%'`, secret); n != 0 {
		t.Error("an event contains the secret")
	}
	keys, err := f.s.ListKeys(f.ctx, child, child.Principal.ID)
	f.must(err)
	if len(keys) != 1 || keys[0].Secret != "" {
		t.Errorf("listed %+v", keys)
	}

	rejected(k.Secret[:len(k.Secret)-secretLength] + newSecret())                         // right ID, wrong secret
	rejected("lfk_" + strings.TrimPrefix(store.NewID("key"), "key_") + "_" + newSecret()) // unknown ID
	rejected("nonsense")

	soon := time.Now().Add(400 * time.Millisecond)
	short, err := f.s.CreateKey(f.ctx, f.op, child.Principal.ID, domain.CreateKey{Name: "short", ExpiresAt: &soon})
	f.must(err)
	_, err = f.s.Authenticate(f.ctx, short.Secret)
	f.must(err)
	time.Sleep(time.Until(soon) + 20*time.Millisecond)
	rejected(short.Secret)
	past := time.Now().Add(-time.Second)
	_, err = f.s.CreateKey(f.ctx, f.op, child.Principal.ID, domain.CreateKey{Name: "past", ExpiresAt: &past})
	f.code(err, domain.CodeInvalidRequest)

	gone, err := f.s.CreateKey(f.ctx, root, child.Principal.ID, domain.CreateKey{Name: "gone"})
	f.must(err)
	revoked, err := f.s.RevokeKey(f.ctx, root, gone.ID)
	f.must(err)
	twice, err := f.s.RevokeKey(f.ctx, root, gone.ID)
	f.must(err)
	if revoked.RevokedAt == nil || !revoked.RevokedAt.Equal(*twice.RevokedAt) {
		t.Errorf("revoked %+v then %+v", revoked, twice)
	}
	rejected(gone.Secret)

	// Keys cannot be used to reach scopes the creator does not hold, or to act as a person.
	approver := f.actor(domain.PrincipalHuman, nil, domain.ScopeApprovalsDecide)
	_, err = f.s.CreateKey(f.ctx, root, approver.Principal.ID, domain.CreateKey{Name: "steal"})
	f.code(err, domain.CodeForbidden)
	person, err := f.s.ActAsHuman(f.ctx, f.op, "u1", "Ada", nil)
	f.must(err)
	_, err = f.s.CreateKey(f.ctx, root, person.Principal.ID, domain.CreateKey{Name: "steal later"})
	f.code(err, domain.CodeForbidden)
	_, err = f.s.CreateKey(f.ctx, child, child.Principal.ID, domain.CreateKey{Name: "own"})
	f.code(err, domain.CodeForbidden)

	// Shrinking an ancestor shrinks everything below it.
	_, err = f.db.Pool.Exec(f.ctx, `UPDATE lf.principals SET scopes = '{ledger:read}' WHERE id = $1`, root.Principal.ID)
	f.must(err)
	a, err = f.s.Authenticate(f.ctx, k.Secret)
	f.must(err)
	if !slices.Equal(a.Principal.Scopes, []string{domain.ScopeLedgerRead}) {
		t.Errorf("scopes %v, want the parent's", a.Principal.Scopes)
	}

	// The ancestor alone, without its descendants or keys, is enough to disable a key.
	_, err = f.db.Pool.Exec(f.ctx, `UPDATE lf.principals SET status = 'revoked' WHERE id = $1`, root.Principal.ID)
	f.must(err)
	rejected(k.Secret)
	_, err = f.s.CreateKey(f.ctx, f.op, child.Principal.ID, domain.CreateKey{Name: "late"})
	f.code(err, domain.CodeInvalidState)
}

func TestRevokePrincipalDisablesTheSubtree(t *testing.T) {
	f := setup(t)
	root := f.agent(nil, domain.ScopeAgentsDelegate)
	child := f.agent(&root)
	leaf := f.agent(&child)
	k, err := f.s.CreateKey(f.ctx, f.op, leaf.Principal.ID, domain.CreateKey{Name: "k"})
	f.must(err)
	f.policy(root, usd(nil))
	_, err = f.s.RevokePrincipal(f.ctx, child, child.Principal.ID)
	f.code(err, domain.CodeForbidden)
	p, err := f.s.RevokePrincipal(f.ctx, root, child.Principal.ID)
	f.must(err)
	if p.Status != domain.PrincipalRevoked {
		t.Errorf("status %s", p.Status)
	}
	_, err = f.s.RevokePrincipal(f.ctx, root, child.Principal.ID)
	f.must(err)
	_, err = f.s.Authenticate(f.ctx, k.Secret)
	f.code(err, domain.CodeUnauthenticated)
	_, err = f.spend(leaf, 1)
	f.code(err, domain.CodePolicyDenied)
	_, err = f.spend(root, 1)
	f.must(err)
	_, err = f.s.UnfreezePrincipal(f.ctx, f.op, child.Principal.ID)
	f.code(err, domain.CodeInvalidState)
	_, err = f.s.CreatePrincipal(f.ctx, f.op, domain.CreatePrincipal{Name: "x", ParentID: leaf.Principal.ID})
	f.code(err, domain.CodeInvalidState)
	if n := f.count(`SELECT count(*) FROM lf.events WHERE type IN ('agent.revoked', 'key.revoked')`); n != 3 {
		t.Errorf("%d events, want two agents and one key", n)
	}
}

func TestCreatePrincipal(t *testing.T) {
	f := setup(t)
	manager := f.actor(domain.PrincipalHuman, nil, domain.ScopeAll, domain.ScopeAgentsManage)
	delegate := f.agent(nil, domain.ScopeAgentsDelegate, domain.ScopeTransfersWrite)
	f.policy(delegate, usd(func(r *domain.Rule) { r.MaxTransfer = amt(100) }))
	create := func(a domain.Actor, in domain.CreatePrincipal) (domain.Principal, error) {
		if in.Name == "" {
			in.Name = "worker"
		}
		return f.s.CreatePrincipal(f.ctx, a, in)
	}

	p, err := create(delegate, domain.CreatePrincipal{Scopes: []string{domain.ScopeTransfersWrite}, Policy: ptr(usd(func(r *domain.Rule) { r.MaxTransfer = amt(50) }))})
	f.must(err)
	if p.Kind != domain.PrincipalAgent || p.ParentID != delegate.Principal.ID || p.RootID != delegate.Principal.ID || p.Depth != 1 {
		t.Errorf("child %+v", p)
	}
	saved, err := f.s.GetPolicy(f.ctx, delegate, p.ID)
	f.must(err)
	if saved.Version != 1 || saved.Document.Rules[0].MaxTransfer.String() != "50" {
		t.Errorf("policy %+v", saved)
	}

	agents := f.count(`SELECT count(*) FROM lf.principals`)
	_, err = create(delegate, domain.CreatePrincipal{Policy: ptr(usd(func(r *domain.Rule) { r.MaxTransfer = amt(101) }))})
	f.code(err, domain.CodePolicyExceedsParent)
	_, err = create(delegate, domain.CreatePrincipal{Scopes: []string{domain.ScopeLedgerWrite}})
	f.code(err, domain.CodeScopeExceedsParent)
	_, err = create(delegate, domain.CreatePrincipal{Scopes: []string{domain.ScopeAll}})
	f.code(err, domain.CodeScopeExceedsParent)
	_, err = create(delegate, domain.CreatePrincipal{ParentID: p.ID})
	f.code(err, domain.CodeForbidden)
	_, err = create(f.agent(nil), domain.CreatePrincipal{})
	f.code(err, domain.CodeForbidden)
	_, err = create(manager, domain.CreatePrincipal{Kind: domain.PrincipalService, Scopes: []string{domain.ScopeApprovalsDecide}})
	f.code(err, domain.CodeForbidden)
	for _, scope := range humanScopes { // not even an operator can give these to an agent
		_, err = create(f.op, domain.CreatePrincipal{Scopes: []string{scope}})
		f.code(err, domain.CodeInvalidRequest)
	}
	_, err = create(manager, domain.CreatePrincipal{Kind: domain.PrincipalHuman, ExternalID: "u9"})
	f.code(err, domain.CodeForbidden)
	_, err = create(manager, domain.CreatePrincipal{Scopes: []string{"root"}})
	f.code(err, domain.CodeInvalidRequest)
	_, err = create(manager, domain.CreatePrincipal{Name: "nul\x00"})
	f.code(err, domain.CodeInvalidRequest)
	_, err = create(manager, domain.CreatePrincipal{ParentID: "prn_missing"})
	f.code(err, domain.CodeNotFound)
	if n := f.count(`SELECT count(*) FROM lf.principals`); n != agents+1 { // the caller made above
		t.Errorf("refused requests left %d principals behind", n-agents-1)
	}

	_, err = create(f.op, domain.CreatePrincipal{Kind: domain.PrincipalService, ExternalID: "e1", Scopes: []string{domain.ScopeApprovalsDecide}})
	f.must(err)
	_, err = create(manager, domain.CreatePrincipal{Kind: domain.PrincipalService, ExternalID: "e1"})
	f.code(err, domain.CodeConflict)

	parent := ""
	for level := 1; level <= 8; level++ {
		p, err := create(manager, domain.CreatePrincipal{ParentID: parent})
		f.must(err)
		parent = p.ID
	}
	_, err = create(manager, domain.CreatePrincipal{ParentID: parent})
	f.code(err, domain.CodeInvalidRequest)
}

func TestActAsHuman(t *testing.T) {
	f := setup(t)
	_, err := f.s.ActAsHuman(f.ctx, f.agent(nil, domain.ScopeAll), "u1", "Ada", nil)
	f.code(err, domain.CodeForbidden)
	scopes := []string{domain.ScopeTransfersRead, domain.ScopeApprovalsDecide}
	var wg sync.WaitGroup
	var ids sync.Map
	for range 12 {
		wg.Go(func() {
			a, err := f.s.ActAsHuman(f.ctx, f.op, "u1", "Ada", scopes)
			if err != nil {
				t.Error(err)
				return
			}
			ids.Store(a.Principal.ID, a)
		})
	}
	wg.Wait()
	n := 0
	ids.Range(func(_, v any) bool {
		n++
		a := v.(domain.Actor)
		if a.Operator || !a.Can(domain.ScopeApprovalsDecide) || a.Can(domain.ScopeLedgerRead) || a.Principal.Kind != domain.PrincipalHuman {
			t.Errorf("actor %+v", a)
		}
		return true
	})
	events := func() int64 { return f.count(`SELECT count(*) FROM lf.events WHERE type LIKE 'agent.%'`) }
	if n != 1 || events() != 1 {
		t.Errorf("%d people and %d events for one person", n, events())
	}
	a, err := f.s.ActAsHuman(f.ctx, f.op, "u1", "Ada L.", scopes[:1])
	f.must(err)
	if a.Principal.Name != "Ada L." || a.Can(domain.ScopeApprovalsDecide) || events() != 2 {
		t.Errorf("after a change: %+v, %d events", a, events())
	}
	_, err = f.s.RevokePrincipal(f.ctx, f.op, a.Principal.ID)
	f.must(err)
	_, err = f.s.ActAsHuman(f.ctx, f.op, "u1", "Ada", scopes)
	f.code(err, domain.CodeForbidden)
	_, err = f.s.ActAsHuman(f.ctx, domain.Actor{Operator: true, WorkspaceID: "wsp_missing"}, "u1", "Ada", nil)
	f.code(err, domain.CodeNotFound)
}

func TestPutPolicyValidatesAndExplains(t *testing.T) {
	f := setup(t)
	root := f.actor(domain.PrincipalService, nil, domain.ScopeAgentsDelegate, domain.ScopeAgentsManage)
	child := f.agent(&root)
	put := func(a, target domain.Actor, doc domain.PolicyDocument) error {
		_, err := f.s.PutPolicy(f.ctx, a, target.Principal.ID, doc, nil)
		return err
	}
	for name, doc := range map[string]domain.PolicyDocument{
		"empty":     {},
		"duplicate": {Rules: []domain.Rule{{Asset: "USD"}, {Asset: "USD"}}},
		"negative":  usd(func(r *domain.Rule) { r.DailyLimit = amt(-1) }),
		"count":     usd(func(r *domain.Rule) { r.MaxTransfersPerDay = num(-1) }),
		"ttl":       usd(func(r *domain.Rule) { r.ApprovalTTLSeconds = num(30*86400 + 1) }),
		"asset":     {Rules: []domain.Rule{{Asset: "XAU"}}},
		"account":   with(usd(nil), func(p *domain.PolicyDocument) { p.SourceAccounts = []string{"acc_missing"} }),
		"code":      with(usd(nil), func(p *domain.PolicyDocument) { p.SourceAccounts = []string{"@missing"} }),
		"ledger":    with(usd(nil), func(p *domain.PolicyDocument) { p.DestinationLedgers = []string{f.src} }),
	} {
		if err := put(f.op, root, doc); !domain.IsCode(err, domain.CodeInvalidRequest) {
			t.Errorf("%s: got %v, want invalid_request", name, err)
		}
	}
	f.must(put(f.op, root, domain.PolicyDocument{DenyAll: true}))
	_, err := f.db.Pool.Exec(f.ctx, `UPDATE lf.accounts SET code = 'cash' WHERE id = $1`, f.src)
	f.must(err)
	f.must(put(f.op, root, with(usd(func(r *domain.Rule) { r.DailyLimit = amt(100) }), func(p *domain.PolicyDocument) { p.SourceAccounts = []string{"@cash", f.src} })))
	p, err := f.s.GetPolicy(f.ctx, child, root.Principal.ID)
	f.code(err, domain.CodeForbidden) // a child cannot read upwards without agents:read
	p, err = f.s.GetPolicy(f.ctx, root, root.Principal.ID)
	f.must(err)
	if p.Version != 2 || !slices.Equal(p.Document.SourceAccounts, []string{f.src}) {
		t.Errorf("policy %+v", p)
	}
	f.code(put(root, root, usd(nil)), domain.CodeForbidden) // agents:manage does not lift one's own limits
	f.code(f.s.DeletePolicy(f.ctx, root, root.Principal.ID, nil), domain.CodeForbidden)
	f.code(put(root, child, usd(func(r *domain.Rule) { r.DailyLimit = amt(101) })), domain.CodePolicyExceedsParent)
	f.must(put(root, child, with(usd(func(r *domain.Rule) { r.DailyLimit = amt(80); r.MaxTransfersPerHour = num(9) }), func(p *domain.PolicyDocument) { p.SourceAccounts = []string{f.src} })))

	// Tightening the parent afterwards is allowed and takes effect below at once.
	f.must(put(f.op, root, with(usd(func(r *domain.Rule) { r.DailyLimit = amt(30) }), func(p *domain.PolicyDocument) { p.SourceAccounts = []string{f.src} })))
	_, err = f.spend(child, 20)
	f.must(err)
	_, err = f.spend(child, 20)
	e := f.code(err, domain.CodePolicyDailyLimit)
	if e.Details["principal_id"] != root.Principal.ID || e.Details["remaining"] != "10" {
		t.Errorf("details %v", e.Details)
	}
	_, err = f.s.FreezePrincipal(f.ctx, f.op, root.Principal.ID, "")
	f.must(err)
	eff, err := f.s.EffectivePolicy(f.ctx, child, child.Principal.ID)
	f.must(err)
	if eff.Unrestricted || !eff.Frozen || eff.FrozenAt != root.Principal.ID || !slices.Equal(eff.InheritedFrom, []string{root.Principal.ID}) ||
		eff.Document.Rules[0].DailyLimit.String() != "30" || *eff.Document.Rules[0].MaxTransfersPerHour != 9 || eff.Document.DenyAll {
		t.Errorf("effective %+v", eff)
	}
	if len(eff.Budgets) != 3 || eff.Budgets[0].Remaining.String() != "10" || eff.Budgets[0].PrincipalID != root.Principal.ID || eff.Budgets[1].TransfersUsed != 1 {
		t.Errorf("budgets %+v", eff.Budgets)
	}

	bare, err := f.s.EffectivePolicy(f.ctx, f.op, f.agent(nil).Principal.ID)
	f.must(err)
	service, err := f.s.EffectivePolicy(f.ctx, f.op, f.actor(domain.PrincipalService, nil).Principal.ID)
	f.must(err)
	if bare.Unrestricted || !bare.Document.DenyAll || !service.Unrestricted || service.Document.DenyAll {
		t.Errorf("defaults: agent %+v, service %+v", bare, service)
	}
	f.must(f.s.DeletePolicy(f.ctx, f.op, child.Principal.ID, nil))
	f.code(f.s.DeletePolicy(f.ctx, f.op, child.Principal.ID, nil), domain.CodeNotFound)
}

func TestReadsAreLimitedToTheSubtree(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	child, other := f.agent(&root), f.agent(nil)
	for _, a := range []domain.Actor{root, other} {
		f.policy(a, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(1) }))
	}
	mine, _, err := f.submit(f.request(child, 5), domain.ModePost)
	f.must(err)
	theirs, _, err := f.submit(f.request(other, 5), domain.ModePost)
	f.must(err)

	_, err = f.s.GetApproval(f.ctx, root, mine.ApprovalID)
	f.must(err)
	_, err = f.s.GetApproval(f.ctx, root, theirs.ApprovalID)
	f.code(err, domain.CodeForbidden)
	_, err = f.s.GetPrincipal(f.ctx, root, other.Principal.ID)
	f.code(err, domain.CodeForbidden)
	list, err := f.s.ListApprovals(f.ctx, root, domain.ApprovalFilter{})
	f.must(err)
	if len(list.Data) != 1 || list.Data[0].ID != mine.ApprovalID || list.Data[0].Transfer.ID != mine.ID {
		t.Errorf("approvals %+v", list.Data)
	}
	admissions, err := f.s.ListAdmissions(f.ctx, root, domain.AdmissionFilter{})
	f.must(err)
	if len(admissions.Data) != 1 || admissions.Data[0].ApprovalID != mine.ApprovalID || admissions.Data[0].ApprovalUntil == nil {
		t.Errorf("admissions %+v", admissions.Data)
	}

	reader := f.agent(nil, domain.ScopeAgentsRead)
	var seen []string
	f1 := domain.PrincipalFilter{ListOptions: domain.ListOptions{Limit: 3}}
	for {
		p, err := f.s.ListPrincipals(f.ctx, reader, f1)
		f.must(err)
		for _, x := range p.Data {
			seen = append(seen, x.ID)
		}
		if f1.Cursor = p.NextCursor; f1.Cursor == "" {
			break
		}
	}
	want := []string{reader.Principal.ID, other.Principal.ID, child.Principal.ID, root.Principal.ID}
	if !slices.Equal(seen, want) {
		t.Errorf("paged through %v, want %v", seen, want)
	}
	own, err := f.s.ListPrincipals(f.ctx, root, domain.PrincipalFilter{})
	f.must(err)
	if len(own.Data) != 2 {
		t.Errorf("sees %d principals, want its own subtree of 2", len(own.Data))
	}
}

func TestTenantIsolation(t *testing.T) {
	f := setup(t)
	agent := f.agent(nil)
	f.policy(agent, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(1) }))
	tr, err := f.spend(agent, 5)
	f.must(err)
	k, err := f.s.CreateKey(f.ctx, f.op, agent.Principal.ID, domain.CreateKey{Name: "k"})
	f.must(err)

	ws := storetest.Workspace(t, f.db)
	stranger := domain.Actor{WorkspaceID: ws, Operator: true} // the most powerful caller there is
	approver := storetest.Actor(t, f.db, ws, domain.PrincipalHuman, nil, domain.ScopeApprovalsDecide)
	id := agent.Principal.ID
	for name, call := range map[string]func() error{
		"get":      func() error { _, err := f.s.GetPrincipal(f.ctx, stranger, id); return err },
		"freeze":   func() error { _, err := f.s.FreezePrincipal(f.ctx, stranger, id, ""); return err },
		"revoke":   func() error { _, err := f.s.RevokePrincipal(f.ctx, stranger, id); return err },
		"key":      func() error { _, err := f.s.CreateKey(f.ctx, stranger, id, domain.CreateKey{Name: "x"}); return err },
		"keys":     func() error { _, err := f.s.ListKeys(f.ctx, stranger, id); return err },
		"unkey":    func() error { _, err := f.s.RevokeKey(f.ctx, stranger, k.ID); return err },
		"policy":   func() error { _, err := f.s.PutPolicy(f.ctx, stranger, id, usd(nil), nil); return err },
		"delete":   func() error { return f.s.DeletePolicy(f.ctx, stranger, id, nil) },
		"view":     func() error { _, err := f.s.EffectivePolicy(f.ctx, stranger, id); return err },
		"approval": func() error { _, err := f.s.GetApproval(f.ctx, stranger, tr.ApprovalID); return err },
		"approve": func() error {
			_, err := f.s.DecideApproval(f.ctx, approver, tr.ApprovalID, domain.DecideApproval{Approve: true})
			return err
		},
		"child": func() error {
			_, err := f.s.CreatePrincipal(f.ctx, stranger, domain.CreatePrincipal{Name: "x", ParentID: id})
			return err
		},
	} {
		if err := call(); !domain.IsCode(err, domain.CodeNotFound) {
			t.Errorf("%s across workspaces: got %v, want not_found", name, err)
		}
	}
	principals, err := f.s.ListPrincipals(f.ctx, stranger, domain.PrincipalFilter{})
	f.must(err)
	admissions, err := f.s.ListAdmissions(f.ctx, stranger, domain.AdmissionFilter{})
	f.must(err)
	if len(principals.Data) != 1 || principals.Data[0].ID != approver.Principal.ID || len(admissions.Data) != 0 {
		t.Error("lists leak another workspace")
	}
	_, err = f.s.HaltWorkspace(f.ctx, stranger, "")
	f.must(err)
	_, err = f.spend(agent, 1) // halting one workspace does not stop another
	f.must(err)
}

func TestWorkspacesAndUsage(t *testing.T) {
	f := setup(t)
	agent := f.agent(nil)
	from := store.Now().Add(-time.Hour)
	_, err := f.s.CreateWorkspace(f.ctx, agent, "x", nil)
	f.code(err, domain.CodeForbidden)
	_, err = f.s.ListWorkspaces(f.ctx, agent, domain.ListOptions{})
	f.code(err, domain.CodeForbidden)
	_, err = f.s.Usage(f.ctx, agent, f.ws, from, store.Now())
	f.code(err, domain.CodeForbidden)
	w, err := f.s.CreateWorkspace(f.ctx, domain.Actor{Operator: true}, " Acme ", domain.Metadata{"plan": "pro"})
	f.must(err)
	got, err := f.s.GetWorkspace(f.ctx, domain.Actor{WorkspaceID: w.ID, Operator: true})
	f.must(err)
	if got.Name != "Acme" || got.Metadata["plan"] != "pro" || !got.CreatedAt.Equal(w.CreatedAt) {
		t.Errorf("got %+v", got)
	}
	page, err := f.s.ListWorkspaces(f.ctx, domain.Actor{Operator: true}, domain.ListOptions{Limit: 1})
	f.must(err)
	if len(page.Data) != 1 || page.Data[0].ID != w.ID || page.NextCursor != w.ID {
		t.Errorf("page %+v", page)
	}

	_, err = f.spend(agent, 1)
	f.code(err, domain.CodePolicyDenied)
	f.policy(agent, usd(func(r *domain.Rule) { r.ApprovalAbove = amt(5) }))
	for _, amount := range []int64{1, 6} {
		_, err = f.spend(agent, amount)
		f.must(err)
	}
	u, err := f.s.Usage(f.ctx, f.op, f.ws, from, store.Now().Add(time.Second))
	f.must(err)
	if u.Transfers != 2 || u.ActiveAgents != 1 || u.Accounts != 2 || u.PolicyDenials != 1 || u.ApprovalsAsked != 1 {
		t.Errorf("usage %+v", u)
	}
	_, err = f.s.Usage(f.ctx, f.op, "wsp_missing", from, store.Now())
	f.code(err, domain.CodeNotFound)
}
