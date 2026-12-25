package main

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"
)

// job does up to limit units of work and returns how many it did.
type job struct {
	name  string
	limit int
	run   func(ctx context.Context, limit int) (int, error)
}

func (s services) jobs() []job {
	return []job{
		{"transfers", 100, s.ledger.RunDue},
		{"sealer", 1000, s.audit.Seal},
		{"webhooks", 50, s.webhooks.DeliverDue},
	}
}

const (
	pollEvery  = time.Second
	maxBackoff = time.Minute
	jobGrace   = 15 * time.Second
)

// runWorkers runs every job in its own loop until ctx ends. A batch that is already running
// may finish, for up to jobGrace, so that shutting down does not repeat webhook deliveries.
func runWorkers(ctx context.Context, log *slog.Logger, jobs []job) {
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stopGrace := context.AfterFunc(ctx, func() { time.AfterFunc(jobGrace, cancel) })
	defer stopGrace()
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Go(func() { loop(ctx, work, log, j, sleep) })
	}
	wg.Wait()
}

func loop(stop, work context.Context, log *slog.Logger, j job, sleep func(context.Context, time.Duration)) {
	failures := 0
	for stop.Err() == nil {
		n, err := runOnce(work, j)
		switch {
		case err != nil:
			if stop.Err() != nil {
				return
			}
			failures++
			wait := backoff(failures)
			log.Error("worker failed", "worker", j.name, "error", err.Error(), "failures", failures, "retry_in_ms", wait.Milliseconds())
			sleep(stop, wait)
		case n > 0:
			failures = 0 // there may be more; run again at once
		default:
			failures = 0
			sleep(stop, jitter(pollEvery))
		}
	}
}

func runOnce(ctx context.Context, j job) (n int, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return j.run(ctx, j.limit)
}

// backoff doubles from one second to maxBackoff.
func backoff(failures int) time.Duration {
	return jitter(min(maxBackoff, time.Second<<min(failures-1, 10)))
}

// jitter spreads d by a quarter either way, so many processes do not poll in step.
func jitter(d time.Duration) time.Duration {
	return d*3/4 + rand.N(d/2)
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
