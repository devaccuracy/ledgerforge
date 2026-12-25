package policy

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

func (s *Service) GetWorkspace(ctx context.Context, a domain.Actor) (domain.Workspace, error) {
	var out domain.Workspace
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		fam, err := loadFamily(ctx, tx, a, false)
		out = fam.workspace
		return err
	})
	return out, err
}

// HaltWorkspace returns once every transfer that was already admitted has finished. The
// strongest halt is kept; see checkTakeOver.
func (s *Service) HaltWorkspace(ctx context.Context, a domain.Actor, reason string) (domain.Workspace, error) {
	if err := checkReason(reason); err != nil {
		return domain.Workspace{}, err
	}
	return s.changeHalt(ctx, a, store.EventWorkspaceHalted, func(tx pgx.Tx, a domain.Actor, caller []node, w *domain.Workspace) (changed bool, err error) {
		if w.HaltedAt != nil {
			takeOver, err := checkTakeOver(ctx, tx, a, caller, "the workspace", w.HaltedBy)
			if e := (*domain.Error)(nil); errors.As(err, &e) {
				return false, e.With("halted_by", w.HaltedBy)
			}
			if err != nil || !takeOver {
				return false, err
			}
		}
		now := store.Now()
		w.HaltedAt, w.HaltedBy, w.HaltReason = &now, actorID(a), reason
		return true, nil
	})
}

func (s *Service) ResumeWorkspace(ctx context.Context, a domain.Actor) (domain.Workspace, error) {
	return s.changeHalt(ctx, a, store.EventWorkspaceResumed, func(tx pgx.Tx, a domain.Actor, caller []node, w *domain.Workspace) (changed bool, err error) {
		if w.HaltedAt == nil {
			return false, nil
		}
		setter, err := setterPath(ctx, tx, a.WorkspaceID, w.HaltedBy)
		if err != nil {
			return false, err
		}
		if err := checkLift(a, caller, w.HaltedBy, setter); err != nil {
			return false, err
		}
		w.HaltedAt, w.HaltedBy, w.HaltReason = nil, "", ""
		return true, nil
	})
}

type haltChange func(tx pgx.Tx, a domain.Actor, caller []node, w *domain.Workspace) (changed bool, err error)

// loadHalter loads the workspace and checks that the caller may halt or resume it. The returned
// actor holds only what the caller holds now.
func loadHalter(ctx context.Context, q domain.Querier, a domain.Actor) (now domain.Actor, caller []node, w domain.Workspace, err error) {
	fam, err := loadFamily(ctx, q, a, false, callerID(a))
	if err != nil {
		return a, nil, w, err
	}
	caller = fam.path(callerID(a))
	if err := requireActive(a, caller); err != nil {
		return a, nil, w, err
	}
	a = narrowed(a, caller)
	return a, caller, fam.workspace, a.Require(domain.ScopeAgentsManage)
}

func (s *Service) changeHalt(ctx context.Context, a domain.Actor, event string, change haltChange) (domain.Workspace, error) {
	var out domain.Workspace
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		// Check before the gate, so that a refused caller holds up nobody, and again behind it.
		if _, _, _, err := loadHalter(ctx, tx, a); err != nil {
			return err
		}
		if err := passGates(ctx, tx, a.WorkspaceID, a.WorkspaceID, callerID(a)); err != nil {
			return err
		}
		a, caller, w, err := loadHalter(ctx, tx, a)
		if err != nil {
			return err
		}
		changed, err := change(tx, a, caller, &w)
		if err != nil {
			return err
		}
		if out = w; !changed {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE lf.workspaces SET halted_at = $2, halted_by = $3, halt_reason = $4 WHERE id = $1`,
			a.WorkspaceID, w.HaltedAt, nullable(w.HaltedBy), nullable(w.HaltReason)); err != nil {
			return err
		}
		_, err = store.Append(ctx, tx, a.WorkspaceID, event, a.WorkspaceID, actorID(a), w)
		return err
	})
	return out, err
}

func (s *Service) CreateWorkspace(ctx context.Context, operator domain.Actor, name string, metadata domain.Metadata) (domain.Workspace, error) {
	var out domain.Workspace
	if err := requireOperator(operator); err != nil {
		return out, err
	}
	name, err := checkName("name", name)
	if err != nil {
		return out, err
	}
	w := domain.Workspace{ID: store.NewID(store.PrefixWorkspace), Name: name, Metadata: orEmpty(metadata), CreatedAt: store.Now()}
	err = s.db.InSystem(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO lf.workspaces (id, name, metadata, created_at) VALUES ($1, $2, $3, $4)`,
			w.ID, w.Name, w.Metadata, w.CreatedAt); err != nil {
			return err
		}
		_, err := store.Append(ctx, tx, w.ID, eventWorkspaceCreated, w.ID, actorID(operator), w)
		return err
	})
	if err != nil {
		return out, store.ClientError(err)
	}
	return w, nil
}

func (s *Service) ListWorkspaces(ctx context.Context, operator domain.Actor, o domain.ListOptions) (domain.Page[domain.Workspace], error) {
	var out domain.Page[domain.Workspace]
	if err := requireOperator(operator); err != nil {
		return out, err
	}
	size := o.Size()
	err := s.db.InSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+workspaceColumns+` FROM lf.workspaces w WHERE $1 = '' OR w.id < $1 ORDER BY w.id DESC LIMIT $2`, o.Cursor, size+1)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (w domain.Workspace, err error) {
			return w, row.Scan(workspaceFields(&w)...)
		})
		out = page(list, size, func(w domain.Workspace) string { return w.ID })
		return err
	})
	return out, store.ClientError(err)
}

// Usage counts what was created in the period. An agent is active if it asked to move money.
func (s *Service) Usage(ctx context.Context, operator domain.Actor, workspaceID string, from, to time.Time) (domain.Usage, error) {
	out := domain.Usage{WorkspaceID: workspaceID, From: from.UTC(), To: to.UTC()}
	if err := requireOperator(operator); err != nil {
		return out, err
	}
	if !from.Before(to) {
		return out, domain.Invalid("from must be before to")
	}
	err := s.read(ctx, domain.Actor{WorkspaceID: workspaceID, Operator: true}, func(tx pgx.Tx) error {
		if _, err := loadFamily(ctx, tx, domain.Actor{WorkspaceID: workspaceID}, false); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM lf.transfers WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
			(SELECT count(DISTINCT m.principal_id) FROM lf.admissions m JOIN lf.principals p ON p.id = m.principal_id AND p.kind = 'agent'
				WHERE m.workspace_id = $1 AND m.created_at >= $2 AND m.created_at < $3),
			(SELECT count(*) FROM lf.accounts WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3),
			(SELECT count(*) FROM lf.admissions WHERE workspace_id = $1 AND decision = 'denied' AND created_at >= $2 AND created_at < $3),
			(SELECT count(*) FROM lf.approvals WHERE workspace_id = $1 AND created_at >= $2 AND created_at < $3)`,
			workspaceID, from, to).Scan(&out.Transfers, &out.ActiveAgents, &out.Accounts, &out.PolicyDenials, &out.ApprovalsAsked)
	})
	return out, err
}
