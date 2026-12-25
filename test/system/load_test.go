package system

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// TestLoad measures throughput and latency over HTTP, then checks the books.
// LF_LOAD_SECONDS sets the length of each scenario (default 5).
func TestLoad(t *testing.T) {
	seconds := 5
	if v, err := strconv.Atoi(os.Getenv("LF_LOAD_SECONDS")); err == nil && v > 0 {
		seconds = v
	}
	s := newServer(t)
	w := newWorld(s)
	policy := obj{"rules": []obj{{"asset": "USD", "max_transfer": "1000", "daily_limit": "900000000000"}}}

	const workers = 32
	type lane struct {
		c        caller
		from, to string
	}
	lanes := make([]lane, workers)
	for i := range lanes {
		c, _ := w.agent("", policy)
		lanes[i] = lane{c: c, from: w.account(fmt.Sprintf("from %d", i), false), to: w.account(fmt.Sprintf("to %d", i), false)}
		w.fund(lanes[i].from, "1000000000", fmt.Sprintf("seed-%d", i))
	}
	hot := lanes[0]

	for _, sc := range []struct {
		name string
		pick func(i int) lane
	}{
		{"independent accounts and agents", func(i int) lane { return lanes[i] }},
		{"one hot account pair, separate agents", func(i int) lane { return lane{c: lanes[i].c, from: hot.from, to: hot.to} }},
	} {
		var mu sync.Mutex
		var all []time.Duration
		var failures int
		var wg sync.WaitGroup
		begin := time.Now()
		end := begin.Add(time.Duration(seconds) * time.Second)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				l := sc.pick(i)
				var mine []time.Duration
				bad := 0
				for n := 0; time.Now().Before(end); n++ {
					start := time.Now()
					r, err := l.c.do("POST", "/v2/transfers", obj{
						"reference": fmt.Sprintf("%s-%d-%d", sc.name[:3], i, n), "source": l.from,
						"destination": l.to, "asset": "USD", "amount": "1",
					})
					if err != nil || r.status != 201 {
						bad++
						continue
					}
					mine = append(mine, time.Since(start))
				}
				mu.Lock()
				all, failures = append(all, mine...), failures+bad
				mu.Unlock()
			}()
		}
		wg.Wait()
		took := time.Since(begin).Seconds()
		if failures > 0 || len(all) == 0 {
			t.Fatalf("%s: %d requests failed, %d succeeded", sc.name, failures, len(all))
		}
		slices.Sort(all)
		at := func(p float64) time.Duration {
			return all[min(len(all)-1, int(p*float64(len(all))))].Round(100 * time.Microsecond)
		}
		t.Logf("%s: %.0f transfers/s, p50 %s, p95 %s, p99 %s, max %s (%d workers, %d transfers)",
			sc.name, float64(len(all))/took, at(.50), at(.95), at(.99), at(1), workers, len(all))
	}
	w.verify()
}
