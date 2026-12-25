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
)

// findDue lists work in rounds: the oldest item of every workspace, then the second oldest, and
// so on, so that a workspace with a large backlog cannot hold up the others. $3 are transfers
// this run has already tried.
const findDue = `
	SELECT workspace_id, id FROM (
		SELECT workspace_id, id, min(due) AS due, row_number() OVER (PARTITION BY workspace_id ORDER BY min(due), id) AS round
		FROM (
			SELECT workspace_id, id, execute_at AS due FROM lf.transfers
				WHERE status = 'scheduled' AND execute_at <= $1
			UNION ALL
			SELECT workspace_id, id, expires_at FROM lf.transfers
				WHERE status IN ('held', 'awaiting_approval') AND expires_at <= $1
			UNION ALL
			SELECT workspace_id, transfer_id, expires_at FROM lf.approvals
				WHERE status = 'pending' AND expires_at <= $1
		) due
		WHERE id <> ALL($3)
		GROUP BY workspace_id, id
	) work ORDER BY round, due, id LIMIT $2`

// claimDue locks a transfer only if it is still due and no other worker has it.
const claimDue = `SELECT t.id FROM lf.transfers t LEFT JOIN lf.approvals a ON a.transfer_id = t.id
	WHERE t.workspace_id = $1 AND t.id = $2 AND (
		(t.status = 'scheduled' AND t.execute_at <= $3)
		OR (t.status IN ('held', 'awaiting_approval') AND t.expires_at <= $3)
		OR (t.status = 'awaiting_approval' AND a.status = 'pending' AND a.expires_at <= $3))
	FOR UPDATE OF t SKIP LOCKED`

type dueTransfer struct{ workspaceID, transferID string }

// RunDue handles each transfer in its own transaction. One that cannot be handled is logged and
// passed over, and stays due for the next run; it does not fail the run or use up its limit.
func (s *Service) RunDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = defaultDueLimit
	}
	advanced := 0
	tried := []string{}
	for advanced < limit {
		due, err := s.findDue(ctx, limit-advanced, tried)
		if err != nil {
			return advanced, fmt.Errorf("find due transfers: %w", err)
		}
		if len(due) == 0 {
			break
		}
		for _, w := range due {
			tried = append(tried, w.transferID)
			done, err := s.runOne(ctx, w.workspaceID, w.transferID)
			if ctx.Err() != nil {
				return advanced, ctx.Err()
			}
			if err != nil {
				s.Logger.ErrorContext(ctx, "due transfer failed", "transfer_id", w.transferID, "workspace_id", w.workspaceID, "error", err.Error())
			} else if done {
				advanced++
			}
		}
	}
	return advanced, nil
}

func (s *Service) findDue(ctx context.Context, limit int, tried []string) (due []dueTransfer, err error) {
	err = s.db.InSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, findDue, store.Now(), limit, tried)
		if err != nil {
			return err
		}
		due, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (w dueTransfer, err error) {
			err = row.Scan(&w.workspaceID, &w.transferID)
			return w, err
		})
		return err
	})
	return due, err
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
