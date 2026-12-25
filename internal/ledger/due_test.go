package ledger_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// tenant is another workspace with an unlimited source account.
type tenant struct {
	who      domain.Actor
	src, dst string
}

func (e *env) tenant() tenant {
	ws := storetest.Workspace(e, e.db)
	return tenant{storetest.Actor(e, e.db, ws, domain.PrincipalService, nil, domain.ScopeAll),
		storetest.Account(e, e.db, ws, "USD", ""), storetest.Account(e, e.db, ws, "USD", "0")}
}

func (e *env) schedule(w tenant, after time.Duration) domain.Transfer {
	e.Helper()
	req := transfer(w.src, w.dst, 1)
	req.ExecuteAt = in(after)
	t, _, err := e.svc.CreateTransfer(e.ctx, w.who, req)
	must(e, err)
	return t
}

func (e *env) holdUntil(w tenant, after time.Duration) domain.Transfer {
	e.Helper()
	req := hold(w.src, w.dst, 1)
	req.ExpiresAt = in(after)
	t, _, err := e.svc.CreateTransfer(e.ctx, w.who, req)
	must(e, err)
	return t
}

func (e *env) wantStored(id string, want domain.TransferStatus) {
	e.Helper()
	var got domain.TransferStatus
	must(e, e.db.Pool.QueryRow(e.ctx, `SELECT status FROM lf.transfers WHERE id = $1`, id).Scan(&got))
	if got != want {
		e.Errorf("transfer %s is %s, want %s", id, got, want)
	}
}

func quiet(s *ledger.Service) *ledger.Service {
	s.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	return s
}

func TestStuckLockDoesNotBlockOthers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	quiet(e.svc)
	stuck, healthy := e.tenant(), e.tenant()
	blocked := e.schedule(stuck, time.Minute)
	expired := e.holdUntil(stuck, time.Minute) // needs the same account
	other, otherHold := e.schedule(healthy, 2*time.Minute), e.holdUntil(healthy, 2*time.Minute)
	e.elapse()
	tx, err := e.db.Pool.Begin(e.ctx)
	must(t, err)
	defer tx.Rollback(e.ctx) //nolint:errcheck
	_, err = tx.Exec(e.ctx, `SELECT 1 FROM lf.accounts WHERE id = $1 FOR NO KEY UPDATE`, stuck.src)
	must(t, err)
	ctx, cancel := context.WithTimeout(e.ctx, 40*time.Second)
	defer cancel()
	if n, err := e.svc.RunDue(ctx, 10); n != 2 || err != nil {
		t.Fatalf("RunDue: %d %v, want 2", n, err)
	}
	e.wantStored(other.ID, domain.StatusPosted)
	e.wantStored(otherHold.ID, domain.StatusExpired)
	must(t, tx.Rollback(e.ctx))
	e.elapse()
	e.runDue(2)
	e.wantStored(blocked.ID, domain.StatusPosted)
	e.wantStored(expired.ID, domain.StatusExpired)
}

func TestFailuresDoNotDelayTheirWorkspace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	quiet(e.svc)
	w := e.tenant()
	e.fake.broken = map[string]bool{}
	for range 60 {
		e.fake.broken[e.schedule(w, time.Minute).ID] = true
	}
	few := e.tenant()
	for range 3 {
		e.fake.broken[e.schedule(few, time.Minute).ID] = true
	}
	healthy := e.schedule(few, 2*time.Minute)
	expired := e.holdUntil(w, 3*time.Minute)
	e.elapse()
	e.runDue(2)
	e.wantStored(expired.ID, domain.StatusExpired)
	e.wantStored(healthy.ID, domain.StatusPosted)
}

func TestBacklogsElsewhereDoNotDelay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const backlogs, limit = 12, 4
	for range backlogs {
		w := e.tenant()
		for range 3 {
			e.schedule(w, time.Minute)
			e.holdUntil(w, time.Minute)
		}
	}
	late := e.tenant()
	transfer, expired := e.schedule(late, 30*time.Minute), e.holdUntil(late, 30*time.Minute)
	e.elapse()
	run := func(want int) {
		t.Helper()
		if n, err := e.svc.RunDue(e.ctx, limit); n != want || err != nil {
			t.Fatalf("RunDue: %d %v, want %d", n, err, want)
		}
	}
	// Three of every four places are for expiries, so 13 workspaces have had one after 5 runs,
	// and a scheduled transfer after 13.
	for range 5 {
		run(limit)
	}
	e.wantStored(expired.ID, domain.StatusExpired)
	for range 8 {
		run(limit)
	}
	e.wantStored(transfer.ID, domain.StatusPosted)
}

type panicking struct {
	*fakeAdmitter
	id string
}

func (p panicking) Admit(ctx context.Context, tx pgx.Tx, r domain.AdmissionRequest) (domain.Admission, error) {
	if r.TransferID == p.id {
		panic("boom")
	}
	return p.fakeAdmitter.Admit(ctx, tx, r)
}

func TestPanicPutsTheTransferOff(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	w := e.tenant()
	bad, good := e.schedule(w, time.Minute), e.schedule(w, 2*time.Minute)
	e.elapse()
	svc := ledger.New(e.db, panicking{e.fake, bad.ID})
	var log bytes.Buffer
	svc.Logger = slog.New(slog.NewTextHandler(&log, nil))
	if n, err := svc.RunDue(e.ctx, 10); n != 1 || err != nil {
		t.Fatalf("RunDue: %d %v, want 1", n, err)
	}
	e.wantStored(good.ID, domain.StatusPosted)
	e.wantStored(bad.ID, domain.StatusScheduled)
	if s := log.String(); !strings.Contains(s, "boom") || !strings.Contains(s, "due_test.go") || !strings.Contains(s, bad.ID) {
		t.Errorf("the log lacks the panic, its stack or the transfer:\n%s", s)
	}
	if n := e.db.Pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("%d connections leaked", n)
	}
	e.elapse()
	e.runDue(1)
}
