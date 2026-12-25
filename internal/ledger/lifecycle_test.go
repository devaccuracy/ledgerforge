package ledger_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func (e *env) capture(id string, keepOpen bool, legs ...domain.LegAmount) (domain.Transfer, error) {
	return e.svc.CaptureTransfer(e.ctx, e.actor, id, domain.CaptureTransfer{Reference: store.NewID("cap"), Legs: legs, KeepOpen: keepOpen})
}

func (e *env) reverse(id string, legs ...domain.LegAmount) (domain.Transfer, error) {
	t, _, err := e.svc.ReverseTransfer(e.ctx, e.actor, id, domain.ReverseTransfer{Reference: store.NewID("rev"), Legs: legs})
	return t, err
}

func (e *env) runDue(want int) {
	e.Helper()
	n, err := e.svc.RunDue(e.ctx, 100)
	if err != nil || n != want {
		e.Fatalf("RunDue advanced %d (%v), want %d", n, err, want)
	}
}

// eventTypes lists a transfer's events in order.
func (e *env) eventTypes(id string) string {
	e.Helper()
	var out string
	must(e, e.db.Pool.QueryRow(e.ctx, `SELECT string_agg(type, ' ' ORDER BY id) FROM lf.events WHERE subject_id = $1`, id).Scan(&out))
	return out
}

// deniedInTx counts the denials stored together with a failed transfer.
func (e *env) deniedInTx(want int) {
	e.Helper()
	var n int
	must(e, e.db.Pool.QueryRow(e.ctx, `SELECT count(*) FROM lf.admissions a JOIN lf.transfers t ON t.id = a.transfer_id
		WHERE a.decision = 'denied' AND t.status = 'failed' AND t.failure_code = a.code`).Scan(&n))
	if n != want {
		e.Errorf("%d recorded denials match a failed transfer, want %d", n, want)
	}
}

func TestCaptureAndRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")

	h := e.create(hold(src, dst, 80))
	wantStatus(t, h, domain.StatusHeld)
	e.balances(src, "100", "20", "0")
	e.balances(dst, "0", "0", "80")

	// Partial captures that keep the hold open.
	got, err := e.capture(h.ID, true, leg(0, 30))
	must(t, err)
	wantStatus(t, got, domain.StatusHeld)
	if got.SettledAt != nil || asJSON(t, got) != asJSON(t, e.get(h.ID)) {
		t.Errorf("after a partial capture: %s", asJSON(t, got))
	}
	e.balances(src, "70", "20", "0")
	_, err = e.capture(h.ID, true, leg(0, 51))
	if d := wantCode(t, err, domain.CodeCaptureExceedsHold); d.Status != 422 || d.Details["held"] != "50" {
		t.Errorf("details %v", d.Details)
	}
	for _, bad := range [][]domain.LegAmount{{leg(1, 1)}, {leg(-1, 1)}, {leg(0, 0)}, {leg(0, 1), leg(0, 1)}} {
		_, err = e.capture(h.ID, true, bad...)
		wantCode(t, err, domain.CodeInvalidRequest)
	}
	// A final capture releases the rest and returns its budget.
	got, err = e.capture(h.ID, false, leg(0, 20))
	must(t, err)
	wantStatus(t, got, domain.StatusPosted)
	if l := got.Legs[0]; l.Captured.String() != "50" || l.Released.String() != "30" || got.SettledAt == nil {
		t.Errorf("after the final capture: %s", asJSON(t, got))
	}
	e.balances(src, "50", "50", "0")
	e.balances(dst, "50", "50", "0")
	if r := e.fake.releases; len(r) != 1 || r[0].released["USD"].String() != "30" || !r[0].final || r[0].transfer.Legs[0].Captured.String() != "50" {
		t.Errorf("budget releases: %+v", r)
	}
	if types := e.eventTypes(h.ID); types != "transfer.held transfer.captured transfer.posted" {
		t.Errorf("events: %s", types)
	}
	_, err = e.capture(h.ID, false)
	wantCode(t, err, domain.CodeInvalidState)
	_, err = e.svc.ReleaseTransfer(e.ctx, e.actor, h.ID)
	wantCode(t, err, domain.CodeInvalidState)

	// keep_open has nothing to keep open once everything is captured.
	full := e.create(hold(src, dst, 10))
	got, err = e.capture(full.ID, true)
	must(t, err)
	wantStatus(t, got, domain.StatusPosted)

	// A plain release, and a release after a partial capture, which did move funds.
	plain := e.create(hold(src, dst, 10))
	got, err = e.svc.ReleaseTransfer(e.ctx, e.actor, plain.ID)
	must(t, err)
	wantStatus(t, got, domain.StatusReleased)
	_, err = e.capture(plain.ID, false)
	wantCode(t, err, domain.CodeInvalidState)
	partial := e.create(hold(src, dst, 10))
	_, err = e.capture(partial.ID, true, leg(0, 4))
	must(t, err)
	got, err = e.svc.ReleaseTransfer(e.ctx, e.actor, partial.ID)
	must(t, err)
	wantStatus(t, got, domain.StatusPosted)
	e.balances(src, "36", "36", "0")

	_, err = e.capture("trf_none", false)
	wantCode(t, err, domain.CodeNotFound)
	_, err = e.svc.ReleaseTransfer(e.ctx, e.actor, "trf_none")
	wantCode(t, err, domain.CodeNotFound)
}

func TestCaptureRespectsFreeze(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := e.create(hold(e.funded(10), e.account("0"), 10))
	e.fake.settleErr = domain.Denied(domain.CodePolicyFrozen, "frozen")
	_, err := e.capture(h.ID, false)
	wantCode(t, err, domain.CodePolicyFrozen)
	if len(e.fake.denials) != 1 || e.fake.denials[0].req.TransferID != h.ID {
		t.Errorf("denials: %+v", e.fake.denials)
	}
	_, err = e.svc.ReleaseTransfer(e.ctx, e.actor, h.ID)
	must(t, err)
}

func TestReversal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	p := e.create(transfer(src, dst, 60))
	r, err := e.reverse(p.ID, leg(0, 25))
	must(t, err)
	if r.Kind != domain.TransferKindReversal || r.ReversesID != p.ID || r.Status != domain.StatusPosted || r.Legs[0].Source != dst {
		t.Errorf("reversal: %s", asJSON(t, r))
	}
	e.balances(src, "65", "65", "0")
	_, err = e.reverse(p.ID, leg(0, 36))
	if d := wantCode(t, err, domain.CodeReversalExceedsPosted); d.Status != 422 || d.Details["remaining"] != "35" {
		t.Errorf("details %v", d.Details)
	}
	_, err = e.reverse(r.ID)
	wantCode(t, err, domain.CodeInvalidState)
	_, err = e.reverse(p.ID, leg(3, 1))
	wantCode(t, err, domain.CodeInvalidRequest)
	_, _, err = e.svc.ReverseTransfer(e.ctx, e.actor, p.ID, domain.ReverseTransfer{})
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = e.reverse("trf_none")
	wantCode(t, err, domain.CodeNotFound)

	// The original destination has spent the money, and its floor does not allow a debt.
	e.create(transfer(dst, src, 30))
	_, err = e.reverse(p.ID)
	wantCode(t, err, domain.CodeInsufficientFunds)
	e.exec(`UPDATE lf.accounts SET floor = -100 WHERE id = $1`, dst)
	rest, err := e.reverse(p.ID)
	must(t, err)
	if rest.Legs[0].Amount.String() != "35" {
		t.Errorf("reversed %s, want the remaining 35", rest.Legs[0].Amount)
	}
	_, err = e.reverse(p.ID)
	wantCode(t, err, domain.CodeReversalExceedsPosted)

	// Only captured money can come back.
	h := e.create(hold(src, dst, 20))
	_, err = e.reverse(h.ID)
	wantCode(t, err, domain.CodeInvalidState)
	_, err = e.capture(h.ID, false, leg(0, 5))
	must(t, err)
	_, err = e.reverse(h.ID, leg(0, 6))
	wantCode(t, err, domain.CodeReversalExceedsPosted)

	e.fake.deny(domain.CodePolicyDenied)
	_, err = e.reverse(h.ID)
	wantCode(t, err, domain.CodePolicyDenied)
}

func (e *env) decide(id string, approve bool) (out domain.Transfer, err error) {
	err = e.db.InWorkspace(e.ctx, e.ws, func(tx pgx.Tx) error {
		t, err := e.svc.LockTransfer(e.ctx, tx, e.ws, id)
		if err != nil {
			return err
		}
		if approve {
			out, err = e.svc.SettleApproved(e.ctx, tx, t, e.actor)
		} else {
			out, err = e.svc.RejectHeld(e.ctx, tx, t, e.actor)
		}
		return err
	})
	return out, err
}

func TestApprovals(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	original := e.create(transfer(src, dst, 40))
	e.fake.requireApproval()

	p := e.create(transfer(src, dst, 10))
	wantStatus(t, p, domain.StatusAwaitingApproval)
	if p.ApprovalID == "" || asJSON(t, p) != asJSON(t, e.get(p.ID)) {
		t.Errorf("awaiting: %s", asJSON(t, p))
	}
	e.balances(src, "60", "50", "0")
	_, err := e.capture(p.ID, false)
	wantCode(t, err, domain.CodePolicyApprovalPending)
	got, err := e.decide(p.ID, true)
	must(t, err)
	wantStatus(t, got, domain.StatusPosted)
	e.balances(src, "50", "50", "0")
	_, err = e.decide(p.ID, true)
	wantCode(t, err, domain.CodeInvalidState)
	_, err = e.decide(p.ID, false)
	wantCode(t, err, domain.CodeInvalidState)

	h := e.create(hold(src, dst, 10))
	got, err = e.decide(h.ID, true)
	must(t, err)
	wantStatus(t, got, domain.StatusHeld)
	_, err = e.capture(h.ID, false, leg(0, 7))
	must(t, err)

	r := e.create(transfer(src, dst, 10))
	got, err = e.decide(r.ID, false)
	must(t, err)
	wantStatus(t, got, domain.StatusRejected)
	e.balances(src, "43", "43", "0")

	c := e.create(transfer(src, dst, 10))
	got, err = e.svc.ReleaseTransfer(e.ctx, e.actor, c.ID)
	must(t, err)
	wantStatus(t, got, domain.StatusReleased)
	if len(e.fake.closed) != 1 || e.fake.closed[0] != domain.ApprovalCanceled {
		t.Errorf("closed approvals: %v", e.fake.closed)
	}

	// A reversal awaiting approval counts against what is left, and only money that has moved
	// counts as reversed.
	rev, err := e.reverse(original.ID, leg(0, 30))
	must(t, err)
	wantStatus(t, rev, domain.StatusAwaitingApproval)
	_, err = e.reverse(original.ID, leg(0, 11))
	wantCode(t, err, domain.CodeReversalExceedsPosted)
	if got := e.get(original.ID).Legs[0].Reversed; !got.IsZero() {
		t.Errorf("reversed is %s before approval", got)
	}
	_, err = e.decide(rev.ID, true)
	must(t, err)
	if got := e.get(original.ID).Legs[0].Reversed; got.String() != "30" {
		t.Errorf("reversed is %s after approval, want 30", got)
	}
}

func TestExpiry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	soon := func(n int64) domain.CreateTransfer {
		h := hold(src, dst, n)
		h.ExpiresAt = in(250 * time.Millisecond)
		return h
	}
	plain, partial, manual := e.create(soon(10)), e.create(soon(20)), e.create(soon(5))
	_, err := e.capture(partial.ID, true, leg(0, 8))
	must(t, err)
	e.fake.requireApproval()
	waiting := e.create(soon(30))
	e.fake.ttl = 250 * time.Millisecond
	lateApproval := e.create(transfer(src, dst, 1)) // expires with its approval
	e.fake.allow()
	e.runDue(0)
	time.Sleep(300 * time.Millisecond)

	// The deadline holds before any worker has run.
	_, err = e.capture(plain.ID, false)
	wantCode(t, err, domain.CodeInvalidState)
	_, err = e.decide(waiting.ID, true)
	wantCode(t, err, domain.CodeInvalidState)
	_, err = e.svc.ReleaseTransfer(e.ctx, e.actor, manual.ID)
	must(t, err)

	e.runDue(4)
	e.runDue(0)
	wantStatus(t, e.get(plain.ID), domain.StatusExpired)
	wantStatus(t, e.get(waiting.ID), domain.StatusExpired)
	wantStatus(t, e.get(lateApproval.ID), domain.StatusExpired)
	wantStatus(t, e.get(partial.ID), domain.StatusPosted)
	e.balances(src, "92", "92", "0")
	if len(e.fake.closed) != 2 || e.fake.closed[0] != domain.ApprovalExpired {
		t.Errorf("closed approvals: %v", e.fake.closed)
	}
}

func TestScheduled(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	at := func(in domain.CreateTransfer) domain.CreateTransfer {
		in.ExecuteAt = new(time.Now().Add(400 * time.Millisecond))
		return in
	}
	child := storetest.Actor(t, e.db, e.ws, domain.PrincipalAgent, &e.actor, domain.ScopeTransfersWrite)
	posts, holds := e.create(at(transfer(src, dst, 10))), e.create(at(hold(src, dst, 20)))
	tooMuch, canceled := e.create(at(transfer(src, dst, 1000))), e.create(at(transfer(src, dst, 1)))
	denied, approve := e.create(at(transfer(src, dst, 2))), e.create(at(transfer(src, dst, 3)))
	orphan, _, err := e.svc.CreateTransfer(e.ctx, child, at(transfer(src, dst, 4)))
	must(t, err)
	lapsedReq := at(hold(src, dst, 5))
	lapsedReq.ExpiresAt = new(lapsedReq.ExecuteAt.Add(time.Millisecond))
	lapsed := e.create(lapsedReq)
	wantStatus(t, posts, domain.StatusScheduled)
	_, err = e.capture(posts.ID, false)
	wantCode(t, err, domain.CodeInvalidState)
	got, err := e.svc.ReleaseTransfer(e.ctx, e.actor, canceled.ID)
	must(t, err)
	wantStatus(t, got, domain.StatusReleased)
	e.balances(src, "100", "100", "0")
	e.runDue(0)

	e.fake.authority = func(a domain.Actor) (domain.Actor, error) {
		if a.Principal.ID == child.Principal.ID {
			return domain.Actor{}, domain.Denied(domain.CodePolicyDenied, "revoked")
		}
		return a, nil
	}
	e.fake.set(func(r domain.AdmissionRequest) domain.PolicyOutcome {
		if r.Actor.Principal.ID != e.actor.Principal.ID || len(r.Actor.Principal.Scopes) == 0 {
			t.Errorf("executed as %+v, want the initiator", r.Actor)
		}
		switch r.TransferID {
		case denied.ID:
			return domain.PolicyOutcome{Decision: domain.DecisionDenied, Code: domain.CodePolicyHourlyLimit}
		case approve.ID:
			return domain.PolicyOutcome{Decision: domain.DecisionApprovalRequired}
		}
		return domain.PolicyOutcome{Decision: domain.DecisionAllowed}
	})
	time.Sleep(450 * time.Millisecond)
	e.runDue(7)
	e.runDue(0)

	got = e.get(posts.ID)
	wantStatus(t, got, domain.StatusPosted)
	if got.AdmissionID == "" || got.SettledAt == nil || got.Legs[0].Captured.String() != "10" {
		t.Errorf("executed: %s", asJSON(t, got))
	}
	wantStatus(t, e.get(holds.ID), domain.StatusHeld)
	if got = e.get(approve.ID); got.Status != domain.StatusAwaitingApproval || got.ApprovalID == "" {
		t.Errorf("above the threshold: %s", asJSON(t, got))
	}
	for id, code := range map[string]domain.Code{
		tooMuch.ID: domain.CodeInsufficientFunds, denied.ID: domain.CodePolicyHourlyLimit,
		orphan.ID: domain.CodePolicyDenied, lapsed.ID: domain.CodeInvalidState,
	} {
		if got := e.get(id); got.Status != domain.StatusFailed || got.FailureCode != string(code) {
			t.Errorf("transfer %s: %s %s, want failed %s", id, got.Status, got.FailureCode, code)
		}
	}
	e.deniedInTx(2)
	e.balances(src, "90", "67", "0")

	// A failed scheduled transfer keeps its reference.
	again := transfer(src, dst, 1000)
	again.Reference = tooMuch.Reference
	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, again)
	wantCode(t, err, domain.CodeReferenceConflict)
}
