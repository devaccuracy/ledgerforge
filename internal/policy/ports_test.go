package policy

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func (f *fixture) tx(fn func(tx pgx.Tx) error) error { return f.db.InWorkspace(f.ctx, f.ws, fn) }

func TestAuthorityIsWhatAPrincipalHoldsNow(t *testing.T) {
	f := setup(t)
	root := f.actor(domain.PrincipalService, nil, domain.ScopeAll, domain.ScopeAgentsManage)
	child := f.actor(domain.PrincipalService, &root, domain.ScopeTransfersWrite, domain.ScopeAgentsManage)
	agent := f.agent(nil, domain.ScopeTransfersWrite, domain.ScopeAgentsManage, domain.ScopeApprovalsDecide)
	get := func(a domain.Actor) (out domain.Actor, err error) {
		err = f.tx(func(tx pgx.Tx) error { out, err = f.s.Authority(f.ctx, tx, f.ws, a.Principal.ID); return err })
		return out, err
	}
	a, err := get(child)
	f.must(err)
	if a.WorkspaceID != f.ws || a.Operator || a.Principal.ID != child.Principal.ID || !a.Can(domain.ScopeTransfersWrite) || !a.Can(domain.ScopeAgentsManage) {
		t.Errorf("authority %+v", a)
	}
	a, err = get(agent)
	f.must(err)
	if !slices.Equal(a.Principal.Scopes, []string{domain.ScopeTransfersWrite}) {
		t.Errorf("an agent holds %v", a.Principal.Scopes)
	}
	_, err = f.db.Pool.Exec(f.ctx, `UPDATE lf.principals SET scopes = '{ledger:read}' WHERE id = $1`, root.Principal.ID)
	f.must(err)
	a, err = get(child)
	f.must(err)
	if a.Can(domain.ScopeTransfersWrite) {
		t.Errorf("a child kept %v after its parent lost them", a.Principal.Scopes)
	}
	_, err = f.s.FreezePrincipal(f.ctx, f.op, root.Principal.ID, "")
	f.must(err)
	_, err = get(child) // Admit reports a freeze
	f.must(err)
	_, err = f.db.Pool.Exec(f.ctx, `UPDATE lf.principals SET status = 'revoked' WHERE id = $1`, root.Principal.ID)
	f.must(err)
	_, err = get(child)
	if e := f.code(err, domain.CodePolicyDenied); e.Details["principal_id"] != root.Principal.ID || e.Details["rule"] != "revoked" {
		t.Errorf("details %v", e.Details)
	}
	_, err = get(domain.Actor{Principal: domain.Principal{ID: "prn_missing"}})
	f.code(err, domain.CodeNotFound)
}

// Batches name the same budgets in different orders, for different principals and windows,
// while policies change and principals are frozen.
func TestBatchesDoNotDeadlock(t *testing.T) {
	f := setup(t)
	root := f.agent(nil)
	kids := []domain.Actor{f.agent(&root), f.agent(&root)}
	doc := domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD"}, {Asset: "EUR"}}}
	f.policy(root, doc)
	eur := []string{storetest.Account(t, f.db, f.ws, "EUR", ""), storetest.Account(t, f.db, f.ws, "EUR", "")}
	start := store.Now()
	var admitted, refused atomic.Int64
	var wg sync.WaitGroup
	for w := range 12 {
		wg.Go(func() {
			for i := range 12 {
				inUSD, inEUR := f.request(kids[w%2], 1), f.request(kids[(w+i)%2], 1)
				inEUR.Legs = []domain.Leg{{Source: eur[0], Destination: eur[1], Asset: "EUR", Amount: domain.NewAmount(1)}}
				inUSD.Now, inEUR.Now = start, start
				both := f.request(kids[(w+1)%2], 1)
				both.Now = start.AddDate(0, 0, (w+i)%3-1)
				both.Legs = append(both.Legs, inEUR.Legs...)
				reqs := [][]domain.AdmissionRequest{{inUSD, inEUR, both}, {inEUR, both, inUSD}, {both, inEUR}}[(w+i)%3]
				err := f.tx(func(tx pgx.Tx) error {
					if err := f.s.LockBudgets(f.ctx, tx, reqs); err != nil {
						return err
					}
					for _, req := range reqs {
						if _, err := f.s.Admit(f.ctx, tx, req); err != nil {
							return err
						}
					}
					return nil
				})
				if err == nil {
					admitted.Add(int64(len(reqs)))
				} else if domain.IsCode(err, domain.CodePolicyFrozen) {
					refused.Add(1)
				} else {
					t.Errorf("unexpected: %v", err)
				}
			}
		})
	}
	for _, change := range []func() error{
		func() error { _, err := f.s.PutPolicy(f.ctx, f.op, root.Principal.ID, doc, nil); return err },
		func() error {
			if _, err := f.s.FreezePrincipal(f.ctx, f.op, kids[0].Principal.ID, ""); err != nil {
				return err
			}
			_, err := f.s.UnfreezePrincipal(f.ctx, f.op, kids[0].Principal.ID)
			return err
		},
	} {
		wg.Go(func() {
			for range 15 {
				if err := change(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	f.noDeadlocks()
	if n := f.count(`SELECT count(*) FROM lf.admissions`); n != admitted.Load() || n == 0 {
		t.Errorf("%d admissions stored, %d reported", n, admitted.Load())
	}
	if n := f.count(`SELECT sum(transfers) FROM lf.policy_usage WHERE principal_id = $1 AND window_kind = 'lifetime'`, root.Principal.ID); n < admitted.Load() {
		t.Errorf("%d charges for %d admissions", n, admitted.Load())
	}
	t.Logf("%d admitted, %d batches refused by a freeze", admitted.Load(), refused.Load())
}

func TestLockBudgetsTakesEveryLockAdmitNeeds(t *testing.T) {
	f := setup(t)
	a, free := f.agent(nil), f.actor(domain.PrincipalService, nil)
	f.policy(a, usd(nil))
	bare := f.request(f.op, 1) // Admit refuses it; locking has nothing to do for it
	reqs := []domain.AdmissionRequest{f.request(a, 1), f.request(free, 1), f.request(a, 2), bare}
	const locks = `SELECT count(*) FROM pg_locks WHERE pid = pg_backend_pid() AND locktype = 'advisory'`
	f.must(f.tx(func(tx pgx.Tx) error {
		if err := f.s.LockBudgets(f.ctx, tx, nil); err != nil {
			return err
		}
		if err := f.s.LockBudgets(f.ctx, tx, reqs); err != nil {
			return err
		}
		var before, after, rows int
		if err := tx.QueryRow(f.ctx, `SELECT (`+locks+`), (SELECT count(*) FROM lf.policy_usage)`).Scan(&before, &rows); err != nil {
			return err
		}
		for _, req := range reqs[:3] {
			if _, err := f.s.Admit(f.ctx, tx, req); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(f.ctx, locks).Scan(&after); err != nil {
			return err
		}
		if before != 3 || after != before || rows != 3 { // workspace and two principals; three windows
			t.Errorf("%d gates before, %d after, %d budget rows", before, after, rows)
		}
		return nil
	}))
	f.wantUsed(a, "day", reqs[0].Now, "3/2")
}

func TestRecordDenialTxLivesWithItsTransaction(t *testing.T) {
	f := setup(t)
	a := f.agent(nil)
	denial := domain.Denied(domain.CodePolicyDenied, "no").With("policy_version", int64(3))
	count := func() [2]int64 {
		return [2]int64{f.count(`SELECT count(*) FROM lf.admissions`), f.count(`SELECT count(*) FROM lf.events WHERE type = 'policy.denied'`)}
	}
	boom := errors.New("boom")
	record := func(actor domain.Actor, result error) error {
		return f.tx(func(tx pgx.Tx) error {
			if err := f.s.RecordDenialTx(f.ctx, tx, f.request(actor, 1), denial); err != nil {
				return err
			}
			return result
		})
	}
	if err := record(a, boom); !errors.Is(err, boom) || count() != [2]int64{} {
		t.Errorf("%v left %v behind", err, count())
	}
	f.must(record(a, nil))
	if count() != [2]int64{1, 1} {
		t.Errorf("recorded %v", count())
	}
	f.must(record(f.op, nil))
	f.must(f.s.RecordDenial(f.ctx, f.request(f.op, 1), denial))
	if count() != [2]int64{1, 3} || f.count(`SELECT count(*) FROM lf.events WHERE subject_id = 'operator'`) != 2 {
		t.Errorf("a bare operator recorded %v", count())
	}
	if v := f.count(`SELECT policy_version FROM lf.admissions`); v != 3 {
		t.Errorf("policy version %d", v)
	}
}

func TestAgentsSettleOnlyTheirOwnTransfers(t *testing.T) {
	f := setup(t)
	parent := f.agent(nil)
	agent := f.agent(&parent)
	child := f.agent(&agent)
	sibling := f.agent(&parent)
	helper := f.actor(domain.PrincipalService, &agent) // an agent cannot settle through a service it made
	service := f.actor(domain.PrincipalService, nil)
	f.policy(parent, usd(nil))
	held, _, err := f.submit(f.request(agent, 5), domain.ModeHold)
	f.must(err)
	theirs, _, err := f.submit(f.request(service, 5), domain.ModeHold)
	f.must(err)
	both := func(tr domain.Transfer, a domain.Actor) [2]error {
		return [2]error{
			f.tx(func(tx pgx.Tx) error { return f.s.CheckRelease(f.ctx, tx, tr, a) }),
			f.tx(func(tx pgx.Tx) error { return f.s.CheckSettle(f.ctx, tx, tr, a) }),
		}
	}
	for _, a := range []domain.Actor{agent, parent, helper, service, f.op} {
		for _, err := range both(held, a) {
			f.must(err)
		}
	}
	for _, tt := range []struct {
		tr domain.Transfer
		a  domain.Actor
		by string
	}{{held, child, child.Principal.ID}, {held, sibling, sibling.Principal.ID}, {theirs, agent, agent.Principal.ID}, {theirs, helper, agent.Principal.ID}} {
		for _, err := range both(tt.tr, tt.a) {
			if e := f.code(err, domain.CodePolicyDenied); e.Details["principal_id"] != tt.by || e.Details["rule"] != "own_transfers" {
				t.Errorf("details %v", e.Details)
			}
		}
	}
	_, err = f.s.FreezePrincipal(f.ctx, f.op, parent.Principal.ID, "")
	f.must(err)
	_, err = f.s.HaltWorkspace(f.ctx, f.op, "")
	f.must(err)
	f.must(f.tx(func(tx pgx.Tx) error { return f.s.CheckRelease(f.ctx, tx, held, agent) }))
}
