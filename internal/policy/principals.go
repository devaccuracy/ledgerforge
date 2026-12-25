package policy

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const maxLevels = 8 // levels in a delegation tree, so the deepest principal has depth 7

func (s *Service) CreatePrincipal(ctx context.Context, a domain.Actor, in domain.CreatePrincipal) (domain.Principal, error) {
	var out domain.Principal
	manage := a.Can(domain.ScopeAgentsManage)
	if !manage {
		if err := a.Require(domain.ScopeAgentsDelegate); err != nil {
			return out, err
		}
		if in.ParentID == "" {
			in.ParentID = a.Principal.ID
		}
		if in.ParentID != a.Principal.ID {
			return out, domain.Forbidden("%s creates children under yourself only", domain.ScopeAgentsDelegate).
				With("required_scope", domain.ScopeAgentsManage)
		}
	}
	name, err := checkName("name", in.Name)
	if err != nil {
		return out, err
	}
	switch in.Kind {
	case "":
		in.Kind = domain.PrincipalAgent
	case domain.PrincipalAgent, domain.PrincipalService, domain.PrincipalHuman:
	default:
		return out, domain.Invalid("kind must be agent, service or human").With("field", "kind")
	}
	if len(in.ExternalID) > 200 {
		return out, domain.Invalid("external_id can have at most 200 characters").With("field", "external_id")
	}
	if in.Kind == domain.PrincipalHuman && in.ExternalID != "" && !a.Operator {
		// ActAsHuman finds people by external_id, so claiming one would capture that person.
		return out, domain.Forbidden("only an operator can create a human with an external_id")
	}
	scopes, err := cleanScopes(in.Scopes)
	if err != nil {
		return out, err
	}

	err = s.write(ctx, a, func(tx pgx.Tx) error {
		fam, err := loadFamily(ctx, tx, a.WorkspaceID, false, in.ParentID, callerID(a))
		if err != nil {
			return err
		}
		if err := requireActive(a, fam.path(callerID(a))); err != nil {
			return err
		}
		parent := fam.path(in.ParentID)
		p := domain.Principal{
			ID: store.NewID(store.PrefixPrincipal), Kind: in.Kind, Name: name, ExternalID: in.ExternalID,
			ParentID: in.ParentID, Scopes: scopes, Status: domain.PrincipalActive, Metadata: orEmpty(in.Metadata), CreatedAt: store.Now(),
		}
		p.RootID = p.ID
		if len(parent) > 0 {
			p.RootID, p.Depth = parent[0].Principal.ID, len(parent)
			for _, n := range parent {
				if n.Principal.Status == domain.PrincipalRevoked {
					return domain.E(http.StatusConflict, domain.CodeInvalidState, "principal %s is revoked and cannot have new children", n.Principal.ID)
				}
			}
			if len(parent) >= maxLevels {
				return domain.Invalid("a delegation tree can have at most %d levels", maxLevels).With("field", "parent_id")
			}
		}
		if err := checkGrant(a, scopes, parent); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO lf.principals (id, workspace_id, kind, name, external_id, parent_id, root_id, depth, scopes, metadata, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			p.ID, a.WorkspaceID, p.Kind, p.Name, nullable(p.ExternalID), nullable(p.ParentID), p.RootID, p.Depth, p.Scopes, p.Metadata, p.CreatedAt)
		if store.IsUnique(err, "") {
			return domain.E(http.StatusConflict, domain.CodeConflict, "a %s with external_id %q already exists", p.Kind, p.ExternalID).
				With("field", "external_id")
		}
		if err != nil {
			return err
		}
		if _, err := store.Append(ctx, tx, a.WorkspaceID, store.EventAgentCreated, p.ID, actorID(a), p); err != nil {
			return err
		}
		if in.Policy != nil {
			if _, err := savePolicy(ctx, tx, a, node{Principal: p}, parent, *in.Policy); err != nil {
				return err
			}
		}
		out = p
		return nil
	})
	return out, err
}

func (s *Service) GetPrincipal(ctx context.Context, a domain.Actor, id string) (domain.Principal, error) {
	var out domain.Principal
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		path, err := loadReadable(ctx, tx, a, id)
		if err == nil {
			out = path[len(path)-1].Principal
		}
		return err
	})
	return out, err
}

func loadReadable(ctx context.Context, q domain.Querier, a domain.Actor, id string) ([]node, error) {
	if id == "" {
		return nil, domain.Invalid("a principal is required")
	}
	fam, err := loadFamily(ctx, q, a.WorkspaceID, false, id)
	if err != nil {
		return nil, err
	}
	path := fam.path(id)
	return path, requireRead(a, path)
}

func (s *Service) ListPrincipals(ctx context.Context, a domain.Actor, f domain.PrincipalFilter) (domain.Page[domain.Principal], error) {
	var out domain.Page[domain.Principal]
	size := f.Size()
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, subtreeCTE+`
			SELECT `+principalColumns+` FROM lf.principals p
			WHERE p.workspace_id = $1 AND ($2 = '' OR p.id IN (SELECT id FROM subtree))
			  AND ($3 = '' OR p.kind = $3) AND ($4 = '' OR p.parent_id = $4) AND ($5 = '' OR p.root_id = $5)
			  AND ($6 = '' OR p.id < $6)
			ORDER BY p.id DESC LIMIT $7`,
			a.WorkspaceID, visibleTo(a, domain.ScopeAgentsRead), string(f.Kind), f.ParentID, f.RootID, f.Cursor, size+1)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p domain.Principal, err error) {
			return p, row.Scan(principalFields(&p)...)
		})
		out = page(list, size, func(p domain.Principal) string { return p.ID })
		return err
	})
	return out, err
}

// checkLift decides whether a caller may lift, or take over, a freeze or halt set by setter.
// setterPath is the setter's delegation path, empty for an operator.
func checkLift(a domain.Actor, caller []node, setter string, setterPath []node) error {
	switch {
	case a.Operator:
		return nil
	case setter == operatorID:
		return domain.Forbidden("an operator set this, so only an operator can lift it").With("set_by", setter)
	case setter != a.Principal.ID && containsPrincipal(caller, setter):
		return domain.Forbidden("your ancestor %s set this, so you cannot lift it", setter).With("set_by", setter)
	case !a.Can(domain.ScopeAgentsManage) && !containsPrincipal(setterPath, a.Principal.ID):
		return domain.Forbidden("%s set this, and it is not you or your descendant", setter).With("set_by", setter)
	}
	return nil
}

// setterPath loads the path of whoever set a freeze or halt.
func setterPath(ctx context.Context, q domain.Querier, ws, setter string) ([]node, error) {
	if setter == "" || setter == operatorID {
		return nil, nil
	}
	fam, err := loadFamily(ctx, q, ws, false, setter)
	return fam.path(setter), err
}

// checkUnfreeze adds to checkLift that nobody can lift a freeze that covers themselves.
func checkUnfreeze(ctx context.Context, q domain.Querier, a domain.Actor, caller []node, target domain.Principal) error {
	if !a.Operator && containsPrincipal(caller, target.ID) {
		return domain.Forbidden("nobody can lift a freeze on themselves or on their ancestors")
	}
	setter, err := setterPath(ctx, q, a.WorkspaceID, target.FrozenBy)
	if err != nil {
		return err
	}
	return checkLift(a, caller, target.FrozenBy, setter)
}

// FreezePrincipal returns once every transfer that was already admitted below id has finished.
// Freezing again keeps the first freeze, unless the caller could lift it: then the caller's
// freeze replaces it, so that a weaker freeze cannot shield a principal from a stronger one.
func (s *Service) FreezePrincipal(ctx context.Context, a domain.Actor, id, reason string) (domain.Principal, error) {
	var out domain.Principal
	if err := checkReason(reason); err != nil {
		return out, err
	}
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		if err := gateManaged(ctx, tx, a, id); err != nil {
			return err
		}
		fam, err := loadFamily(ctx, tx, a.WorkspaceID, false, id, callerID(a))
		if err != nil {
			return err
		}
		path, caller := fam.path(id), fam.path(callerID(a))
		if id != callerID(a) { // anyone may freeze itself
			if err := requireActive(a, caller); err != nil {
				return err
			}
			if err := requireManage(a, path); err != nil {
				return err
			}
		}
		p := path[len(path)-1].Principal
		switch p.Status {
		case domain.PrincipalRevoked:
			return revokedState(p.ID)
		case domain.PrincipalFrozen:
			if p.FrozenBy == actorID(a) || checkUnfreeze(ctx, tx, a, caller, p) != nil {
				out = p
				return nil
			}
		}
		now := store.Now()
		p.Status, p.FrozenBy, p.FrozenReason, p.FrozenAt = domain.PrincipalFrozen, actorID(a), reason, &now
		if err := saveStatus(ctx, tx, a, p, store.EventAgentFrozen); err != nil {
			return err
		}
		out = p
		return nil
	})
	return out, err
}

func (s *Service) UnfreezePrincipal(ctx context.Context, a domain.Actor, id string) (domain.Principal, error) {
	var out domain.Principal
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		if err := gateManaged(ctx, tx, a, id); err != nil {
			return err
		}
		fam, path, err := loadManaged(ctx, tx, a, id)
		if err != nil {
			return err
		}
		p := path[len(path)-1].Principal
		switch p.Status {
		case domain.PrincipalRevoked:
			return revokedState(p.ID)
		case domain.PrincipalActive:
			out = p
			return nil
		}
		if err := checkUnfreeze(ctx, tx, a, fam.path(callerID(a)), p); err != nil {
			return err
		}
		p.Status, p.FrozenBy, p.FrozenReason, p.FrozenAt = domain.PrincipalActive, "", "", nil
		if err := saveStatus(ctx, tx, a, p, store.EventAgentUnfrozen); err != nil {
			return err
		}
		out = p
		return nil
	})
	return out, err
}

func revokedState(id string) error {
	return domain.E(http.StatusConflict, domain.CodeInvalidState, "principal %s is permanently revoked", id).With("status", domain.PrincipalRevoked)
}

func saveStatus(ctx context.Context, tx pgx.Tx, a domain.Actor, p domain.Principal, event string) error {
	_, err := tx.Exec(ctx, `UPDATE lf.principals SET status = $3, frozen_by = $4, frozen_reason = $5, frozen_at = $6
		WHERE workspace_id = $1 AND id = $2`, a.WorkspaceID, p.ID, p.Status, nullable(p.FrozenBy), nullable(p.FrozenReason), p.FrozenAt)
	if err != nil {
		return err
	}
	_, err = store.Append(ctx, tx, a.WorkspaceID, event, p.ID, actorID(a), p)
	return err
}

// RevokePrincipal marks the whole subtree revoked and revokes its keys. Descendants would be
// refused through their ancestor anyway; marking them makes lists tell the truth.
func (s *Service) RevokePrincipal(ctx context.Context, a domain.Actor, id string) (domain.Principal, error) {
	var out domain.Principal
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		// Holding this gate means nothing below id is in progress, so no other gate is needed.
		if err := gateManaged(ctx, tx, a, id); err != nil {
			return err
		}
		_, path, err := loadManaged(ctx, tx, a, id)
		if err != nil {
			return err
		}
		out = path[len(path)-1].Principal
		if out.Status == domain.PrincipalRevoked {
			return nil
		}
		rows, err := tx.Query(ctx, subtreeCTE+`
			UPDATE lf.principals p SET status = 'revoked'
			WHERE p.workspace_id = $1 AND p.id IN (SELECT id FROM subtree) AND p.status <> 'revoked'
			RETURNING `+principalColumns, a.WorkspaceID, id)
		if err != nil {
			return err
		}
		revoked, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p domain.Principal, err error) {
			return p, row.Scan(principalFields(&p)...)
		})
		if err != nil {
			return err
		}
		for _, p := range revoked {
			if p.ID == id {
				out = p
			}
			if _, err := store.Append(ctx, tx, a.WorkspaceID, store.EventAgentRevoked, p.ID, actorID(a), p); err != nil {
				return err
			}
		}
		rows, err = tx.Query(ctx, subtreeCTE+`
			UPDATE lf.api_keys k SET revoked_at = $3
			WHERE k.workspace_id = $1 AND k.principal_id IN (SELECT id FROM subtree) AND k.revoked_at IS NULL
			RETURNING `+keyColumns, a.WorkspaceID, id, store.Now())
		if err != nil {
			return err
		}
		keys, err := pgx.CollectRows(rows, scanKey)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if _, err := store.Append(ctx, tx, a.WorkspaceID, store.EventKeyRevoked, k.ID, actorID(a), k); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}
