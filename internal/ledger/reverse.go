package ledger

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

func (s *Service) ReverseTransfer(ctx context.Context, a domain.Actor, id string, in domain.ReverseTransfer) (out domain.Transfer, replayed bool, err error) {
	if err := requireMover(a); err != nil {
		return out, false, err
	}
	if in, err = normalizeReversal(in); err != nil {
		return out, false, err
	}
	err = s.submit(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		// The original's lock comes first: a twin of this request that got there earlier has
		// committed by the time the reference is looked up.
		original, err := s.LockTransfer(ctx, tx, a.WorkspaceID, id)
		if err != nil {
			return err
		}
		now := store.Now()
		// Before anything that describes the original.
		if err := s.admitter.CheckRelease(ctx, tx, original, a); err != nil {
			return refuse(settleRequest(original, a, now), err)
		}
		d := reversalDraft(a, original, in, now)
		prior, exists, err := findReference(ctx, tx, a.WorkspaceID, in.Reference)
		if err != nil {
			return err
		}
		if replayed = exists; exists {
			out, err = prior.replay(d.fingerprint)
			return err
		}
		if err := fillReversal(ctx, tx, a.WorkspaceID, d, original, in); err != nil {
			return err
		}
		if err := s.perform(ctx, tx, a, []*draft{d}, now); err != nil {
			return err
		}
		out = d.t
		return nil
	})
	if err != nil {
		return domain.Transfer{}, false, err
	}
	return out, replayed, nil
}

func normalizeReversal(in domain.ReverseTransfer) (domain.ReverseTransfer, error) {
	fail := func(err error) (domain.ReverseTransfer, error) { return domain.ReverseTransfer{}, err }
	if err := checkText("reference", in.Reference, 1, maxReference); err != nil {
		return fail(err)
	}
	if err := checkText("description", in.Description, 0, maxDescription); err != nil {
		return fail(err)
	}
	if len(in.Legs) > maxLegs {
		return fail(domain.Invalid("a transfer has at most %d legs, got %d", maxLegs, len(in.Legs)))
	}
	var err error
	if in.Intent, err = checkIntent(in.Intent); err != nil {
		return fail(err)
	}
	if in.Metadata, err = checkMetadata(in.Metadata); err != nil {
		return fail(err)
	}
	return in, nil
}

func reversalDraft(a domain.Actor, original domain.Transfer, in domain.ReverseTransfer, now time.Time) *draft {
	d := newDraft(a, in.Reference, now)
	t := &d.t
	t.Kind, t.Mode, t.ReversesID = domain.TransferKindReversal, domain.ModePost, original.ID
	t.Description, t.Metadata = in.Description, in.Metadata
	t.Intent, t.IntentHash = in.Intent, hashIntent(in.Intent)
	d.fingerprint = fingerprint(t, in.Legs)
	return d
}

// fillReversal gives d the original's legs, swapped, for the requested amounts. What is left
// to reverse is what was captured, minus posted reversals, minus reversals awaiting approval.
func fillReversal(ctx context.Context, tx pgx.Tx, workspaceID string, d *draft, original domain.Transfer, in domain.ReverseTransfer) error {
	if original.Kind == domain.TransferKindReversal {
		return domain.E(http.StatusConflict, domain.CodeInvalidState, "transfer %s is a reversal and cannot be reversed", original.ID)
	}
	if !anyCaptured(original) {
		return invalidState(original, "reversed, because no funds have moved")
	}
	requested, err := legAmounts(in.Legs, len(original.Legs))
	if err != nil {
		return err
	}
	left := make([]domain.Amount, len(original.Legs))
	for i, l := range original.Legs {
		left[i] = l.Captured.Sub(l.Reversed)
	}
	rows, err := tx.Query(ctx, `SELECT l.leg_no, l.amount FROM lf.transfers t JOIN lf.transfer_legs l ON l.transfer_id = t.id
		WHERE t.workspace_id = $1 AND t.status = 'awaiting_approval' AND t.reverses_id = $2`, workspaceID, original.ID)
	if err != nil {
		return err
	}
	var legNo int
	var amount domain.Amount
	if _, err := pgx.ForEachRow(rows, []any{&legNo, &amount}, func() error {
		left[legNo] = left[legNo].Sub(amount)
		return nil
	}); err != nil {
		return err
	}

	if requested == nil {
		requested = left
	}
	for i, l := range original.Legs {
		if requested[i].Cmp(left[i]) > 0 {
			scale, err := assetScale(ctx, tx, workspaceID, l.Asset)
			if err != nil {
				return err
			}
			return domain.E(http.StatusUnprocessableEntity, domain.CodeReversalExceedsPosted,
				"leg %d has %s left to reverse, less than the %s requested", i, left[i].Display(scale, l.Asset), requested[i].Display(scale, l.Asset)).
				With("leg", i).With("remaining", left[i].String()).With("requested", requested[i].String())
		}
		if requested[i].Sign() > 0 {
			d.t.Legs = append(d.t.Legs, domain.Leg{Source: l.Destination, Destination: l.Source, Asset: l.Asset, Amount: requested[i]})
			d.legNos = append(d.legNos, i)
		}
	}
	if len(d.t.Legs) == 0 {
		return domain.E(http.StatusUnprocessableEntity, domain.CodeReversalExceedsPosted,
			"transfer %s has nothing left to reverse", original.ID).With("remaining", "0")
	}
	return nil
}

func findReference(ctx context.Context, tx pgx.Tx, workspaceID, reference string) (t storedTransfer, exists bool, err error) {
	rows, err := tx.Query(ctx, selectTransfer+` WHERE t.workspace_id = $1 AND t.reference = $2`, workspaceID, reference)
	if err != nil {
		return t, false, err
	}
	list, err := pgx.CollectRows(rows, scanStored)
	if err != nil || len(list) == 0 {
		return t, false, err
	}
	return list[0], true, nil
}
