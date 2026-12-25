package ledger_test

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/ledger"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// TestConcurrentWithRealPolicy mixes every operation under real budgets and approvals. Callers
// may see refusals, but never a deadlock or an internal error, and afterwards the budgets must
// match the charges as exactly as the counters match the entries.
func TestConcurrentWithRealPolicy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	engine := policy.New(e.db)
	svc := ledger.New(e.db, engine)
	engine.UseSettler(svc)

	parent := storetest.Actor(t, e.db, e.ws, domain.PrincipalAgent, nil, domain.ScopeAll)
	agents := []domain.Actor{parent}
	for range 2 {
		agents = append(agents, storetest.Actor(t, e.db, e.ws, domain.PrincipalAgent, &parent, domain.ScopeAll))
	}
	boss := storetest.Actor(t, e.db, e.ws, domain.PrincipalHuman, nil, domain.ScopeAll, domain.ScopeApprovalsDecide)
	e.exec(`INSERT INTO lf.policies (principal_id, workspace_id, version, document, updated_by) VALUES ($1, $2, 1, $3::text::jsonb, 'test')`,
		parent.Principal.ID, e.ws, `{"rules":[
			{"asset":"USD","daily_limit":"6000","lifetime_limit":"30000","approval_above":"40"},
			{"asset":"EUR","hourly_limit":"20000","approval_above":"40"}]}`)
	assets := []string{"USD", "EUR"}
	accounts := map[string][]string{}
	for _, asset := range assets {
		outside := storetest.Account(t, e.db, e.ws, asset, "")
		for range 4 {
			acc := storetest.Account(t, e.db, e.ws, asset, "0")
			accounts[asset] = append(accounts[asset], acc)
			fund := transfer(outside, acc, 2000)
			fund.Asset = asset
			_, _, err := svc.CreateTransfer(e.ctx, e.actor, fund)
			must(t, err)
		}
	}

	var mu sync.Mutex
	var known []domain.Transfer
	counts := map[string]int{}
	pick := func() domain.Transfer {
		mu.Lock()
		defer mu.Unlock()
		if len(known) == 0 {
			return domain.Transfer{ID: "trf_none", Legs: make([]domain.Leg, 1)}
		}
		return known[len(known)-1-rand.IntN(min(len(known), 60))]
	}
	note := func(op string, err error, made ...domain.Transfer) {
		result := "ok"
		if err != nil {
			code := domain.AsError(err).Code
			result = string(code)
			if code == domain.CodeInternal || code == domain.CodeUnavailable || code == domain.CodeInvalidRequest {
				t.Errorf("%s: %v", op, err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		counts[op+" "+result]++
		if err == nil {
			known = append(known, made...)
		}
	}
	randomTransfer := func() domain.CreateTransfer {
		c := domain.CreateTransfer{Reference: store.NewID("ref")}
		for range 1 + rand.IntN(4) {
			asset, i := assets[rand.IntN(2)], rand.IntN(4)
			c.Legs = append(c.Legs, domain.LegInput{Source: accounts[asset][i], Destination: accounts[asset][(i+1+rand.IntN(3))%4],
				Asset: asset, Amount: domain.NewAmount(int64(1 + rand.IntN(35)))})
		}
		switch rand.IntN(6) {
		case 0, 1:
			c.Mode = domain.ModeHold
		case 2:
			c.Mode, c.ExpiresAt = domain.ModeHold, in(time.Duration(200+rand.IntN(400))*time.Millisecond)
		case 3:
			c.ExecuteAt = in(time.Duration(200+rand.IntN(300)) * time.Millisecond)
		}
		return c
	}
	someLegs := func(tr domain.Transfer) (legs []domain.LegAmount) {
		for i := range tr.Legs {
			if rand.IntN(2) == 0 {
				legs = append(legs, leg(i, int64(1+rand.IntN(15))))
			}
		}
		return legs
	}

	operations := []string{"create", "batch", "capture", "release", "reverse", "approve", "reject", "due(true)"}
	missing := func() (out []string) {
		mu.Lock()
		defer mu.Unlock()
		for _, op := range operations {
			if counts[op+" ok"] == 0 {
				out = append(out, op)
			}
		}
		return out
	}
	// On a busy machine it takes longer until every operation has succeeded at least once.
	start := time.Now()
	running := func() bool {
		d := time.Since(start)
		return d < 6*time.Second || d < 15*time.Second && len(missing()) > 0
	}
	parallel(12, func(int) {
		for running() {
			who, tr := agents[rand.IntN(len(agents))], pick()
			switch rand.IntN(10) {
			case 0, 1:
				got, _, err := svc.CreateTransfer(e.ctx, who, randomTransfer())
				note("create", err, got)
			case 2, 3:
				batch := make([]domain.CreateTransfer, 2+rand.IntN(3))
				for i := range batch {
					batch[i] = randomTransfer()
				}
				got, err := svc.CreateBatch(e.ctx, who, batch)
				note("batch", err, got...)
			case 4:
				_, err := svc.CaptureTransfer(e.ctx, who, tr.ID, domain.CaptureTransfer{
					Reference: store.NewID("cap"), Legs: someLegs(tr), KeepOpen: rand.IntN(2) == 0})
				note("capture", err)
			case 5:
				_, err := svc.ReleaseTransfer(e.ctx, who, tr.ID)
				note("release", err)
			case 6:
				got, _, err := svc.ReverseTransfer(e.ctx, who, tr.ID, domain.ReverseTransfer{Reference: store.NewID("rev"), Legs: someLegs(tr)})
				note("reverse", err, got)
			case 7, 8:
				if tr.ApprovalID != "" {
					approve := rand.IntN(3) > 0
					_, err := engine.DecideApproval(e.ctx, boss, tr.ApprovalID, domain.DecideApproval{Approve: approve})
					note(map[bool]string{true: "approve", false: "reject"}[approve], err)
				}
			case 9:
				n, err := svc.RunDue(e.ctx, 20)
				note(fmt.Sprintf("due(%t)", n > 0), err)
			}
		}
	})
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		t.Logf("%-40s %d", k, counts[k])
	}
	if ops := missing(); len(ops) > 0 {
		t.Errorf("no %v succeeded, so the mix did not exercise them", ops)
	}
	for problem, sql := range map[string]string{
		"budget use differs from charges": `
			SELECT u.principal_id || ' ' || u.asset || ' ' || u.window_kind FROM lf.policy_usage u
			LEFT JOIN lf.admission_charges c ON c.principal_id = u.principal_id AND c.asset = u.asset AND CASE u.window_kind
				WHEN 'hour' THEN c.hour_start = u.window_start WHEN 'day' THEN c.day_start = u.window_start ELSE true END
			GROUP BY u.principal_id, u.asset, u.window_kind, u.window_start, u.used HAVING u.used <> COALESCE(sum(c.amount - c.released), 0)`,
		"returned budget differs from released funds": `
			SELECT c.admission_id FROM lf.admission_charges c JOIN lf.transfers t ON t.admission_id = c.admission_id
			JOIN lf.transfer_legs l ON l.transfer_id = t.id AND l.asset = c.asset
			GROUP BY c.admission_id, c.principal_id, c.asset, c.released HAVING c.released <> sum(l.released)`,
		"approval disagrees with its transfer": `
			SELECT t.id FROM lf.transfers t JOIN lf.approvals a ON a.transfer_id = t.id
			WHERE (t.status = 'awaiting_approval') <> (a.status = 'pending')`,
		"overdrawn":           `SELECT id FROM lf.accounts WHERE floor IS NOT NULL AND posted_credits - posted_debits - held_debits < floor`,
		"nothing was charged": `SELECT 'no charges' WHERE NOT EXISTS (SELECT 1 FROM lf.admission_charges)`,
	} {
		rows, err := e.db.Pool.Query(e.ctx, sql)
		must(t, err)
		bad, err := pgx.CollectRows(rows, pgx.RowTo[string])
		must(t, err)
		if len(bad) > 0 {
			t.Errorf("%s: %v", problem, bad[:min(5, len(bad))])
		}
	}
}

// busySettler fails the way PostgreSQL reports a deadlock.
type busySettler struct{ *ledger.Service }

func (busySettler) SettleApproved(context.Context, pgx.Tx, domain.Transfer, domain.Actor) (domain.Transfer, error) {
	return domain.Transfer{}, &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
}

func TestDecisionUnderContentionIsUnavailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	engine := policy.New(e.db)
	svc := ledger.New(e.db, engine)
	engine.UseSettler(busySettler{svc})
	agent := storetest.Actor(t, e.db, e.ws, domain.PrincipalAgent, nil, domain.ScopeAll)
	boss := storetest.Actor(t, e.db, e.ws, domain.PrincipalHuman, nil, domain.ScopeApprovalsDecide)
	e.exec(`INSERT INTO lf.policies (principal_id, workspace_id, version, document, updated_by)
		VALUES ($1, $2, 1, '{"rules":[{"asset":"USD","approval_above":"1"}]}', 'test')`, agent.Principal.ID, e.ws)
	waiting, _, err := svc.CreateTransfer(e.ctx, agent, transfer(e.funded(5), e.account("0"), 5))
	must(t, err)
	_, err = engine.DecideApproval(e.ctx, boss, waiting.ApprovalID, domain.DecideApproval{Approve: true})
	if d := wantCode(t, err, domain.CodeUnavailable); d.Status != 503 {
		t.Errorf("status %d, want 503", d.Status)
	}
	wantStatus(t, e.get(waiting.ID), domain.StatusAwaitingApproval)
}
