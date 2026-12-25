package ledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// fakeAdmitter allows everything unless told otherwise, and records its calls. It writes
// admissions and approvals, because the schema requires the rows.
type fakeAdmitter struct {
	db *store.DB
	// noRows skips the admission row, so that benchmarks measure only the ledger.
	noRows bool

	mu        sync.Mutex
	decide    func(domain.AdmissionRequest) domain.PolicyOutcome
	settleErr error
	broken    map[string]bool // transfers whose admission fails with an internal error
	// authority replaces the scopes a principal has now; an error means it has none.
	authority func(domain.Actor) (domain.Actor, error)
	// releaseErr is what CheckRelease answers to anyone but the workspace's main actor.
	releaseErr error
	main       string
	ttl        time.Duration

	admitted []domain.AdmissionRequest
	denials  []recordedDenial
	releases []recordedRelease
	closed   []domain.ApprovalStatus
	budgets  [][]domain.AdmissionRequest // LockBudgets calls
}

type recordedDenial struct {
	req    domain.AdmissionRequest
	denial *domain.Error
}

type recordedRelease struct {
	transfer domain.Transfer
	released map[string]domain.Amount
	final    bool
}

var _ domain.Admitter = (*fakeAdmitter)(nil)

func outcome(decision domain.Decision, code domain.Code) func(domain.AdmissionRequest) domain.PolicyOutcome {
	return func(domain.AdmissionRequest) domain.PolicyOutcome {
		return domain.PolicyOutcome{Decision: decision, Code: code, Message: "fake decision"}
	}
}

func (f *fakeAdmitter) set(decide func(domain.AdmissionRequest) domain.PolicyOutcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decide = decide
}

func (f *fakeAdmitter) requireApproval() { f.set(outcome(domain.DecisionApprovalRequired, "")) }
func (f *fakeAdmitter) deny(code domain.Code) {
	f.set(outcome(domain.DecisionDenied, code))
}
func (f *fakeAdmitter) allow() { f.set(nil) }

func (f *fakeAdmitter) Preview(_ context.Context, _ domain.Querier, req domain.AdmissionRequest) (domain.PolicyOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.decide == nil {
		return domain.PolicyOutcome{Decision: domain.DecisionAllowed}, nil
	}
	return f.decide(req), nil
}

func (f *fakeAdmitter) Admit(ctx context.Context, tx pgx.Tx, req domain.AdmissionRequest) (domain.Admission, error) {
	o, _ := f.Preview(ctx, tx, req)
	f.mu.Lock()
	f.admitted = append(f.admitted, req)
	broken := f.broken[req.TransferID]
	f.mu.Unlock()
	if broken {
		return domain.Admission{}, errors.New("cannot read the policy")
	}
	if o.Decision == domain.DecisionDenied {
		return domain.Admission{}, domain.Denied(o.Code, "%s", o.Message)
	}
	adm := domain.Admission{ID: store.NewID(store.PrefixAdmission), PrincipalID: req.Actor.Principal.ID, Decision: o.Decision}
	if f.noRows {
		return adm, nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO lf.admissions (id, workspace_id, principal_id, transfer_id, reference, decision)
		VALUES ($1, $2, $3, $4, $5, $6)`, adm.ID, req.Actor.WorkspaceID, adm.PrincipalID, req.TransferID, req.Reference, adm.Decision)
	return adm, err
}

func (f *fakeAdmitter) OpenApproval(ctx context.Context, tx pgx.Tx, adm domain.Admission, transferID string) (domain.Approval, error) {
	f.mu.Lock()
	ttl := f.ttl
	f.mu.Unlock()
	if ttl == 0 {
		ttl = 24 * time.Hour
	}
	a := domain.Approval{ID: store.NewID(store.PrefixApproval), TransferID: transferID, Status: domain.ApprovalPending}
	_, err := tx.Exec(ctx, `INSERT INTO lf.approvals (id, workspace_id, transfer_id, admission_id, requested_by, expires_at)
		SELECT $1, workspace_id, $2, $3, $4, $5 FROM lf.transfers WHERE id = $2`,
		a.ID, transferID, adm.ID, adm.PrincipalID, store.Now().Add(ttl))
	return a, err
}

func (f *fakeAdmitter) RecordDenial(_ context.Context, req domain.AdmissionRequest, denial *domain.Error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.denials = append(f.denials, recordedDenial{req, denial})
	return nil
}

func (f *fakeAdmitter) RecordDenialTx(ctx context.Context, tx pgx.Tx, req domain.AdmissionRequest, denial *domain.Error) error {
	if req.Actor.Principal.ID == "" {
		return errors.New("a denial needs a principal")
	}
	_, err := tx.Exec(ctx, `INSERT INTO lf.admissions (id, workspace_id, principal_id, transfer_id, reference, decision, code)
		VALUES ($1, $2, $3, $4, $5, 'denied', $6)`, store.NewID(store.PrefixAdmission), req.Actor.WorkspaceID,
		req.Actor.Principal.ID, req.TransferID, req.Reference, denial.Code)
	return err
}

func (f *fakeAdmitter) Authority(ctx context.Context, tx pgx.Tx, workspaceID, principalID string) (domain.Actor, error) {
	a := domain.Actor{WorkspaceID: workspaceID, Principal: domain.Principal{ID: principalID}}
	if err := tx.QueryRow(ctx, `SELECT scopes FROM lf.principals WHERE workspace_id = $1 AND id = $2`, workspaceID, principalID).
		Scan(&a.Principal.Scopes); err != nil {
		return a, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authority != nil {
		return f.authority(a)
	}
	return a, nil
}

func (f *fakeAdmitter) CheckCaller(context.Context, pgx.Tx, domain.Actor, ...string) error {
	return nil
}

func (f *fakeAdmitter) LockBudgets(_ context.Context, _ pgx.Tx, reqs []domain.AdmissionRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.budgets = append(f.budgets, reqs)
	return nil
}

func (f *fakeAdmitter) CheckRelease(_ context.Context, _ pgx.Tx, _ domain.Transfer, a domain.Actor) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a.Principal.ID != f.main {
		return f.releaseErr
	}
	return nil
}

func (f *fakeAdmitter) CheckSettle(context.Context, pgx.Tx, domain.Transfer, domain.Actor) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settleErr
}

func (f *fakeAdmitter) Release(_ context.Context, _ pgx.Tx, t domain.Transfer, released map[string]domain.Amount, final bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, recordedRelease{t, released, final})
	return nil
}

func (f *fakeAdmitter) CloseApproval(ctx context.Context, tx pgx.Tx, transferID string, status domain.ApprovalStatus, _ string) error {
	f.mu.Lock()
	f.closed = append(f.closed, status)
	f.mu.Unlock()
	_, err := tx.Exec(ctx, `UPDATE lf.approvals SET status = $2 WHERE transfer_id = $1 AND status = 'pending'`, transferID, status)
	return err
}

type env struct {
	testing.TB
	ctx   context.Context
	db    *store.DB
	fake  *fakeAdmitter
	svc   *ledger.Service
	ws    string
	actor domain.Actor
}

// newEnv gives a test its own database. When the test ends, the books must balance.
func newEnv(t testing.TB) *env {
	t.Helper()
	db := storetest.New(t)
	e := &env{TB: t, ctx: context.Background(), db: db, fake: &fakeAdmitter{db: db}, ws: storetest.Workspace(t, db)}
	e.svc = ledger.New(db, e.fake)
	e.actor = storetest.Actor(t, db, e.ws, domain.PrincipalService, nil, domain.ScopeAll)
	e.fake.main = e.actor.Principal.ID
	t.Cleanup(func() { assertBooks(t, db) })
	return e
}

func (e *env) account(floor string) string { return storetest.Account(e, e.db, e.ws, "USD", floor) }

// funded returns an account with floor 0 that received amount through a real transfer.
func (e *env) funded(amount int64) string {
	e.Helper()
	acc := e.account("0")
	e.fake.allow()
	e.create(transfer(e.account(""), acc, amount))
	return acc
}

func (e *env) create(in domain.CreateTransfer) domain.Transfer {
	e.Helper()
	t, replayed, err := e.svc.CreateTransfer(e.ctx, e.actor, in)
	if err != nil || replayed {
		e.Fatalf("create %s: replayed=%v err=%v", in.Reference, replayed, err)
	}
	return t
}

func (e *env) get(id string) domain.Transfer {
	e.Helper()
	t, err := e.svc.GetTransfer(e.ctx, e.actor, id)
	must(e, err)
	return t
}

// balances asserts an account's balance, available and held credits.
func (e *env) balances(id, balance, available, incoming string) {
	e.Helper()
	a, err := e.svc.GetAccount(e.ctx, e.actor, id)
	must(e, err)
	if b := a.Balances; b.Balance.String() != balance || b.Available.String() != available || b.HeldCredits.String() != incoming {
		e.Errorf("account %s: balance=%s available=%s held_credits=%s, want %s %s %s", id, b.Balance, b.Available, b.HeldCredits, balance, available, incoming)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.Helper()
	_, err := e.db.Pool.Exec(e.ctx, sql, args...)
	must(e, err)
}

// elapse lets an hour pass for every stored deadline, so tests do not depend on how fast they run.
func (e *env) elapse() {
	e.Helper()
	e.exec(`UPDATE lf.transfers SET execute_at = execute_at - interval '1 hour', expires_at = expires_at - interval '1 hour',
			next_attempt_at = next_attempt_at - interval '1 hour'
		WHERE status IN ('scheduled', 'held', 'awaiting_approval')`)
	e.exec(`UPDATE lf.approvals SET expires_at = expires_at - interval '1 hour' WHERE status = 'pending'`)
}

func transfer(source, destination string, amount int64) domain.CreateTransfer {
	return domain.CreateTransfer{Reference: store.NewID("ref"), Source: source, Destination: destination, Asset: "USD", Amount: amt(amount)}
}

func hold(source, destination string, amount int64) domain.CreateTransfer {
	in := transfer(source, destination, amount)
	in.Mode = domain.ModeHold
	return in
}

func amt(n int64) *domain.Amount { return new(domain.NewAmount(n)) }

func leg(n int, amount int64) domain.LegAmount {
	return domain.LegAmount{Leg: n, Amount: domain.NewAmount(amount)}
}

func in(d time.Duration) *time.Time { return new(time.Now().Add(d)) }

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantCode(t testing.TB, err error, code domain.Code) *domain.Error {
	t.Helper()
	if !domain.IsCode(err, code) {
		t.Fatalf("got error %v, want code %s", err, code)
	}
	return domain.AsError(err)
}

func wantStatus(t testing.TB, got domain.Transfer, status domain.TransferStatus) {
	t.Helper()
	if got.Status != status {
		t.Fatalf("transfer %s is %s, want %s", got.ID, got.Status, status)
	}
}

func asJSON(t testing.TB, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	must(t, err)
	return string(b)
}

// assertBooks replays the whole database: counters against entries, debits against credits,
// legs against entries, reversals against originals, and events against transfers.
func assertBooks(t testing.TB, db *store.DB) {
	t.Helper()
	checks := map[string]string{
		"counters differ from replayed entries": `
			SELECT a.id FROM lf.accounts a LEFT JOIN lf.entries e ON e.account_id = a.id GROUP BY a.id
			HAVING (a.posted_debits, a.posted_credits, a.held_debits, a.held_credits) IS DISTINCT FROM (
				COALESCE(sum(e.amount) FILTER (WHERE e.bucket = 'posted' AND e.side = 'debit'), 0),
				COALESCE(sum(e.amount) FILTER (WHERE e.bucket = 'posted' AND e.side = 'credit'), 0),
				COALESCE(sum(e.amount) FILTER (WHERE e.bucket = 'held' AND e.side = 'debit'), 0),
				COALESCE(sum(e.amount) FILTER (WHERE e.bucket = 'held' AND e.side = 'credit'), 0))`,
		"debits differ from credits": `
			SELECT a.asset || ' ' || e.bucket FROM lf.entries e JOIN lf.accounts a ON a.id = e.account_id GROUP BY a.asset, e.bucket
			HAVING sum(CASE e.side WHEN 'debit' THEN e.amount ELSE -e.amount END) <> 0`,
		"leg disagrees with its entries": `
			SELECT l.transfer_id || ' leg ' || l.leg_no FROM lf.transfer_legs l JOIN lf.transfers t ON t.id = l.transfer_id
			LEFT JOIN lf.entries e ON e.transfer_id = l.transfer_id AND e.leg_no = l.leg_no AND e.side = 'debit'
			GROUP BY l.transfer_id, l.leg_no, t.status
			HAVING COALESCE(sum(e.amount) FILTER (WHERE e.bucket = 'posted'), 0) <> l.captured
				OR COALESCE(sum(e.amount) FILTER (WHERE e.bucket = 'held'), 0) <>
					CASE WHEN t.status IN ('held', 'awaiting_approval') THEN l.amount - l.captured - l.released ELSE 0 END
				OR (t.status = 'posted' AND l.captured + l.released <> l.amount)`,
		"reversed differs from posted reversals": `
			SELECT o.transfer_id || ' leg ' || o.leg_no FROM lf.transfer_legs o
			LEFT JOIN lf.transfers r ON r.reverses_id = o.transfer_id AND r.status = 'posted'
			LEFT JOIN lf.transfer_legs l ON l.transfer_id = r.id AND l.leg_no = o.leg_no
			GROUP BY o.transfer_id, o.leg_no HAVING o.reversed <> COALESCE(sum(l.amount), 0)`,
		"last event disagrees with the transfer": `
			SELECT t.id FROM lf.transfers t LEFT JOIN LATERAL (SELECT payload FROM lf.events
				WHERE subject_id = t.id AND subject_type = 'transfer' ORDER BY id DESC LIMIT 1) e ON true
			WHERE e.payload->>'status' IS DISTINCT FROM t.status`,
		"entry has neither its transfer's time nor its event's": `
			SELECT e.id::text FROM lf.entries e JOIN lf.transfers t ON t.id = e.transfer_id
			WHERE e.effective_at <> t.effective_at AND NOT EXISTS (SELECT 1 FROM lf.events v
				WHERE v.subject_type = 'transfer' AND v.subject_id = t.id AND v.occurred_at = e.effective_at)`,
	}
	for problem, sql := range checks {
		rows, err := db.Pool.Query(context.Background(), sql)
		must(t, err)
		bad, err := pgx.CollectRows(rows, pgx.RowTo[string])
		must(t, err)
		if len(bad) > 0 {
			t.Errorf("%s: %v", problem, bad)
		}
	}
}
