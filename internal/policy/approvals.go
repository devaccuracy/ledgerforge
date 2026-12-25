package policy

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const approvalColumns = `v.id, v.transfer_id, v.admission_id, v.requested_by, v.status, v.trigger, v.expires_at,
	COALESCE(v.decided_by, ''), v.decided_at, COALESCE(v.decision_reason, ''), v.created_at`

func scanApproval(row pgx.CollectableRow) (v domain.Approval, err error) {
	return v, row.Scan(&v.ID, &v.TransferID, &v.AdmissionID, &v.RequestedBy, &v.Status, &v.Trigger, &v.ExpiresAt,
		&v.DecidedBy, &v.DecidedAt, &v.DecisionReason, &v.CreatedAt)
}

func loadApproval(ctx context.Context, q domain.Querier, ws, id string, lock bool) (domain.Approval, error) {
	sql := `SELECT ` + approvalColumns + ` FROM lf.approvals v WHERE v.workspace_id = $1 AND v.id = $2`
	if lock {
		sql += ` FOR UPDATE`
	}
	rows, err := q.Query(ctx, sql, ws, id)
	if err != nil {
		return domain.Approval{}, err
	}
	v, err := pgx.CollectExactlyOneRow(rows, scanApproval)
	if errors.Is(err, pgx.ErrNoRows) {
		err = domain.NotFound("approval", id)
	}
	return v, err
}

// attachTransfers embeds the transfer of each approval, so that approvers see what they decide.
func attachTransfers(ctx context.Context, q domain.Querier, ws string, approvals []domain.Approval) error {
	if len(approvals) == 0 {
		return nil
	}
	ids := make([]string, len(approvals))
	for i, v := range approvals {
		ids[i] = v.TransferID
	}
	rows, err := q.Query(ctx, `SELECT id, reference, kind, mode, status, COALESCE(reverses_id, ''), description, initiated_by,
			COALESCE(admission_id, ''), intent, COALESCE(intent_hash, ''), COALESCE(failure_code, ''), effective_at, execute_at,
			expires_at, settled_at, metadata, created_at, updated_at
		FROM lf.transfers WHERE workspace_id = $1 AND id = ANY($2)`, ws, ids)
	if err != nil {
		return err
	}
	byID := map[string]*domain.Transfer{}
	if _, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*domain.Transfer, error) {
		t := &domain.Transfer{Legs: []domain.Leg{}}
		err := row.Scan(&t.ID, &t.Reference, &t.Kind, &t.Mode, &t.Status, &t.ReversesID, &t.Description, &t.InitiatedBy,
			&t.AdmissionID, &t.Intent, &t.IntentHash, &t.FailureCode, &t.EffectiveAt, &t.ExecuteAt,
			&t.ExpiresAt, &t.SettledAt, &t.Metadata, &t.CreatedAt, &t.UpdatedAt)
		byID[t.ID] = t
		return t, err
	}); err != nil {
		return err
	}
	rows, err = q.Query(ctx, `SELECT transfer_id, source_account_id, destination_account_id, asset, amount, captured, released, reversed
		FROM lf.transfer_legs WHERE workspace_id = $1 AND transfer_id = ANY($2) ORDER BY transfer_id, leg_no`, ws, ids)
	if err != nil {
		return err
	}
	var id string
	var leg domain.Leg
	if _, err := pgx.ForEachRow(rows, []any{&id, &leg.Source, &leg.Destination, &leg.Asset, &leg.Amount, &leg.Captured, &leg.Released, &leg.Reversed}, func() error {
		if t := byID[id]; t != nil {
			t.Legs = append(t.Legs, leg)
		}
		return nil
	}); err != nil {
		return err
	}
	for i := range approvals {
		if t := byID[approvals[i].TransferID]; t != nil {
			t.ApprovalID = approvals[i].ID
			approvals[i].Transfer = t
		}
	}
	return nil
}

func (s *Service) ListApprovals(ctx context.Context, a domain.Actor, f domain.ApprovalFilter) (domain.Page[domain.Approval], error) {
	var out domain.Page[domain.Approval]
	size := f.Size()
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, subtreeCTE+`
			SELECT `+approvalColumns+` FROM lf.approvals v
			WHERE v.workspace_id = $1 AND ($2 = '' OR v.requested_by IN (SELECT id FROM subtree))
			  AND ($3 = '' OR v.status = $3) AND ($4 = '' OR v.requested_by = $4) AND ($5 = '' OR v.id < $5)
			ORDER BY v.id DESC LIMIT $6`,
			a.WorkspaceID, visibleTo(a, domain.ScopeApprovalsRead), string(f.Status), f.RequestedBy, f.Cursor, size+1)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, scanApproval)
		if err != nil {
			return err
		}
		out = page(list, size, func(v domain.Approval) string { return v.ID })
		return attachTransfers(ctx, tx, a.WorkspaceID, out.Data)
	})
	return out, err
}

func (s *Service) GetApproval(ctx context.Context, a domain.Actor, id string) (domain.Approval, error) {
	var out domain.Approval
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		v, err := loadApproval(ctx, tx, a.WorkspaceID, id, false)
		if err != nil {
			return err
		}
		if !a.Can(domain.ScopeApprovalsRead) {
			fam, err := loadFamily(ctx, tx, a, false, v.RequestedBy)
			if err != nil {
				return err
			}
			if !containsPrincipal(fam.path(v.RequestedBy), a.Principal.ID) {
				return a.Require(domain.ScopeApprovalsRead)
			}
		}
		one := []domain.Approval{v}
		err = attachTransfers(ctx, tx, a.WorkspaceID, one)
		out = one[0]
		return err
	})
	return out, err
}

// DecideApproval approves or rejects a waiting transfer. A refused decision changes nothing:
// the approval stays pending, and the refusal is recorded in a transaction of its own.
func (s *Service) DecideApproval(ctx context.Context, a domain.Actor, id string, in domain.DecideApproval) (domain.Approval, error) {
	if err := a.Require(domain.ScopeApprovalsDecide); err != nil {
		return domain.Approval{}, err
	}
	if err := checkReason(in.Reason); err != nil {
		return domain.Approval{}, err
	}
	if s.settler == nil {
		return domain.Approval{}, errors.New("policy: UseSettler was not called")
	}
	var out domain.Approval
	var denied struct {
		principal string
		req       domain.AdmissionRequest
		err       *domain.Error
	}
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		denied.err = nil // a retried transaction starts over
		var err error
		out, err = s.decideApproval(ctx, tx, a, id, in, func(principal string, transfer domain.Transfer, refused *domain.Error) error {
			denied.principal, denied.err = principal, refused
			denied.req = domain.AdmissionRequest{Actor: a, TransferID: transfer.ID, Reference: transfer.Reference}
			return refused
		})
		return err
	})
	if err != nil {
		if denied.err != nil {
			if recordErr := s.recordDenial(ctx, denied.req, denied.principal, denied.err); recordErr != nil {
				return domain.Approval{}, errors.Join(err, recordErr)
			}
		}
		return domain.Approval{}, err
	}
	return out, nil
}

type denyFunc func(principal string, transfer domain.Transfer, refused *domain.Error) error

func (s *Service) decideApproval(ctx context.Context, tx pgx.Tx, a domain.Actor, id string, in domain.DecideApproval, deny denyFunc) (domain.Approval, error) {
	var none domain.Approval
	ws := a.WorkspaceID
	if a.Operator { // like every movement of money, a decision names a person
		return none, domain.Forbidden("an operator must act for a person to decide an approval; send LedgerForge-Act-As")
	}
	v, err := loadApproval(ctx, tx, ws, id, false)
	if err != nil {
		return none, err
	}
	// Lock order: transfer, approval, gates. The settler locks usage and accounts after them.
	transfer, err := s.settler.LockTransfer(ctx, tx, ws, v.TransferID)
	if err != nil {
		return none, err
	}
	if v, err = loadApproval(ctx, tx, ws, id, true); err != nil {
		return none, err
	}
	fam, err := loadFamily(ctx, tx, a, true, v.RequestedBy, callerID(a))
	if err != nil {
		return none, err
	}
	requester, decider := fam.path(v.RequestedBy), fam.path(callerID(a))

	if len(decider) == 0 {
		return none, domain.Forbidden("a principal is required to decide an approval")
	}
	if err := narrowed(a, decider).Require(domain.ScopeApprovalsDecide); err != nil {
		return none, err
	}
	if root := requester[0].Principal.ID; root == decider[0].Principal.ID {
		return none, deny(a.Principal.ID, transfer,
			domain.Denied(domain.CodePolicySelfApproval, "an approval needs someone outside the delegation tree of %s", label(requester[len(requester)-1].Principal)).
				With("principal_id", v.RequestedBy).With("root_id", root).With("rule", "independent_approval"))
	}
	if out := pathBlocked(decider); out != nil {
		return none, deny(a.Principal.ID, transfer, refusal(*out))
	}

	status, event := domain.ApprovalRejected, store.EventApprovalRejected
	if in.Approve {
		status, event = domain.ApprovalApproved, store.EventApprovalApproved
	}
	if v.Status != domain.ApprovalPending {
		if v.Status == status && v.DecidedBy == actorID(a) {
			one := []domain.Approval{v}
			err := attachTransfers(ctx, tx, ws, one)
			return one[0], err
		}
		return none, invalidApproval(v, "approval %s is already %s", v.ID, v.Status)
	}
	now := store.Now() // read after the locks, so waiting cannot carry a decision past its deadline
	if v.ExpiresAt != nil && !now.Before(*v.ExpiresAt) || transfer.ExpiresAt != nil && !now.Before(*transfer.ExpiresAt) {
		return none, invalidApproval(v, "approval %s has expired", v.ID).With("expired", true)
	}
	if transfer.Status != domain.StatusAwaitingApproval {
		return none, invalidApproval(v, "transfer %s is %s, not waiting for approval", transfer.ID, transfer.Status)
	}

	if in.Approve {
		if err := readable(requester, decider); err != nil {
			return none, err
		}
		check := evaluation{Workspace: fam.workspace, Path: requester, Legs: transfer.Legs, Intent: transfer.Intent, Now: now, Recheck: true}
		if err := loadRuleInput(ctx, tx, ws, &check); err != nil {
			return none, err
		}
		out, err := check.explained(ctx, tx, ws)
		if err != nil {
			return none, err
		}
		if out.Decision == domain.DecisionDenied {
			return none, deny(v.RequestedBy, transfer, refusal(out))
		}
	}

	v.Status, v.DecidedBy, v.DecidedAt, v.DecisionReason = status, actorID(a), &now, in.Reason
	if _, err := tx.Exec(ctx, `UPDATE lf.approvals SET status = $3, decided_by = $4, decided_at = $5, decision_reason = $6
		WHERE workspace_id = $1 AND id = $2`, ws, v.ID, v.Status, v.DecidedBy, now, nullable(in.Reason)); err != nil {
		return none, err
	}
	if _, err := store.Append(ctx, tx, ws, event, v.ID, actorID(a), v); err != nil {
		return none, err
	}
	settle := s.settler.RejectHeld
	if in.Approve {
		settle = s.settler.SettleApproved
	}
	if transfer, err = settle(ctx, tx, transfer, a); err != nil {
		return none, err
	}
	v.Transfer = &transfer
	return v, nil
}

func invalidApproval(v domain.Approval, format string, args ...any) *domain.Error {
	return domain.E(http.StatusConflict, domain.CodeInvalidState, format, args...).With("approval_id", v.ID).With("status", v.Status)
}

func (s *Service) CloseApproval(ctx context.Context, tx pgx.Tx, transferID string, status domain.ApprovalStatus, by string) error {
	event := store.EventApprovalExpired
	if !slices.Contains([]domain.ApprovalStatus{domain.ApprovalExpired, domain.ApprovalCanceled}, status) {
		return errors.New("policy: CloseApproval takes expired or canceled")
	}
	if status == domain.ApprovalCanceled {
		event = eventApprovalCanceled
	}
	var ws string
	rows, err := tx.Query(ctx, `UPDATE lf.approvals v SET status = $2 WHERE v.transfer_id = $1 AND v.status = 'pending'
		RETURNING v.workspace_id, `+approvalColumns, transferID, status)
	if err != nil {
		return err
	}
	closed, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (v domain.Approval, err error) {
		return v, row.Scan(&ws, &v.ID, &v.TransferID, &v.AdmissionID, &v.RequestedBy, &v.Status, &v.Trigger, &v.ExpiresAt,
			&v.DecidedBy, &v.DecidedAt, &v.DecisionReason, &v.CreatedAt)
	})
	if err != nil || len(closed) == 0 {
		return err
	}
	_, err = store.Append(ctx, tx, ws, event, closed[0].ID, by, closed[0])
	return err
}
