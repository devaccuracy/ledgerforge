package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// filter builds a WHERE clause from the conditions that apply, so PostgreSQL plans for them
// and can use the matching index. Each "?" becomes the condition's own parameter.
type filter struct {
	conditions []string
	args       []any
}

func newFilter(condition string, arg any) *filter {
	f := &filter{}
	f.add(condition, arg)
	return f
}

func (f *filter) add(condition string, arg any) {
	f.args = append(f.args, arg)
	f.conditions = append(f.conditions, strings.ReplaceAll(condition, "?", fmt.Sprintf("$%d", len(f.args))))
}

func (f *filter) addIf(condition, value string) {
	if value != "" {
		f.add(condition, value)
	}
}

// queryPage returns one page, newest first. It asks for one extra row to learn whether more follow.
func queryPage[T any](ctx context.Context, tx pgx.Tx, sel string, f *filter, orderBy string, size int,
	scan pgx.RowToFunc[T], cursor func(T) string,
) (domain.Page[T], error) {
	sql := fmt.Sprintf(`%s WHERE %s ORDER BY %s DESC LIMIT %d`, sel, strings.Join(f.conditions, " AND "), orderBy, size+1)
	rows, err := tx.Query(ctx, sql, f.args...)
	if err != nil {
		return domain.Page[T]{}, err
	}
	data, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return domain.Page[T]{}, err
	}
	page := domain.Page[T]{Data: data}
	if len(data) > size {
		page.Data = data[:size]
		page.NextCursor = cursor(page.Data[size-1])
	}
	return page, nil
}

// selectTransfer reads transfers with their legs in one statement. The legs use the wire
// format of domain.Leg, with amounts as text, so no precision is lost.
const selectTransfer = `SELECT t.id, t.reference, t.kind, t.mode, t.status, COALESCE(t.reverses_id, ''), t.description,
	t.initiated_by, COALESCE(t.admission_id, ''), COALESCE((SELECT a.id FROM lf.approvals a WHERE a.transfer_id = t.id), ''),
	t.intent, COALESCE(t.intent_hash, ''), COALESCE(t.failure_code, ''),
	t.effective_at, t.execute_at, t.expires_at, t.settled_at, t.metadata, t.created_at, t.updated_at, t.fingerprint,
	(SELECT json_agg(json_build_object('source', l.source_account_id, 'destination', l.destination_account_id,
		'asset', l.asset, 'amount', l.amount::text, 'captured', l.captured::text, 'released', l.released::text,
		'reversed', l.reversed::text) ORDER BY l.leg_no) FROM lf.transfer_legs l WHERE l.transfer_id = t.id)
	FROM lf.transfers t`

// storedTransfer is a transfer with the fingerprint that decides idempotent replay.
type storedTransfer struct {
	domain.Transfer
	fingerprint []byte
}

func scanStored(row pgx.CollectableRow) (storedTransfer, error) {
	var t storedTransfer
	err := row.Scan(&t.ID, &t.Reference, &t.Kind, &t.Mode, &t.Status, &t.ReversesID, &t.Description,
		&t.InitiatedBy, &t.AdmissionID, &t.ApprovalID, &t.Intent, &t.IntentHash, &t.FailureCode,
		&t.EffectiveAt, &t.ExecuteAt, &t.ExpiresAt, &t.SettledAt, &t.Metadata, &t.CreatedAt, &t.UpdatedAt, &t.fingerprint, &t.Legs)
	for _, at := range []*time.Time{&t.EffectiveAt, t.ExecuteAt, t.ExpiresAt, t.SettledAt, &t.CreatedAt, &t.UpdatedAt} {
		if at != nil {
			*at = at.UTC()
		}
	}
	return t, err
}

func scanTransfer(row pgx.CollectableRow) (domain.Transfer, error) {
	t, err := scanStored(row)
	return t.Transfer, err
}

func (s *Service) GetTransfer(ctx context.Context, a domain.Actor, idOrRef string) (t domain.Transfer, err error) {
	if err := a.Require(domain.ScopeTransfersRead); err != nil {
		return t, err
	}
	column, value := "id", idOrRef
	if ref, ok := strings.CutPrefix(idOrRef, "ref:"); ok {
		column, value = "reference", ref
	}
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, selectTransfer+` WHERE t.workspace_id = $1 AND t.`+column+` = $2`, a.WorkspaceID, value)
		if err != nil {
			return err
		}
		t, err = pgx.CollectExactlyOneRow(rows, scanTransfer)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NotFound("transfer", idOrRef)
		}
		return err
	})
	return t, err
}

func (s *Service) ListTransfers(ctx context.Context, a domain.Actor, f domain.TransferFilter) (page domain.Page[domain.Transfer], err error) {
	if err := a.Require(domain.ScopeTransfersRead); err != nil {
		return page, err
	}
	w := newFilter("t.workspace_id = ?", a.WorkspaceID)
	w.addIf("t.status = ?", string(f.Status))
	w.addIf("t.initiated_by = ?", f.InitiatedBy)
	w.addIf(`EXISTS (SELECT 1 FROM lf.transfer_legs l WHERE l.workspace_id = t.workspace_id AND l.transfer_id = t.id
		AND (l.source_account_id = ? OR l.destination_account_id = ?))`, f.AccountID)
	w.addIf("strpos(lower(t.reference || ' ' || t.description || ' ' || t.id), lower(?)) > 0", f.Search)
	if f.Since != nil {
		w.add("t.created_at >= ?", *f.Since)
	}
	if f.Until != nil {
		w.add("t.created_at < ?", *f.Until)
	}
	w.addIf("t.id < ?", f.Cursor)
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) (err error) {
		page, err = queryPage(ctx, tx, selectTransfer, w, "t.id", f.Size(),
			scanTransfer, func(t domain.Transfer) string { return t.ID })
		return err
	})
	return page, err
}
