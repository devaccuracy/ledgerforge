package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const (
	systemActor     = "system"
	defaultDueLimit = 100
)

// findDue lists work by deadline. Pending approvals are read per workspace because that is
// how they are indexed.
const findDue = `
	SELECT workspace_id, id FROM (
		(SELECT workspace_id, id, execute_at AS due FROM lf.transfers
			WHERE status = 'scheduled' AND execute_at <= $1 ORDER BY execute_at LIMIT $2)
		UNION
		(SELECT workspace_id, id, expires_at FROM lf.transfers
			WHERE status IN ('held', 'awaiting_approval') AND expires_at <= $1 ORDER BY expires_at LIMIT $2)
		UNION
		(SELECT a.workspace_id, a.transfer_id, a.expires_at FROM lf.workspaces w
			JOIN lf.approvals a ON a.workspace_id = w.id
			WHERE a.status = 'pending' AND a.expires_at <= $1 ORDER BY a.expires_at LIMIT $2)
	) work ORDER BY due LIMIT $2`

// claimDue locks a transfer only if it is still due and no other worker has it.
const claimDue = `SELECT t.id FROM lf.transfers t LEFT JOIN lf.approvals a ON a.transfer_id = t.id
	WHERE t.workspace_id = $1 AND t.id = $2 AND (
		(t.status = 'scheduled' AND t.execute_at <= $3)
		OR (t.status IN ('held', 'awaiting_approval') AND t.expires_at <= $3)
		OR (t.status = 'awaiting_approval' AND a.status = 'pending' AND a.expires_at <= $3))
	FOR UPDATE OF t SKIP LOCKED`

// RunDue handles each transfer in its own transaction, so one failure does not hold up the rest.
func (s *Service) RunDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = defaultDueLimit
	}
	type work struct{ workspaceID, transferID string }
	var due []work
	err := s.db.InSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, findDue, store.Now(), limit)
		if err != nil {
			return err
		}
		due, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (w work, err error) {
			err = row.Scan(&w.workspaceID, &w.transferID)
			return w, err
		})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("find due transfers: %w", err)
	}
	advanced := 0
	var failures []error
	for _, w := range due {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		done, err := s.runOne(ctx, w.workspaceID, w.transferID)
		if err != nil {
			failures = append(failures, fmt.Errorf("transfer %s: %w", w.transferID, err))
		}
		if done {
			advanced++
		}
	}
	return advanced, errors.Join(failures...)
}

func (s *Service) runOne(ctx context.Context, workspaceID, id string) (done bool, err error) {
	var refused error
	err = s.write(ctx, workspaceID, func(tx pgx.Tx) error {
		done, refused = false, nil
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
			refused, err = s.execute(ctx, tx, workspaceID, t, now)
		} else {
			_, err = s.abandon(ctx, tx, workspaceID, t, domain.StatusExpired, domain.ApprovalExpired, systemActor, now)
		}
		done = err == nil
		return err
	})
	if err != nil {
		return false, err
	}
	// The transfer has failed for good; what remains is to record why, if policy refused it.
	var r *refusal
	if errors.As(refused, &r) {
		if err := s.recordRefusal(ctx, refused); err != nil && !errors.Is(err, r.denial) {
			return done, err
		}
	}
	return done, nil
}

// execute runs a scheduled transfer as its initiator. A refusal undoes the attempt through a
// savepoint, keeping the transfer's lock, and marks the transfer failed. It is returned as refused.
func (s *Service) execute(ctx context.Context, tx pgx.Tx, workspaceID string, t domain.Transfer, now time.Time) (refused, err error) {
	actor, revoked, err := loadInitiator(ctx, tx, workspaceID, t.InitiatedBy)
	if err != nil {
		return nil, err
	}
	legNos, err := legNumbers(ctx, tx, workspaceID, t)
	if err != nil {
		return nil, err
	}
	attempt := t
	attempt.Legs = append([]domain.Leg(nil), t.Legs...)
	d := &draft{t: attempt, legNos: legNos, index: -1, stored: true}
	switch {
	case revoked:
		refused = refuse(d.request(actor, now), domain.Denied(domain.CodePolicyDenied, "the principal that scheduled this transfer is revoked").
			With("principal_id", t.InitiatedBy))
	default:
		if refused = checkNotExpired(t, now); refused != nil {
			break
		}
		refused = pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
			return s.tryPerform(ctx, savepoint, actor, []*draft{d}, now)
		})
	}
	if refused == nil {
		return nil, nil
	}
	if !isClientError(refused) {
		return nil, refused
	}
	t.FailureCode = string(domain.AsError(refused).Code)
	_, err = s.settle(ctx, tx, workspaceID, t, settlement{status: domain.StatusFailed, actorID: actor.ID()}, now)
	return refused, err
}

// loadInitiator returns the principal as an actor, and whether it or an ancestor was revoked
// after it scheduled the transfer.
func loadInitiator(ctx context.Context, tx pgx.Tx, workspaceID, id string) (domain.Actor, bool, error) {
	var p domain.Principal
	var revoked bool
	err := tx.QueryRow(ctx, `
		WITH RECURSIVE path AS (
			SELECT id, parent_id, status FROM lf.principals WHERE workspace_id = $1 AND id = $2
			UNION ALL
			SELECT p.id, p.parent_id, p.status FROM lf.principals p JOIN path ON p.id = path.parent_id WHERE p.workspace_id = $1
		)
		SELECT id, kind, name, COALESCE(external_id, ''), COALESCE(parent_id, ''), root_id, depth, scopes, status,
			COALESCE(frozen_by, ''), COALESCE(frozen_reason, ''), frozen_at, metadata, created_at,
			EXISTS (SELECT 1 FROM path WHERE path.status = 'revoked')
		FROM lf.principals WHERE workspace_id = $1 AND id = $2`, workspaceID, id).
		Scan(&p.ID, &p.Kind, &p.Name, &p.ExternalID, &p.ParentID, &p.RootID, &p.Depth, &p.Scopes, &p.Status,
			&p.FrozenBy, &p.FrozenReason, &p.FrozenAt, &p.Metadata, &p.CreatedAt, &revoked)
	return domain.Actor{WorkspaceID: workspaceID, Principal: p}, revoked, err
}
