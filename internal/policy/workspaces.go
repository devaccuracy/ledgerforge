package policy

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

func (s *Service) GetWorkspace(ctx context.Context, a domain.Actor) (domain.Workspace, error) {
	var out domain.Workspace
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		fam, err := loadFamily(ctx, tx, a.WorkspaceID, false)
		out = fam.workspace
		return err
	})
	return out, err
}

// HaltWorkspace returns once every transfer that was already admitted has finished.
func (s *Service) HaltWorkspace(ctx context.Context, a domain.Actor, reason string) (domain.Workspace, error) {
	if err := checkReason(reason); err != nil {
		return domain.Workspace{}, err
	}
	return s.changeHalt(ctx, a, store.EventWorkspaceHalted, func(w *domain.Workspace, lift func() error) (changed bool, err error) {
		if w.HaltedAt != nil && (w.HaltedBy == actorID(a) || lift() != nil) {
			return false, nil // as for a freeze, a halt the caller could not lift stays as it is
		}
		now := store.Now()
		w.HaltedAt, w.HaltedBy, w.HaltReason = &now, actorID(a), reason
		return true, nil
	})
}

func (s *Service) ResumeWorkspace(ctx context.Context, a domain.Actor) (domain.Workspace, error) {
	return s.changeHalt(ctx, a, store.EventWorkspaceResumed, func(w *domain.Workspace, lift func() error) (changed bool, err error) {
		if w.HaltedAt == nil {
			return false, nil
		}
		if err := lift(); err != nil {
			return false, err
		}
		w.HaltedAt, w.HaltedBy, w.HaltReason = nil, "", ""
		return true, nil
	})
}

func (s *Service) changeHalt(ctx context.Context, a domain.Actor, event string, change func(w *domain.Workspace, lift func() error) (bool, error)) (domain.Workspace, error) {
	var out domain.Workspace
	if err := a.Require(domain.ScopeAgentsManage); err != nil {
		return out, err
	}
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		if err := gateExclusive(ctx, tx, a.WorkspaceID); err != nil {
			return err
		}
		fam, err := loadFamily(ctx, tx, a.WorkspaceID, false, callerID(a))
		if err != nil {
			return err
		}
		caller := fam.path(callerID(a))
		if err := requireActive(a, caller); err != nil {
			return err
		}
		out = fam.workspace
		changed, err := change(&out, func() error {
			setter, err := setterPath(ctx, tx, a.WorkspaceID, out.HaltedBy)
			if err != nil {
				return err
			}
			return checkLift(a, caller, out.HaltedBy, setter)
		})
		if err != nil || !changed {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE lf.workspaces SET halted_at = $2, halted_by = $3, halt_reason = $4 WHERE id = $1`,
			a.WorkspaceID, out.HaltedAt, nullable(out.HaltedBy), nullable(out.HaltReason)); err != nil {
			return err
		}
		_, err = store.Append(ctx, tx, a.WorkspaceID, event, a.WorkspaceID, actorID(a), out)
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
		return out, clientError(err)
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
	return out, clientError(err)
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
		if _, err := loadFamily(ctx, tx, workspaceID, false); err != nil {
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
