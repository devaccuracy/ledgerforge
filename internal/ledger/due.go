package ledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const (
	systemActor     = "system"
	defaultDueLimit = 100
	// headOfQueue is how many transfers of each workspace the first page considers.
	headOfQueue = 4
)

// lockDue makes one worker at a time run due work. PostgreSQL drops the lock with the
// transaction, so a killed worker frees it at once, and a host that vanished without closing
// its connection does so after the idle timeout.
const lockDue = `SELECT pg_try_advisory_xact_lock(hashtextextended('lf_due', 0)),
	set_config('idle_in_transaction_session_timeout', '2min', true)`

// findDue reads the first $2 due transfers of every workspace and returns the oldest of each,
// then the second oldest of each, and so on, up to $3. So its cost does not depend on the
// backlog, and a workspace with a long one cannot hold up the others. It leaves out the
// workspaces in $4 and the transfers in $5.
const findDue = `
	SELECT workspace_id, id FROM (
		SELECT w.id AS workspace_id, d.id, min(d.due) AS due, row_number() OVER (PARTITION BY w.id ORDER BY min(d.due), d.id) AS round
		FROM lf.workspaces w CROSS JOIN LATERAL (
			(SELECT t.id, COALESCE(t.next_attempt_at, t.execute_at) AS due FROM lf.transfers t
				WHERE t.workspace_id = w.id AND t.status = 'scheduled'
					AND COALESCE(t.next_attempt_at, t.execute_at) <= $1 AND t.id <> ALL($5)
				ORDER BY COALESCE(t.next_attempt_at, t.execute_at) LIMIT $2)
			UNION ALL
			(SELECT t.id, COALESCE(t.next_attempt_at, t.expires_at) FROM lf.transfers t
				WHERE t.workspace_id = w.id AND t.status IN ('held', 'awaiting_approval')
					AND COALESCE(t.next_attempt_at, t.expires_at) <= $1 AND t.expires_at <= $1 AND t.id <> ALL($5)
				ORDER BY COALESCE(t.next_attempt_at, t.expires_at) LIMIT $2)
			UNION ALL
			(SELECT t.id, a.expires_at FROM lf.approvals a JOIN lf.transfers t ON t.id = a.transfer_id
				WHERE a.workspace_id = w.id AND a.status = 'pending' AND a.expires_at <= $1
					AND t.status = 'awaiting_approval' AND COALESCE(t.next_attempt_at, a.expires_at) <= $1 AND t.id <> ALL($5)
				ORDER BY a.expires_at LIMIT $2)
		) d
		WHERE w.id <> ALL($4)
		GROUP BY w.id, d.id
	) work ORDER BY round, due, id LIMIT $3`

// claimDue locks a transfer only if it is still due and nobody else is changing it.
const claimDue = `SELECT t.id FROM lf.transfers t LEFT JOIN lf.approvals a ON a.transfer_id = t.id
	WHERE t.workspace_id = $1 AND t.id = $2 AND (t.next_attempt_at IS NULL OR t.next_attempt_at <= $3) AND (
		(t.status = 'scheduled' AND t.execute_at <= $3)
		OR (t.status IN ('held', 'awaiting_approval') AND t.expires_at <= $3)
		OR (t.status = 'awaiting_approval' AND a.status = 'pending' AND a.expires_at <= $3))
	FOR UPDATE OF t SKIP LOCKED`

type dueTransfer struct{ workspaceID, transferID string }

// RunDue handles each transfer in its own transaction, and returns 0 while another worker is
// running it. A malfunction (not a refusal, which is a result) puts the transfer off with a
// growing delay and leaves its workspace alone for the rest of the run, because the cause is
// usually shared.
func (s *Service) RunDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = defaultDueLimit
	}
	advanced := 0
	err := s.db.InSystem(ctx, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, lockDue).Scan(&locked, nil); err != nil || !locked {
			return err
		}
		return s.runDue(ctx, tx, limit, &advanced)
	})
	return advanced, err
}

func (s *Service) runDue(ctx context.Context, tx pgx.Tx, limit int, advanced *int) error {
	broken, passed := []string{}, []string{}
	var example dueTransfer
	var cause error
	defer func() {
		if len(broken) > 0 {
			s.Logger.ErrorContext(ctx, "due transfers failed and will be retried", "failed", len(broken),
				"example_transfer_id", example.transferID, "example_workspace_id", example.workspaceID, "example_error", cause.Error())
		}
	}()
	for head := headOfQueue; ; head = min(2*head, limit) {
		due, err := findDueTransfers(ctx, tx, head, limit, broken, passed)
		if err != nil {
			return fmt.Errorf("find due transfers: %w", err)
		}
		if len(due) == 0 {
			return nil
		}
		for _, d := range due {
			if slices.Contains(broken, d.workspaceID) {
				continue
			}
			done, err := s.runOne(ctx, d.workspaceID, d.transferID)
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case err != nil:
				if len(broken) == 0 {
					example, cause = d, err
				}
				broken = append(broken, d.workspaceID)
				if err := s.putOff(ctx, d); err != nil {
					return fmt.Errorf("put off transfer %s: %w", d.transferID, err)
				}
			case done:
				if *advanced++; *advanced >= limit {
					return nil
				}
			default: // someone else is changing it; the next run will see the result
				passed = append(passed, d.transferID)
			}
		}
	}
}

func findDueTransfers(ctx context.Context, tx pgx.Tx, head, limit int, broken, passed []string) ([]dueTransfer, error) {
	rows, err := tx.Query(ctx, findDue, store.Now(), head, limit, broken, passed)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (d dueTransfer, err error) {
		err = row.Scan(&d.workspaceID, &d.transferID)
		return d, err
	})
}

// putOff delays the next attempt by 2, 4, 8 seconds and so on, up to 10 minutes.
func (s *Service) putOff(ctx context.Context, d dueTransfer) error {
	return s.write(ctx, d.workspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE lf.transfers SET failed_attempts = failed_attempts + 1,
				next_attempt_at = $3::timestamptz + LEAST(600, 2 ^ LEAST(failed_attempts + 1, 10)) * interval '1 second'
			WHERE workspace_id = $1 AND id = $2 AND status IN ('scheduled', 'held', 'awaiting_approval')`,
			d.workspaceID, d.transferID, store.Now())
		return err
	})
}

func (s *Service) runOne(ctx context.Context, workspaceID, id string) (done bool, err error) {
	err = s.write(ctx, workspaceID, func(tx pgx.Tx) error {
		done = false
		now := store.Now()
		err := tx.QueryRow(ctx, claimDue, workspaceID, id, now).Scan(&id)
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
