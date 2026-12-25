package system

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestCrashesLoseNothing runs agents against a server that is repeatedly killed with SIGKILL.
// Clients retry every request whose outcome they did not see, with the same reference.
// Afterwards every reference must exist exactly once, balances must equal what clients were
// told, the shared budget must equal what was spent, and the audit must be clean.
func TestCrashesLoseNothing(t *testing.T) {
	s := newServer(t)
	w := newWorld(s)
	wallet := w.account("wallet", false)
	w.fund(wallet, "1000000000", "seed")

	rule := obj{"rules": []obj{{"asset": "USD", "max_transfer": "5000", "lifetime_limit": "900000000"}}}
	_, parent := w.agent("", rule)
	const agents = 8
	callers := make([]caller, agents)
	for i := range callers {
		callers[i], _ = w.agent(parent, rule)
	}

	var stop atomic.Bool
	var posted, held, released, retried atomic.Int64
	var sum atomic.Int64
	var wg sync.WaitGroup

	// until retries a call until the server answers it.
	until := func(c caller, path string, in obj, ok ...int) response {
		for deadline := time.Now().Add(60 * time.Second); ; {
			r, err := c.do("POST", path, in)
			if err == nil && r.status < 500 {
				if !slices.Contains(ok, r.status) {
					t.Errorf("POST %s: unexpected %d %v", path, r.status, r.body)
				}
				return r
			}
			if time.Now().After(deadline) {
				t.Errorf("POST %s was not answered for 60 seconds (last: %d %v)", path, r.status, err)
				return response{}
			}
			retried.Add(1)
			time.Sleep(time.Duration(5+rand.IntN(20)) * time.Millisecond)
		}
	}

	for i, c := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; !stop.Load(); n++ {
				amount := int64(1 + rand.IntN(5000))
				in := obj{
					"reference": fmt.Sprintf("a%d-%d", i, n), "source": wallet, "destination": w.vendor,
					"asset": "USD", "amount": fmt.Sprint(amount), "intent": obj{"rationale": "crash test"},
				}
				if n%4 != 0 {
					until(c, "/v2/transfers", in, 200, 201)
					posted.Add(1)
					sum.Add(amount)
					continue
				}
				in["mode"] = "hold"
				id := until(c, "/v2/transfers", in, 200, 201).str("id")
				if id == "" {
					continue
				}
				held.Add(1)
				if n%8 == 0 {
					// A retried release finds the hold already gone, which is the outcome it wanted.
					until(c, "/v2/transfers/"+id+"/release", obj{}, 200, 409)
					released.Add(1)
				} else {
					until(c, "/v2/transfers/"+id+"/capture", obj{}, 200, 409)
					sum.Add(amount)
				}
			}
		}()
	}

	const kills = 12
	for range kills {
		time.Sleep(time.Duration(700+rand.IntN(1200)) * time.Millisecond)
		s.kill()
		s.start()
	}
	time.Sleep(time.Second)
	stop.Store(true)
	wg.Wait()
	t.Logf("%d kills, %d posted, %d holds (%d released), %d retries", kills, posted.Load(), held.Load(), released.Load(), retried.Load())
	if retried.Load() == 0 {
		t.Error("no request was interrupted, so this run proved nothing about crashes")
	}

	want := big.NewInt(sum.Load())
	if got := w.balance(w.vendor, "balance"); got.Cmp(want) != 0 {
		t.Errorf("vendor received %s, clients sent %s", got, want)
	}
	if got := w.balance(wallet, "held_debits"); got.Sign() != 0 {
		t.Errorf("%s is still held after every hold was finished", got)
	}
	left := new(big.Int).Sub(big.NewInt(1_000_000_000), want)
	if got := w.balance(wallet, "available"); got.Cmp(left) != 0 {
		t.Errorf("wallet has %s available, want %s", got, left)
	}
	if got := w.lifetimeUsed(parent); got != want.String() {
		t.Errorf("parent budget used is %s, want %s", got, want)
	}
	w.verify()
}

func (w world) lifetimeUsed(principal string) string {
	r := w.op.must("GET", "/v2/agents/"+principal+"/effective-policy", nil, 200)
	budgets, _ := r.body["budgets"].([]any)
	for _, b := range budgets {
		m, _ := b.(map[string]any)
		if m["window"] == "lifetime" && m["principal_id"] == principal {
			used, _ := m["used"].(string)
			return used
		}
	}
	return ""
}

// TestSharedBudgetIsExact lets many sibling agents race for one parent budget.
func TestSharedBudgetIsExact(t *testing.T) {
	s := newServer(t)
	w := newWorld(s)
	wallet := w.account("wallet", false)
	w.fund(wallet, "10000000", "seed")
	_, parent := w.agent("", obj{"rules": []obj{{"asset": "USD", "daily_limit": "100000"}}})

	var allowed, refused atomic.Int64
	var wg sync.WaitGroup
	for i := range 10 {
		c, _ := w.agent(parent, obj{"rules": []obj{{"asset": "USD", "daily_limit": "100000"}}})
		for j := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := range 10 {
					r, err := c.do("POST", "/v2/transfers", obj{
						"reference": fmt.Sprintf("b%d-%d-%d", i, j, n), "source": wallet,
						"destination": w.vendor, "asset": "USD", "amount": "700",
					})
					switch {
					case err != nil:
						t.Error(err)
					case r.status == 201:
						allowed.Add(1)
					case r.code() == "policy_daily_limit_exceeded":
						refused.Add(1)
					default:
						t.Errorf("unexpected %d %v", r.status, r.body)
					}
				}
			}()
		}
	}
	wg.Wait()
	// 142 x 700 = 99,400 fits in 100,000 and 143 does not.
	if allowed.Load() != 142 || refused.Load() != 400-142 {
		t.Errorf("allowed %d and refused %d, want 142 and 258", allowed.Load(), refused.Load())
	}
	if got := w.balance(w.vendor, "balance"); got.Int64() != 99_400 {
		t.Errorf("vendor received %s, want 99400", got)
	}
	w.verify()
}
