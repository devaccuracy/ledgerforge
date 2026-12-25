package ledger

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// LockTransfer locks before it reads: the second statement takes a new snapshot, so it sees
// everything committed by whoever held the lock.
func (s *Service) LockTransfer(ctx context.Context, tx pgx.Tx, workspaceID, transferID string) (domain.Transfer, error) {
	var t domain.Transfer
	var batch pgx.Batch
	batch.Queue(`SELECT 1 FROM lf.transfers WHERE workspace_id = $1 AND id = $2 FOR UPDATE`, workspaceID, transferID)
	batch.Queue(selectTransfer+` WHERE t.workspace_id = $1 AND t.id = $2`, workspaceID, transferID).
		Query(func(rows pgx.Rows) (err error) {
			t, err = pgx.CollectExactlyOneRow(rows, scanTransfer)
			return err
		})
	err := tx.SendBatch(ctx, &batch).Close()
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Transfer{}, domain.NotFound("transfer", transferID)
	}
	return t, err
}

func (s *Service) CaptureTransfer(ctx context.Context, a domain.Actor, id string, in domain.CaptureTransfer) (out domain.Transfer, err error) {
	if err := a.Require(domain.ScopeTransfersWrite); err != nil {
		return out, err
	}
	err = s.write(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		t, err := s.LockTransfer(ctx, tx, a.WorkspaceID, id)
		if err != nil {
			return err
		}
		now := store.Now()
		if err := s.checkCapture(ctx, tx, t, a, now); err != nil {
			return err
		}
		capture, release, err := splitCapture(t, in)
		if err != nil {
			return err
		}
		st := settlement{status: domain.StatusPosted, actorID: a.ID(), capture: capture, release: release}
		if in.KeepOpen && !sameAmounts(capture, openAmounts(t)) {
			st.status, st.release = domain.StatusHeld, nil
		}
		out, err = s.settle(ctx, tx, a.WorkspaceID, t, st, now)
		return err
	})
	if err != nil {
		return domain.Transfer{}, s.recordRefusal(ctx, err)
	}
	return out, nil
}

func (s *Service) checkCapture(ctx context.Context, tx pgx.Tx, t domain.Transfer, a domain.Actor, now time.Time) error {
	req := domain.AdmissionRequest{Actor: a, TransferID: t.ID, Reference: t.Reference, Legs: t.Legs, Intent: t.Intent, Now: now}
	switch t.Status {
	case domain.StatusHeld:
	case domain.StatusAwaitingApproval:
		return refuse(req, domain.Denied(domain.CodePolicyApprovalPending, "transfer %s is waiting for approval", t.ID).
			With("approval_id", t.ApprovalID))
	default:
		return invalidState(t, "captured")
	}
	if err := checkNotExpired(t, now); err != nil {
		return err
	}
	return refuse(req, s.admitter.CheckSettle(ctx, tx, t, a))
}

// checkNotExpired enforces the deadline even when the worker has not released the hold yet.
func checkNotExpired(t domain.Transfer, now time.Time) error {
	if t.ExpiresAt == nil || now.Before(*t.ExpiresAt) {
		return nil
	}
	return domain.E(http.StatusConflict, domain.CodeInvalidState, "transfer %s expired at %s", t.ID, t.ExpiresAt.Format(time.RFC3339)).
		With("status", t.Status).With("expires_at", t.ExpiresAt)
}

// splitCapture divides what is still held into the part to capture and the part to release.
func splitCapture(t domain.Transfer, in domain.CaptureTransfer) (capture, release []domain.Amount, err error) {
	open := openAmounts(t)
	capture, err = legAmounts(in.Legs, len(t.Legs))
	if err != nil {
		return nil, nil, err
	}
	if capture == nil {
		return open, nil, nil
	}
	release = make([]domain.Amount, len(open))
	for i := range open {
		release[i] = open[i].Sub(capture[i])
		if release[i].Sign() < 0 {
			return nil, nil, domain.E(http.StatusUnprocessableEntity, domain.CodeCaptureExceedsHold,
				"leg %d has %s held, less than the %s requested", i, open[i], capture[i]).
				With("leg", i).With("held", open[i].String()).With("requested", capture[i].String())
		}
	}
	return capture, release, nil
}

func sameAmounts(a, b []domain.Amount) bool {
	return slices.EqualFunc(a, b, func(x, y domain.Amount) bool { return x.Cmp(y) == 0 })
}

// openAmounts is what each leg still holds.
func openAmounts(t domain.Transfer) []domain.Amount {
	out := make([]domain.Amount, len(t.Legs))
	for i, l := range t.Legs {
		out[i] = l.Amount.Sub(l.Captured).Sub(l.Released)
	}
	return out
}

func anyCaptured(t domain.Transfer) bool {
	return slices.ContainsFunc(t.Legs, func(l domain.Leg) bool { return l.Captured.Sign() > 0 })
}

func (s *Service) ReleaseTransfer(ctx context.Context, a domain.Actor, id string) (out domain.Transfer, err error) {
	if err := a.Require(domain.ScopeTransfersWrite); err != nil {
		return out, err
	}
	err = s.write(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		t, err := s.LockTransfer(ctx, tx, a.WorkspaceID, id)
		if err != nil {
			return err
		}
		out, err = s.abandon(ctx, tx, a.WorkspaceID, t, domain.StatusReleased, domain.ApprovalCanceled, a.ID(), store.Now())
		return err
	})
	if err != nil {
		return domain.Transfer{}, err
	}
	return out, nil
}

// abandon ends a transfer without moving more money, returning whatever it still reserves.
// status applies only when nothing was captured before: a partly captured hold did move funds.
func (s *Service) abandon(ctx context.Context, tx pgx.Tx, workspaceID string, t domain.Transfer,
	status domain.TransferStatus, approval domain.ApprovalStatus, actorID string, now time.Time,
) (domain.Transfer, error) {
	st := settlement{status: status, actorID: actorID}
	switch t.Status {
	case domain.StatusScheduled: // nothing is reserved
	case domain.StatusAwaitingApproval:
		if err := s.admitter.CloseApproval(ctx, tx, t.ID, approval, actorID); err != nil {
			return domain.Transfer{}, err
		}
		st.release = openAmounts(t)
	case domain.StatusHeld:
		st.release = openAmounts(t)
		if anyCaptured(t) {
			st.status = domain.StatusPosted
		}
	default:
		return domain.Transfer{}, invalidState(t, string(status))
	}
	return s.settle(ctx, tx, workspaceID, t, st, now)
}

func invalidState(t domain.Transfer, action string) error {
	return domain.E(http.StatusConflict, domain.CodeInvalidState, "transfer %s is %s and cannot be %s", t.ID, t.Status, action).
		With("status", t.Status)
}

// SettleApproved implements domain.Settler.
func (s *Service) SettleApproved(ctx context.Context, tx pgx.Tx, t domain.Transfer, actor domain.Actor) (domain.Transfer, error) {
	if t.Status != domain.StatusAwaitingApproval {
		return domain.Transfer{}, invalidState(t, "approved")
	}
	now := store.Now()
	if err := checkNotExpired(t, now); err != nil {
		return domain.Transfer{}, err
	}
	st := settlement{status: domain.StatusHeld, actorID: actor.ID()}
	if t.Mode == domain.ModePost {
		st.status, st.capture = domain.StatusPosted, openAmounts(t)
	}
	return s.settle(ctx, tx, actor.WorkspaceID, t, st, now)
}

// RejectHeld implements domain.Settler.
func (s *Service) RejectHeld(ctx context.Context, tx pgx.Tx, t domain.Transfer, actor domain.Actor) (domain.Transfer, error) {
	if t.Status != domain.StatusAwaitingApproval {
		return domain.Transfer{}, invalidState(t, "rejected")
	}
	st := settlement{status: domain.StatusRejected, actorID: actor.ID(), release: openAmounts(t)}
	return s.settle(ctx, tx, actor.WorkspaceID, t, st, store.Now())
}

// settlement is one step in the life of a stored transfer. capture and release are per leg;
// nil means none.
type settlement struct {
	status  domain.TransferStatus
	actorID string
	capture []domain.Amount
	release []domain.Amount
}

// settle applies st to a transfer whose row the caller has locked.
func (s *Service) settle(ctx context.Context, tx pgx.Tx, workspaceID string, t domain.Transfer, st settlement, now time.Time) (domain.Transfer, error) {
	fail := func(err error) (domain.Transfer, error) { return domain.Transfer{}, err }
	legNos, err := legNumbers(ctx, tx, workspaceID, t)
	if err != nil {
		return fail(err)
	}
	if t.ReversesID != "" && st.capture != nil {
		// Serialize with other reversals of the same original, which read what is left under this lock.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM lf.transfers WHERE workspace_id = $1 AND id = $2 FOR UPDATE`, workspaceID, t.ReversesID); err != nil {
			return fail(err)
		}
	}

	t.Legs = slices.Clone(t.Legs)
	released := map[string]domain.Amount{}
	for i := range t.Legs {
		l := &t.Legs[i]
		if st.capture != nil {
			l.Captured = l.Captured.Add(st.capture[i])
		}
		if st.release != nil && st.release[i].Sign() > 0 {
			l.Released = l.Released.Add(st.release[i])
			released[l.Asset] = released[l.Asset].Add(st.release[i])
		}
	}
	t.Status, t.UpdatedAt = st.status, now
	if st.status != domain.StatusHeld {
		t.SettledAt = &now
	}
	if len(released) > 0 {
		if err := s.admitter.Release(ctx, tx, t, released, true); err != nil {
			return fail(err)
		}
	}

	b := &book{}
	if st.capture != nil || len(released) > 0 {
		if b, err = loadBook(ctx, tx, workspaceID, accountIDs(t), true); err != nil {
			return fail(err)
		}
		if err := b.settleLegs(&t, legNos, st, now); err != nil {
			return fail(err)
		}
	}

	q := &queue{Tx: tx}
	q.updateTransfer(workspaceID, &t, legNos)
	q.queueBook(workspaceID, b, now)
	if t.ReversesID != "" && st.capture != nil {
		q.countReversal(workspaceID, &t)
	}
	if st.status == domain.StatusHeld && st.capture != nil {
		_, err = store.Append(ctx, q, workspaceID, store.EventTransferCaptured, t.ID, st.actorID, t)
	} else {
		err = q.event(ctx, workspaceID, st.actorID, &t)
	}
	if err != nil {
		return fail(err)
	}
	return t, q.flush(ctx)
}

// settleLegs turns held amounts into posted ones, or gives them back. Neither lowers
// available funds, so floors need no check; only new postings need open accounts.
func (b *book) settleLegs(t *domain.Transfer, legNos []int, st settlement, now time.Time) error {
	at := settledAt(t, now)
	for i, l := range t.Legs {
		if st.capture != nil && st.capture[i].Sign() > 0 {
			if err := b.requireOpen(l); err != nil {
				return err
			}
			b.move(t.ID, legNos[i], l, held, st.capture[i].Neg(), at)
			b.move(t.ID, legNos[i], l, posted, st.capture[i], at)
		}
		if st.release != nil && st.release[i].Sign() > 0 {
			b.move(t.ID, legNos[i], l, held, st.release[i].Neg(), at)
		}
	}
	return nil
}

// settledAt is the effective time of a later posting: now, because that is when the money
// moved, unless the caller backdated the transfer.
func settledAt(t *domain.Transfer, now time.Time) time.Time {
	if t.EffectiveAt.Before(t.CreatedAt) {
		return t.EffectiveAt
	}
	return now
}

// legNumbers returns the stored number of each leg. They are 0, 1, 2 and so on, except in a
// reversal, whose legs keep the numbers of the legs they reverse.
func legNumbers(ctx context.Context, tx pgx.Tx, workspaceID string, t domain.Transfer) ([]int, error) {
	if t.ReversesID == "" {
		out := make([]int, len(t.Legs))
		for i := range out {
			out[i] = i
		}
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT leg_no FROM lf.transfer_legs WHERE workspace_id = $1 AND transfer_id = $2 ORDER BY leg_no`, workspaceID, t.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int])
}
