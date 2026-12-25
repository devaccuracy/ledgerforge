package ledger_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func TestScheduledNeedsCurrentScope(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := transfer(e.funded(100), e.account("0"), 70)
	req.ExecuteAt = in(30*time.Minute + 50*time.Millisecond)
	scheduled := e.create(req)
	e.exec(`UPDATE lf.principals SET scopes = '{transfers:read}' WHERE id = $1`, e.actor.Principal.ID)
	e.elapse()
	e.runDue(1)
	got := e.get(scheduled.ID)
	if got.Status != domain.StatusFailed || got.FailureCode != string(domain.CodeForbidden) {
		t.Errorf("got %s %s, want failed forbidden", got.Status, got.FailureCode)
	}
	e.deniedInTx(1)
}

func TestBatchLocksBudgetsOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	later := transfer(src, dst, 1)
	later.ExecuteAt = in(time.Hour)
	_, err := e.svc.CreateBatch(e.ctx, e.actor, []domain.CreateTransfer{transfer(src, dst, 1), later, hold(src, dst, 2)})
	must(t, err)
	if len(e.fake.budgets) != 1 || len(e.fake.budgets[0]) != 2 {
		t.Errorf("LockBudgets calls: %+v, want one with the two transfers admitted now", e.fake.budgets)
	}
}

// contended fails every admission the way PostgreSQL reports a deadlock.
type contended struct{ *fakeAdmitter }

func (contended) Admit(context.Context, pgx.Tx, domain.AdmissionRequest) (domain.Admission, error) {
	return domain.Admission{}, &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
}

func TestContentionIsUnavailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, _, err := ledger.New(e.db, contended{e.fake}).CreateTransfer(e.ctx, e.actor, transfer(e.funded(1), e.account("0"), 1))
	if d := wantCode(t, err, domain.CodeUnavailable); d.Status != 503 || strings.Contains(d.Message, "deadlock") {
		t.Errorf("got %d %q", d.Status, d.Message)
	}
}

func TestCaptureReference(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(200), e.account("0")
	h, other := e.create(hold(src, dst, 100)), e.create(hold(src, dst, 50))
	capture := func(id, reference string, keepOpen bool, legs ...domain.LegAmount) (domain.Transfer, error) {
		return e.svc.CaptureTransfer(e.ctx, e.actor, id, domain.CaptureTransfer{Reference: reference, KeepOpen: keepOpen, Legs: legs})
	}
	captured := func(want string, got domain.Transfer, err error) {
		t.Helper()
		must(t, err)
		if c := got.Legs[0].Captured.String(); c != want || asJSON(t, got) != asJSON(t, e.get(got.ID)) {
			t.Errorf("captured %s, want %s", c, want)
		}
	}
	_, err := capture(h.ID, "", true, leg(0, 30))
	wantCode(t, err, domain.CodeInvalidRequest)
	_, err = capture(h.ID, strings.Repeat("x", 201), true, leg(0, 30))
	wantCode(t, err, domain.CodeInvalidRequest)

	for range 2 { // the second is a retry
		got, err := capture(h.ID, "a", true, leg(0, 30))
		captured("30", got, err)
	}
	got, err := capture(h.ID, "b", true, leg(0, 20))
	captured("50", got, err)
	got, err = capture(h.ID, "a", true, leg(0, 30)) // a retry after a later capture
	captured("50", got, err)
	_, err = capture(h.ID, "a", true, leg(0, 31))
	wantCode(t, err, domain.CodeReferenceConflict)
	_, err = capture(h.ID, "a", false, leg(0, 30))
	wantCode(t, err, domain.CodeReferenceConflict)
	got, err = capture(other.ID, "a", true, leg(0, 5)) // references belong to one transfer
	captured("5", got, err)

	// A capture that is refused leaves its reference free.
	_, err = capture(h.ID, "c", true, leg(0, 51))
	wantCode(t, err, domain.CodeCaptureExceedsHold)
	parallel(16, func(int) {
		if _, err := capture(h.ID, "c", true, leg(0, 10)); err != nil {
			t.Error(err)
		}
	})
	captured("60", e.get(h.ID), nil)

	got, err = capture(h.ID, "last", false, leg(0, 15))
	captured("75", got, err)
	e.fake.settleErr = domain.Denied(domain.CodePolicyFrozen, "frozen")
	for _, r := range []struct {
		reference string
		keepOpen  bool
		amount    int64
	}{{"last", false, 15}, {"a", true, 30}} { // retries after the hold has closed, even while frozen
		got, err = capture(h.ID, r.reference, r.keepOpen, leg(0, r.amount))
		captured("75", got, err)
	}
	var references string
	must(t, e.db.Pool.QueryRow(e.ctx, `SELECT string_agg(payload->>'capture_reference', ' ' ORDER BY id)
		FROM lf.events WHERE subject_id = $1`, h.ID).Scan(&references))
	if references != "a b c last" {
		t.Errorf("events carry capture references %q", references)
	}
	if _, err := e.db.Pool.Exec(e.ctx, `DELETE FROM lf.captures`); err == nil {
		t.Error("captures can be deleted")
	}
}

func TestReleaseNeedsAuthority(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	h := e.create(hold(e.funded(10), e.account("0"), 10))
	done := domain.CaptureTransfer{Reference: "part", KeepOpen: true, Legs: []domain.LegAmount{leg(0, 1)}}
	_, err := e.svc.CaptureTransfer(e.ctx, e.actor, h.ID, done)
	must(t, err)
	stranger := storetest.Actor(t, e.db, e.ws, domain.PrincipalAgent, nil, domain.ScopeTransfersWrite)
	e.fake.releaseErr = domain.Denied(domain.CodePolicyDenied, "not yours")
	_, err = e.svc.ReleaseTransfer(e.ctx, stranger, h.ID)
	wantCode(t, err, domain.CodePolicyDenied)
	_, err = e.svc.CaptureTransfer(e.ctx, stranger, h.ID, done) // a replay shows the transfer too
	wantCode(t, err, domain.CodePolicyDenied)
	// A refusal is recorded for a caller without a principal as well.
	_, err = e.svc.ReleaseTransfer(e.ctx, domain.Actor{WorkspaceID: e.ws, Operator: true}, h.ID)
	wantCode(t, err, domain.CodePolicyDenied)
	if n := len(e.fake.denials); n != 3 {
		t.Errorf("recorded %d denials, want 3", n)
	}
	wantStatus(t, e.get(h.ID), domain.StatusHeld)
}

func TestRunDueMovesPastFailures(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	e.fake.broken = map[string]bool{}
	for range 5 {
		req := transfer(src, dst, 1)
		req.ExecuteAt = in(30*time.Minute + 100*time.Millisecond)
		e.fake.broken[e.create(req).ID] = true
	}
	good := hold(src, dst, 50)
	good.ExpiresAt = in(30*time.Minute + 150*time.Millisecond)
	healthy := e.create(good)
	e.elapse()
	var log bytes.Buffer
	e.svc.Logger = slog.New(slog.NewTextHandler(&log, nil))
	if n, err := e.svc.RunDue(e.ctx, 2); n != 1 || err != nil {
		t.Errorf("RunDue: %d %v", n, err)
	}
	wantStatus(t, e.get(healthy.ID), domain.StatusExpired)
	for id := range e.fake.broken {
		if n := strings.Count(log.String(), id); n != 1 {
			t.Errorf("transfer %s was logged %d times, want once", id, n)
		}
		wantStatus(t, e.get(id), domain.StatusScheduled)
	}
	e.fake.broken = nil // once repaired, they execute
	e.runDue(5)
}

func TestRunDueSharesFairly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	due := in(30*time.Minute + 100*time.Millisecond)
	for range 10 {
		req := transfer(src, dst, 1)
		req.ExecuteAt = due
		e.create(req)
	}
	ws := storetest.Workspace(t, e.db)
	other := storetest.Actor(t, e.db, ws, domain.PrincipalService, nil, domain.ScopeAll)
	req := transfer(storetest.Account(t, e.db, ws, "USD", ""), storetest.Account(t, e.db, ws, "USD", "0"), 1)
	req.ExecuteAt = in(30*time.Minute + 150*time.Millisecond)
	late, _, err := e.svc.CreateTransfer(e.ctx, other, req)
	must(t, err)
	e.elapse()
	if n, err := e.svc.RunDue(e.ctx, 2); n != 2 || err != nil {
		t.Fatalf("RunDue: %d %v", n, err)
	}
	got, err := e.svc.GetTransfer(e.ctx, other, late.ID)
	must(t, err)
	wantStatus(t, got, domain.StatusPosted)
}

func TestPassThroughNeedingApproval(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, mid, c := e.funded(3_000_000), e.account("0"), e.account("0")
	req := domain.CreateTransfer{Reference: "pass", Legs: []domain.LegInput{
		{Source: a, Destination: mid, Asset: "USD", Amount: domain.NewAmount(3_000_000)},
		{Source: mid, Destination: c, Asset: "USD", Amount: domain.NewAmount(3_000_000)}}}
	e.fake.requireApproval()
	_, _, err := e.svc.CreateTransfer(e.ctx, e.actor, req)
	d := wantCode(t, err, domain.CodeInsufficientFunds)
	if !strings.Contains(d.Message, "reserves the funds") || !strings.Contains(d.Message, "30,000.00 USD") || d.Details["requested"] != "3000000" {
		t.Errorf("message %q, details %v", d.Message, d.Details)
	}
	e.fake.allow()
	e.create(req)
}

func TestAmountsInMessages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, err := e.svc.PutAsset(e.ctx, e.actor, "JPY", 0)
	must(t, err)
	src, dst := storetest.Account(t, e.db, e.ws, "JPY", "-1500"), storetest.Account(t, e.db, e.ws, "JPY", "0")
	req := transfer(src, dst, 1_234_567)
	req.Asset = "JPY"
	_, _, err = e.svc.CreateTransfer(e.ctx, e.actor, req)
	if m := wantCode(t, err, domain.CodeInsufficientFunds).Message; !strings.Contains(m, "1,234,567 JPY") || !strings.Contains(m, "-1,500 JPY") {
		t.Errorf("message %q", m)
	}
	h := e.create(hold(e.funded(105), e.account("0"), 105))
	_, err = e.capture(h.ID, false, leg(0, 100_000))
	if m := wantCode(t, err, domain.CodeCaptureExceedsHold).Message; !strings.Contains(m, "1.05 USD") || !strings.Contains(m, "1,000.00 USD") {
		t.Errorf("message %q", m)
	}
	_, err = e.capture(h.ID, false, leg(0, 5))
	must(t, err)
	_, err = e.reverse(h.ID, leg(0, 6))
	if m := wantCode(t, err, domain.CodeReversalExceedsPosted).Message; !strings.Contains(m, "0.05 USD") {
		t.Errorf("message %q", m)
	}
}

func TestEffectiveTimeOfLaterPostings(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	at := func(ago time.Duration, req domain.CreateTransfer) domain.Transfer {
		req.EffectiveAt = in(-ago)
		return e.create(req)
	}
	// postedAt is the effective time of a transfer's posted entries.
	postedAt := func(id string) (out time.Time) {
		t.Helper()
		must(t, e.db.Pool.QueryRow(e.ctx, `SELECT DISTINCT effective_at FROM lf.entries WHERE transfer_id = $1 AND bucket = 'posted'`, id).Scan(&out))
		return out
	}
	// A capture is effective when it happens, however far back the hold is dated.
	h := at(24*time.Hour, hold(src, dst, 10))
	got, err := e.capture(h.ID, false)
	must(t, err)
	if !postedAt(h.ID).Equal(*got.SettledAt) {
		t.Errorf("capture effective at %s, settled at %s", postedAt(h.ID), got.SettledAt)
	}
	e.fake.requireApproval()
	skewed, backdated := at(30*time.Second, transfer(src, dst, 10)), at(24*time.Hour, transfer(src, dst, 10))
	var wg sync.WaitGroup
	for _, id := range []string{skewed.ID, backdated.ID} {
		wg.Go(func() {
			if _, err := e.decide(id, true); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if !postedAt(skewed.ID).Equal(*e.get(skewed.ID).SettledAt) {
		t.Error("clock skew was treated as backdating")
	}
	if !postedAt(backdated.ID).Equal(backdated.EffectiveAt) {
		t.Error("an approved transfer lost its backdated effective time")
	}
}
