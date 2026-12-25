package ledger

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

var statusEvents = map[domain.TransferStatus]string{
	domain.StatusScheduled:        store.EventTransferScheduled,
	domain.StatusAwaitingApproval: store.EventTransferAwaiting,
	domain.StatusHeld:             store.EventTransferHeld,
	domain.StatusPosted:           store.EventTransferPosted,
	domain.StatusReleased:         store.EventTransferReleased,
	domain.StatusRejected:         store.EventTransferRejected,
	domain.StatusExpired:          store.EventTransferExpired,
	domain.StatusFailed:           store.EventTransferFailed,
}

// perform admits, applies and stores new transfers, and updates each draft with the result.
//
// A refusal may only be a consequence of losing a race: the same reference, committed while
// this transaction waited for a lock, has spent the money or the budget. So a refusal first
// checks whether the reference exists by now.
func (s *Service) perform(ctx context.Context, tx pgx.Tx, a domain.Actor, drafts []*draft, now time.Time) error {
	if len(drafts) == 0 {
		return nil
	}
	err := s.tryPerform(ctx, tx, a, drafts, now)
	if !isClientError(err) {
		return err
	}
	references := make([]string, len(drafts))
	for i, d := range drafts {
		references[i] = d.t.Reference
	}
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lf.transfers WHERE workspace_id = $1 AND reference = ANY($2))`,
		a.WorkspaceID, references).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return errReferenceTaken
	}
	return err
}

func (s *Service) tryPerform(ctx context.Context, tx pgx.Tx, a domain.Actor, drafts []*draft, now time.Time) error {
	admissions, err := s.admit(ctx, tx, a, drafts, now)
	if err != nil {
		return err
	}
	var active []domain.Transfer
	for _, d := range drafts {
		if !d.scheduled() {
			active = append(active, d.t)
		}
	}
	b := &book{}
	if len(active) > 0 {
		if b, err = loadBook(ctx, tx, a.WorkspaceID, accountIDs(active...), true); err != nil {
			return err
		}
	}
	for i, d := range drafts {
		d.t.AdmissionID = admissions[i].ID
		if err := d.apply(a, b, admissions[i].Decision, now); err != nil {
			return atIndex(err, d.index)
		}
	}

	q := &queue{Tx: tx}
	for _, d := range drafts {
		if d.stored {
			q.updateTransfer(a.WorkspaceID, &d.t, d.legNos)
		} else {
			q.insertTransfer(a.WorkspaceID, d)
		}
	}
	q.queueBook(a.WorkspaceID, b, now)
	for _, d := range drafts {
		if d.t.Status == domain.StatusPosted && d.t.ReversesID != "" {
			q.countReversal(a.WorkspaceID, &d.t)
		}
		if d.t.Status != domain.StatusAwaitingApproval {
			if err := q.event(ctx, a.WorkspaceID, a.ID(), &d.t); err != nil {
				return err
			}
		}
	}
	if err := q.flush(ctx); err != nil {
		return err
	}

	// An approval refers to its transfer's row, and the transfer's event names the approval.
	for i, d := range drafts {
		if d.t.Status != domain.StatusAwaitingApproval {
			continue
		}
		approval, err := s.admitter.OpenApproval(ctx, tx, admissions[i], d.t.ID)
		if err != nil {
			return err
		}
		d.t.ApprovalID = approval.ID
		if err := q.event(ctx, a.WorkspaceID, a.ID(), &d.t); err != nil {
			return err
		}
	}
	return q.flush(ctx)
}

// admit asks for a decision on every draft, by draft position. Scheduled transfers are admitted
// when they execute; until then only a freeze or a halt stops them from being accepted.
func (s *Service) admit(ctx context.Context, tx pgx.Tx, a domain.Actor, drafts []*draft, now time.Time) ([]domain.Admission, error) {
	requests := make([]domain.AdmissionRequest, len(drafts))
	var charged []domain.AdmissionRequest
	for i, d := range drafts {
		requests[i] = d.request(a, now)
		if !d.scheduled() {
			charged = append(charged, requests[i])
		}
	}
	// Admit locks one transfer's budgets in order; only several transfers need them all up front.
	if len(charged) > 1 {
		if err := s.admitter.LockBudgets(ctx, tx, charged); err != nil {
			return nil, err
		}
	}
	admissions := make([]domain.Admission, len(drafts))
	for i, d := range drafts {
		var err error
		if d.scheduled() {
			if err = s.checkStopped(ctx, tx, requests[i]); err == nil {
				err = s.admitter.CheckCaller(ctx, tx, a, domain.ScopeTransfersWrite)
			}
		} else {
			admissions[i], err = s.admitter.Admit(ctx, tx, requests[i])
		}
		if err != nil {
			return nil, atIndex(refuse(requests[i], err), d.index)
		}
	}
	return admissions, nil
}

func (s *Service) checkStopped(ctx context.Context, q domain.Querier, req domain.AdmissionRequest) error {
	outcome, err := s.admitter.Preview(ctx, q, req)
	if err != nil {
		return err
	}
	if outcome.Code == domain.CodePolicyWorkspaceHalted || outcome.Code == domain.CodePolicyFrozen {
		return outcomeError(outcome)
	}
	return nil
}

func outcomeError(o domain.PolicyOutcome) *domain.Error {
	return &domain.Error{Code: o.Code, Message: o.Message, Details: o.Details, Status: http.StatusForbidden}
}

// hideFunds takes what an account has out of an error for a caller without ledger:read.
func hideFunds(a domain.Actor, err error) error {
	e, ok := errors.AsType[*domain.Error](err)
	if !ok || e.Code != domain.CodeInsufficientFunds || a.Can(domain.ScopeLedgerRead) {
		return err
	}
	return domain.E(e.Status, e.Code, "account %s does not have the funds for this transfer", e.Details["account_id"]).
		With("account_id", e.Details["account_id"]).With("requested", e.Details["requested"])
}

// apply decides the draft's status and moves its money in b.
func (d *draft) apply(a domain.Actor, b *book, decision domain.Decision, now time.Time) error {
	t := &d.t
	t.UpdatedAt = now
	if d.scheduled() {
		t.Status = domain.StatusScheduled
		return nil
	}
	bucket := held
	switch {
	case decision == domain.DecisionApprovalRequired:
		t.Status = domain.StatusAwaitingApproval
	case t.Mode == domain.ModeHold:
		t.Status = domain.StatusHeld
	default:
		t.Status, t.SettledAt, bucket = domain.StatusPosted, &now, posted
	}
	if err := b.debitLegs(t, d.legNos, bucket, t.EffectiveAt); err != nil {
		err = hideFunds(a, err)
		if e, ok := errors.AsType[*domain.Error](err); ok && e.Code == domain.CodeInsufficientFunds && t.Status == domain.StatusAwaitingApproval {
			e.Message += ". This transfer needs approval, and waiting for it reserves the funds, so every source must already have them; money that arrives through another leg does not count"
		}
		return err
	}
	if t.Status == domain.StatusPosted {
		for i := range t.Legs {
			t.Legs[i].Captured = t.Legs[i].Amount
		}
	}
	return nil
}

func (q *queue) event(ctx context.Context, workspaceID, actorID string, t *domain.Transfer) error {
	_, err := store.Append(ctx, q, workspaceID, statusEvents[t.Status], t.ID, actorID, t)
	return err
}

func (q *queue) insertTransfer(workspaceID string, d *draft) {
	t := &d.t
	q.add(`INSERT INTO lf.transfers (id, workspace_id, reference, fingerprint, kind, mode, status, reverses_id, description,
			initiated_by, admission_id, intent, intent_hash, effective_at, execute_at, expires_at, settled_at, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10, NULLIF($11, ''), $12, NULLIF($13, ''), $14, $15, $16, $17, $18, $19, $20)`,
		t.ID, workspaceID, t.Reference, d.fingerprint, t.Kind, t.Mode, t.Status, t.ReversesID, t.Description,
		t.InitiatedBy, t.AdmissionID, t.Intent, t.IntentHash, t.EffectiveAt, t.ExecuteAt, t.ExpiresAt, t.SettledAt, t.Metadata, t.CreatedAt, t.UpdatedAt)

	n := len(t.Legs)
	sources, destinations, assets, amounts, captured := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for i, l := range t.Legs {
		sources[i], destinations[i], assets[i], amounts[i], captured[i] = l.Source, l.Destination, l.Asset, l.Amount.String(), l.Captured.String()
	}
	q.add(`INSERT INTO lf.transfer_legs (workspace_id, transfer_id, leg_no, source_account_id, destination_account_id, asset, amount, captured)
		SELECT $1, $2, * FROM unnest($3::int[], $4::text[], $5::text[], $6::text[], $7::text[]::numeric[], $8::text[]::numeric[])`,
		workspaceID, t.ID, d.legNos, sources, destinations, assets, amounts, captured)
}

// updateTransfer stores a transfer's new status and how much of each leg is captured or released.
func (q *queue) updateTransfer(workspaceID string, t *domain.Transfer, legNos []int) {
	q.add(`UPDATE lf.transfers SET status = $3, admission_id = NULLIF($4, ''), failure_code = NULLIF($5, ''), settled_at = $6, updated_at = $7,
			failed_attempts = 0, next_attempt_at = NULL
		WHERE workspace_id = $1 AND id = $2`,
		workspaceID, t.ID, t.Status, t.AdmissionID, t.FailureCode, t.SettledAt, t.UpdatedAt)
	captured, released := make([]string, len(t.Legs)), make([]string, len(t.Legs))
	for i, l := range t.Legs {
		captured[i], released[i] = l.Captured.String(), l.Released.String()
	}
	q.add(`UPDATE lf.transfer_legs l SET captured = u.captured, released = u.released
		FROM unnest($3::int[], $4::text[]::numeric[], $5::text[]::numeric[]) AS u(leg_no, captured, released)
		WHERE l.workspace_id = $1 AND l.transfer_id = $2 AND l.leg_no = u.leg_no
			AND (l.captured, l.released) IS DISTINCT FROM (u.captured, u.released)`,
		workspaceID, t.ID, legNos, captured, released)
}

// countReversal adds a posted reversal to the legs it reverses. The caller holds the original's lock.
func (q *queue) countReversal(workspaceID string, reversal *domain.Transfer) {
	q.add(`UPDATE lf.transfer_legs o SET reversed = o.reversed + r.amount
		FROM lf.transfer_legs r
		WHERE r.workspace_id = $1 AND r.transfer_id = $2
			AND o.workspace_id = $1 AND o.transfer_id = $3 AND o.leg_no = r.leg_no`,
		workspaceID, reversal.ID, reversal.ReversesID)
	q.add(`UPDATE lf.transfers SET updated_at = $3 WHERE workspace_id = $1 AND id = $2`,
		workspaceID, reversal.ReversesID, reversal.UpdatedAt)
}
