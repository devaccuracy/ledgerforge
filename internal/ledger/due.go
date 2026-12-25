package ledger

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const (
	systemActor     = "system"
	defaultDueLimit = 100
	// headOfQueue is how many transfers of each workspace the first page considers.
	headOfQueue = 4
	// maxFailures ends a workspace's turn. Below it, the transfers behind a broken one still run.
	maxFailures = 5
	// maxTurn ends a pass that spends its time waiting for locks. It is well under the idle
	// timeout of lockDue, whose transaction does nothing in the meantime.
	maxTurn = 30 * time.Second
	// limitLockWait turns waiting for a stuck lock into a failure like any other. It is longer
	// than PostgreSQL takes to detect a deadlock, which is retried instead.
	limitLockWait = `SET LOCAL lock_timeout = '5s'`
)

// lockDue makes one worker at a time run due work. PostgreSQL drops the lock with the
// transaction, so a killed worker frees it at once, and a host that vanished without closing
// its connection does so after the idle timeout.
const lockDue = `SELECT pg_try_advisory_xact_lock(hashtextextended('lf_due', 0)),
	set_config('idle_in_transaction_session_timeout', '2min', true)`

// findExpired and findScheduled read the first $2 due transfers of every workspace and return
// the oldest of each, then the second oldest of each, and so on, up to $3. So their cost does
// not depend on the backlog, and a workspace with a long one cannot hold up the others. Each
// round starts after workspace $6, the last one served. They leave out the workspaces in $4
// and the transfers in $5.
const (
	findExpired = findHead + `
		(SELECT t.id, COALESCE(t.next_attempt_at, t.expires_at) AS due FROM lf.transfers t
			WHERE t.workspace_id = w.id AND t.status IN ('held', 'awaiting_approval')
				AND COALESCE(t.next_attempt_at, t.expires_at) <= $1 AND t.expires_at <= $1 AND t.id <> ALL($5)
			ORDER BY COALESCE(t.next_attempt_at, t.expires_at) LIMIT $2)
		UNION ALL
		(SELECT t.id, a.expires_at FROM lf.approvals a JOIN lf.transfers t ON t.id = a.transfer_id
			WHERE a.workspace_id = w.id AND a.status = 'pending' AND a.expires_at <= $1
				AND t.status = 'awaiting_approval' AND COALESCE(t.next_attempt_at, a.expires_at) <= $1 AND t.id <> ALL($5)
			ORDER BY a.expires_at LIMIT $2)` + findTail
	findScheduled = findHead + `
		SELECT t.id, COALESCE(t.next_attempt_at, t.execute_at) AS due FROM lf.transfers t
			WHERE t.workspace_id = w.id AND t.status = 'scheduled'
				AND COALESCE(t.next_attempt_at, t.execute_at) <= $1 AND t.id <> ALL($5)
			ORDER BY COALESCE(t.next_attempt_at, t.execute_at) LIMIT $2` + findTail

	findHead = `SELECT workspace_id, id FROM (
		SELECT w.id AS workspace_id, d.id, row_number() OVER (PARTITION BY w.id ORDER BY min(d.due), d.id) AS round
		FROM lf.workspaces w CROSS JOIN LATERAL (`
	findTail = `) d
		WHERE w.id <> ALL($4)
		GROUP BY w.id, d.id
	) work ORDER BY round, workspace_id <= $6, workspace_id LIMIT $3`
)

// claimDue locks a transfer only if it is still due and nobody else is changing it.
const claimDue = `SELECT t.id FROM lf.transfers t LEFT JOIN lf.approvals a ON a.transfer_id = t.id
	WHERE t.workspace_id = $1 AND t.id = $2 AND (t.next_attempt_at IS NULL OR t.next_attempt_at <= $3) AND (
		(t.status = 'scheduled' AND t.execute_at <= $3)
		OR (t.status IN ('held', 'awaiting_approval') AND t.expires_at <= $3)
		OR (t.status = 'awaiting_approval' AND a.status = 'pending' AND a.expires_at <= $3))
	FOR UPDATE OF t SKIP LOCKED`

type dueTransfer struct{ workspaceID, transferID string }

// dueQueue is one kind of due work, with the workspace it served last.
type dueQueue struct {
	find string
	last string
}

// RunDue handles each transfer in its own transaction, and returns 0 while another worker is
// running it. Expiries go first, because they return reserved money, but leave a quarter of the
// limit to scheduled transfers. A malfunction (not a refusal, which is a result) puts the
// transfer off with a growing delay.
func (s *Service) RunDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = defaultDueLimit
	}
	if !s.dueMu.TryLock() {
		return 0, nil
	}
	defer s.dueMu.Unlock()
	advanced := 0
	err := s.db.InSystem(ctx, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, lockDue).Scan(&locked, nil); err != nil || !locked {
			return err
		}
		r := dueRun{Service: s, tx: tx, failures: map[string]int{}, skip: []string{}, passed: []string{}}
		defer func() {
			r.report(ctx)
			advanced += r.advanced
		}()
		if err := r.work(ctx, &s.expired, limit-limit/4); err != nil {
			return err
		}
		return r.work(ctx, &s.scheduled, limit-r.advanced)
	})
	return advanced, err
}

// dueRun is the state of one RunDue.
type dueRun struct {
	*Service
	tx       pgx.Tx
	advanced int
	failures map[string]int // by workspace
	skip     []string       // workspaces whose turn is over
	passed   []string       // transfers that someone else is changing; the next run sees the result

	failed  int
	example dueTransfer
	cause   error
}

func (r *dueRun) report(ctx context.Context) {
	if r.failed > 0 {
		r.Logger.ErrorContext(ctx, "due transfers failed and will be retried", "failed", r.failed,
			"example_transfer_id", r.example.transferID, "example_workspace_id", r.example.workspaceID, "example_error", r.cause.Error())
	}
}

// work advances up to limit transfers of one queue.
func (r *dueRun) work(ctx context.Context, q *dueQueue, limit int) error {
	start, done := time.Now(), 0
	for head := headOfQueue; done < limit; head = min(2*head, max(limit, headOfQueue)) {
		due, err := r.find(ctx, q, head, limit)
		if err != nil {
			return fmt.Errorf("find due transfers: %w", err)
		}
		if len(due) == 0 {
			return nil
		}
		for _, d := range due {
			if slices.Contains(r.skip, d.workspaceID) {
				continue
			}
			if done == limit || time.Since(start) > maxTurn {
				return nil
			}
			q.last = d.workspaceID
			ok, err := r.runOne(ctx, d.workspaceID, d.transferID)
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case err != nil:
				r.fail(ctx, d, err)
			case ok:
				done++
				r.advanced++
			default:
				r.passed = append(r.passed, d.transferID)
			}
		}
	}
	return nil
}

func (r *dueRun) find(ctx context.Context, q *dueQueue, head, limit int) ([]dueTransfer, error) {
	rows, err := r.tx.Query(ctx, q.find, store.Now(), head, limit, r.skip, r.passed, q.last)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (d dueTransfer, err error) {
		err = row.Scan(&d.workspaceID, &d.transferID)
		return d, err
	})
}

// fail puts a transfer off. A stuck lock ends its workspace's turn at once, because the next
// transfer would probably wait for it too.
func (r *dueRun) fail(ctx context.Context, d dueTransfer, cause error) {
	if err := r.putOff(ctx, d); err != nil {
		cause = fmt.Errorf("%w; putting it off failed too: %w", cause, err)
		r.passed = append(r.passed, d.transferID)
	}
	if r.failed++; r.failed == 1 {
		r.example, r.cause = d, cause
	}
	r.failures[d.workspaceID]++
	if r.failures[d.workspaceID] >= maxFailures || isLockTimeout(cause) {
		r.skip = append(r.skip, d.workspaceID)
	}
}

func isLockTimeout(err error) bool {
	pg, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pg.Code == "55P03"
}

// putOff delays the next attempt by 2, 4, 8 seconds and so on, up to 10 minutes.
func (s *Service) putOff(ctx context.Context, d dueTransfer) error {
	return s.write(ctx, d.workspaceID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, limitLockWait); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE lf.transfers SET failed_attempts = failed_attempts + 1,
				next_attempt_at = $3::timestamptz + LEAST(600, 2 ^ LEAST(failed_attempts + 1, 10)) * interval '1 second'
			WHERE workspace_id = $1 AND id = $2 AND status IN ('scheduled', 'held', 'awaiting_approval')`,
			d.workspaceID, d.transferID, store.Now())
		return err
	})
}

// runOne advances one transfer. A panic rolls its transaction back and becomes an error, so one
// transfer cannot stop the others.
func (s *Service) runOne(ctx context.Context, workspaceID, id string) (done bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			s.Logger.ErrorContext(ctx, "a due transfer caused a panic", "transfer_id", id, "workspace_id", workspaceID,
				"panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			done, err = false, fmt.Errorf("panic: %v", p)
		}
	}()
	err = s.write(ctx, workspaceID, func(tx pgx.Tx) error {
		done = false
		now := store.Now()
		var batch pgx.Batch
		batch.Queue(limitLockWait)
		batch.Queue(claimDue, workspaceID, id, now).QueryRow(func(row pgx.Row) error { return row.Scan(nil) })
		err := tx.SendBatch(ctx, &batch).Close()
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		t, err := s.LockTransfer(ctx, tx, workspaceID, id)
		if err != nil {
			return err
		}
		if t.Status == domain.StatusScheduled {
			err = s.execute(ctx, tx, workspaceID, t, now)
		} else {
			_, err = s.abandon(ctx, tx, workspaceID, t, domain.StatusExpired, domain.ApprovalExpired, systemActor, now)
		}
		done = err == nil
		return err
	})
	return done && err == nil, err
}

// execute runs a scheduled transfer as its initiator. A refusal undoes the attempt through a
// savepoint, keeping the transfer's lock; the failed status and the recorded denial then
// commit together.
func (s *Service) execute(ctx context.Context, tx pgx.Tx, workspaceID string, t domain.Transfer, now time.Time) error {
	// Enough to name the initiator if its authority is gone.
	req := settleRequest(t, domain.Actor{WorkspaceID: workspaceID, Principal: domain.Principal{ID: t.InitiatedBy}}, now)
	attempt := t
	attempt.Legs = slices.Clone(t.Legs)
	refused := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
		if err := checkNotExpired(t, now); err != nil {
			return err
		}
		actor, err := s.admitter.Authority(ctx, savepoint, workspaceID, t.InitiatedBy)
		if err != nil {
			return refuse(req, err)
		}
		req.Actor = actor
		if err := actor.Require(domain.ScopeTransfersWrite); err != nil {
			return &refusal{request: req, denial: domain.AsError(err)}
		}
		legNos, err := legNumbers(ctx, savepoint, workspaceID, t)
		if err != nil {
			return err
		}
		return s.tryPerform(ctx, savepoint, actor, []*draft{{t: attempt, legNos: legNos, index: -1, stored: true}}, now)
	})
	if refused == nil {
		return nil
	}
	if !isClientError(refused) {
		return refused
	}
	t.FailureCode = string(domain.AsError(refused).Code)
	if _, err := s.settle(ctx, tx, workspaceID, t, settlement{status: domain.StatusFailed, actorID: t.InitiatedBy, at: now}, now); err != nil {
		return err
	}
	if r, ok := errors.AsType[*refusal](refused); ok {
		return s.admitter.RecordDenialTx(ctx, tx, r.request, r.denial)
	}
	return nil
}
