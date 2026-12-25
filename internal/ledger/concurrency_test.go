package ledger_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// parallel runs fn n times at once.
func parallel(n int, fn func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() { <-start; fn(i) })
	}
	close(start)
	wg.Wait()
}

func TestConcurrentSameReference(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(1000), e.account("0")
	check := func(name string, attempt func() (domain.Transfer, bool, error)) domain.Transfer {
		t.Helper()
		var mu sync.Mutex
		ids, created := map[string]domain.Transfer{}, 0
		parallel(32, func(int) {
			got, replayed, err := attempt()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			ids[got.ID] = got
			if !replayed {
				created++
			}
		})
		if len(ids) != 1 || created != 1 {
			t.Fatalf("%s: %d transfers, %d reported as new", name, len(ids), created)
		}
		for _, got := range ids {
			return got
		}
		return domain.Transfer{}
	}
	create := func(in domain.CreateTransfer) func() (domain.Transfer, bool, error) {
		return func() (domain.Transfer, bool, error) { return e.svc.CreateTransfer(e.ctx, e.actor, in) }
	}
	check("unbounded", create(transfer(e.account(""), dst, 5)))
	// The winner spends everything, so losers would be refused if they did not notice it.
	all := check("exact funds", create(transfer(src, dst, 1000)))
	later := transfer(src, dst, 5)
	later.ExecuteAt = in(time.Hour)
	check("scheduled", create(later))
	check("reversal", func() (domain.Transfer, bool, error) {
		return e.svc.ReverseTransfer(e.ctx, e.actor, all.ID, domain.ReverseTransfer{Reference: "undo"})
	})
	// Batches do not report a replay, so only the result is compared.
	batch := []domain.CreateTransfer{transfer(src, dst, 600), transfer(src, dst, 400)}
	var results sync.Map
	parallel(32, func(int) {
		out, err := e.svc.CreateBatch(e.ctx, e.actor, batch)
		if err != nil {
			t.Errorf("batch: %v", err)
			return
		}
		results.Store(out[0].ID+out[1].ID, true)
	})
	n := 0
	results.Range(func(any, any) bool { n++; return true })
	if n != 1 {
		t.Errorf("batch: %d different results", n)
	}
}

func TestConcurrentLimits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(100), e.account("0")
	count := func(want int64, code domain.Code, attempt func() error) {
		t.Helper()
		var ok atomic.Int64
		parallel(32, func(int) {
			if err := attempt(); err == nil {
				ok.Add(1)
			} else if !domain.IsCode(err, code) {
				t.Errorf("got %v, want %s", err, code)
			}
		})
		if ok.Load() != want {
			t.Errorf("%s: %d succeeded, want %d", code, ok.Load(), want)
		}
	}
	count(14, domain.CodeInsufficientFunds, func() error { return third(e.svc.CreateTransfer(e.ctx, e.actor, transfer(src, dst, 7))) })
	h := e.create(hold(dst, src, 90))
	count(12, domain.CodeCaptureExceedsHold, func() error { return second(e.capture(h.ID, true, leg(0, 7))) })
	_, err := e.capture(h.ID, false)
	must(t, err)
	count(12, domain.CodeReversalExceedsPosted, func() error { return second(e.reverse(h.ID, leg(0, 7))) })
}

func TestConcurrentWorkers(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	src, dst := e.funded(1000), e.account("0")
	for i := range 40 {
		req := transfer(src, dst, 10)
		if i%2 == 0 {
			req.Mode, req.ExpiresAt = domain.ModeHold, in(200*time.Millisecond)
		} else {
			req.ExecuteAt = in(200 * time.Millisecond)
		}
		e.create(req)
	}
	time.Sleep(250 * time.Millisecond)
	var total atomic.Int64
	parallel(8, func(int) {
		n, err := e.svc.RunDue(e.ctx, 100)
		if err != nil {
			t.Error(err)
		}
		total.Add(int64(n))
	})
	if total.Load() != 40 {
		t.Errorf("workers advanced %d transfers, want 40", total.Load())
	}
	e.balances(src, "800", "800", "0")
}

// TestConcurrentMix throws every operation at a few accounts at once. newEnv then checks that
// the counters equal the replayed entries.
func TestConcurrentMix(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	accounts := make([]string, 4)
	for i := range accounts {
		accounts[i] = e.funded(500)
	}
	expected := map[domain.Code]bool{
		domain.CodeInsufficientFunds: true, domain.CodeInvalidState: true,
		domain.CodeCaptureExceedsHold: true, domain.CodeReversalExceedsPosted: true,
	}
	e.fake.set(func(r domain.AdmissionRequest) domain.PolicyOutcome {
		if r.Legs[0].Amount.Cmp(domain.NewAmount(70)) > 0 {
			return domain.PolicyOutcome{Decision: domain.DecisionApprovalRequired}
		}
		return domain.PolicyOutcome{Decision: domain.DecisionAllowed}
	})
	var mu sync.Mutex
	var known []string
	remember := func(id string) { mu.Lock(); known = append(known, id); mu.Unlock() }
	pick := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(known) == 0 {
			return "trf_none"
		}
		return known[rand.IntN(len(known))]
	}
	names := [8]string{"post", "post", "hold", "hold", "capture", "release", "reverse", "decide or batch"}
	var done [8]atomic.Int64
	var refused atomic.Int64
	ctx, cancel := context.WithTimeout(e.ctx, 60*time.Second)
	defer cancel()
	parallel(48, func(int) {
		for range 40 {
			i := rand.IntN(len(accounts))
			src, dst := accounts[i], accounts[(i+1+rand.IntN(len(accounts)-1))%len(accounts)]
			amount := int64(1 + rand.IntN(80))
			var got domain.Transfer
			var err error
			op := rand.IntN(len(names))
			switch op {
			case 0, 1:
				got, _, err = e.svc.CreateTransfer(ctx, e.actor, transfer(src, dst, amount))
			case 2, 3:
				got, _, err = e.svc.CreateTransfer(ctx, e.actor, hold(src, dst, amount))
			case 4:
				_, err = e.svc.CaptureTransfer(ctx, e.actor, pick(), domain.CaptureTransfer{Legs: []domain.LegAmount{leg(0, amount/2+1)}, KeepOpen: rand.IntN(2) == 0, Reference: store.NewID("cap")})
			case 5:
				_, err = e.svc.ReleaseTransfer(ctx, e.actor, pick())
			case 6:
				got, _, err = e.svc.ReverseTransfer(ctx, e.actor, pick(), domain.ReverseTransfer{Reference: store.NewID("rev"), Legs: []domain.LegAmount{leg(0, amount/3+1)}})
			case 7:
				if rand.IntN(2) == 0 {
					_, err = e.decide(pick(), rand.IntN(2) == 0)
				} else {
					_, err = e.svc.CreateBatch(ctx, e.actor, []domain.CreateTransfer{transfer(src, dst, 3), hold(dst, src, 2)})
				}
			}
			if got.ID != "" {
				remember(got.ID)
			}
			code := domain.AsError(err)
			switch {
			case err == nil:
				done[op].Add(1)
			case expected[code.Code], code.Code == domain.CodePolicyApprovalPending, code.Code == domain.CodeNotFound:
				refused.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
				return
			}
		}
	})
	for op, name := range names {
		n := done[op].Load()
		t.Logf("%s: %d succeeded", name, n)
		if n == 0 {
			t.Errorf("no %s succeeded, so the mix did not exercise it", name)
		}
	}
	t.Logf("%d operations were refused", refused.Load())
	total := domain.Amount{}
	for _, id := range accounts {
		a, err := e.svc.GetAccount(e.ctx, e.actor, id)
		must(t, err)
		total = total.Add(a.Balances.Balance)
		if a.Balances.Available.Sign() < 0 {
			t.Errorf("account %s was overdrawn: %s", id, a.Balances.Available)
		}
	}
	if total.String() != "2000" {
		t.Errorf("the accounts hold %s together, want 2000", total)
	}
}

func BenchmarkTransfer(b *testing.B) {
	for _, hot := range []bool{false, true} {
		for _, workers := range []int{1, 16} {
			name := "distinct"
			if hot {
				name = "hot"
			}
			b.Run(fmt.Sprintf("%s/clients=%d", name, workers), func(b *testing.B) {
				e := newEnv(b)
				e.fake.noRows = true
				type pair struct{ src, dst string }
				pairs := make([]pair, workers)
				for i := range pairs {
					pairs[i] = pair{e.account(""), e.account("0")}
					if hot {
						pairs[i].src = pairs[0].src
					}
				}
				var next atomic.Int64
				b.ResetTimer()
				parallel(workers, func(i int) {
					for next.Add(1) <= int64(b.N) {
						if _, _, err := e.svc.CreateTransfer(e.ctx, e.actor, transfer(pairs[i].src, pairs[i].dst, 1)); err != nil {
							b.Error(err)
							return
						}
					}
				})
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "transfers/s")
			})
		}
	}
}
