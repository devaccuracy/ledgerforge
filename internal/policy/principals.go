package policy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"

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
	if in.Kind == domain.PrincipalAgent {
		for _, scope := range humanScopes {
			if slices.Contains(scopes, scope) {
				return out, domain.Invalid("an agent can never hold %s", scope).With("field", "scopes").With("scope", scope)
			}
		}
	}

	err = s.write(ctx, a, func(tx pgx.Tx) error {
		if err := passGates(ctx, tx, a.WorkspaceID, "", in.ParentID, callerID(a)); err != nil {
			return err
		}
		fam, err := loadFamily(ctx, tx, a, false, in.ParentID, callerID(a))
		if err != nil {
			return err
		}
		caller, parent := fam.path(callerID(a)), fam.path(in.ParentID)
		if err := requireActive(a, caller); err != nil {
			return err
		}
		a := narrowed(a, caller)
		if !a.Can(domain.ScopeAgentsManage) && (in.ParentID != a.Principal.ID || !a.Can(domain.ScopeAgentsDelegate)) {
			return a.Require(domain.ScopeAgentsManage)
		}
		if err := requireOwnTree(a, caller, parent); err != nil {
			return err
		}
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
	fam, err := loadFamily(ctx, q, a, false, id)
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

// freeManager reports whether agents:manage gives authority over stops set by others. It does not
// for a caller bound by a policy, which could otherwise lift what was meant to stop it.
func freeManager(scopes []string, path []node) bool {
	return covers(scopes, domain.ScopeAgentsManage) && !hasPolicy(path)
}

// maybeManager is freeManager for someone who is not the caller. What a person held in the request
// that set the stop is not known, so a person counts as one.
func maybeManager(path []node) bool {
	person := len(path) > 0 && isPerson(path[len(path)-1].Principal)
	return !hasPolicy(path) && (person || covers(effectiveScopes(path), domain.ScopeAgentsManage))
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
		return domain.Forbidden("your ancestor %s set this, so you cannot lift it", setterLabel(setterPath)).With("set_by", setter)
	case !freeManager(a.Principal.Scopes, caller) && !containsPrincipal(setterPath, a.Principal.ID):
		return domain.Forbidden("%s set this, and it is not you or your descendant", setterLabel(setterPath)).With("set_by", setter)
	}
	return nil
}

// outranks reports whether a caller has authority over whoever set a freeze or halt: an operator
// over everyone, an ancestor over its descendants, and a free manager over anyone who is neither a
// free manager nor the caller's own ancestor. Two free managers do not outrank each other.
func outranks(a domain.Actor, caller []node, setter string, setterPath []node) bool {
	switch {
	case a.Operator:
		return true
	case setter == operatorID:
		return false
	case delegated(a, setterPath):
		return true
	case containsPrincipal(caller, setter):
		return false
	}
	return freeManager(a.Principal.Scopes, caller) && !maybeManager(setterPath)
}

// checkTakeOver decides what happens to a second freeze or halt. Repeating one's own changes
// nothing. A stronger caller takes over, so that the first setter can no longer lift it. Anyone
// else is told who set it, because their own freeze would otherwise be lost silently.
func checkTakeOver(ctx context.Context, q domain.Querier, a domain.Actor, caller []node, what, setter string) (takeOver bool, err error) {
	if setter == actorID(a) {
		return false, nil
	}
	path, err := setterPath(ctx, q, a.WorkspaceID, setter)
	if err != nil {
		return false, err
	}
	if !outranks(a, caller, setter, path) {
		return false, domain.E(http.StatusConflict, domain.CodeInvalidState, "%s was already stopped by %s, over whom you have no authority", what, setterLabel(path))
	}
	return true, nil
}

// setterPath loads the path of whoever set a freeze or halt.
func setterPath(ctx context.Context, q domain.Querier, ws, setter string) ([]node, error) {
	if setter == "" || setter == operatorID {
		return nil, nil
	}
	fam, err := loadFamily(ctx, q, domain.Actor{WorkspaceID: ws}, false, setter)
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
// The strongest freeze is kept; see checkTakeOver.
func (s *Service) FreezePrincipal(ctx context.Context, a domain.Actor, id, reason string) (domain.Principal, error) {
	var out domain.Principal
	if err := checkReason(reason); err != nil {
		return out, err
	}
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		if id != "" && id == callerID(a) { // anyone may freeze itself, whatever its state and scopes
			if err := passGates(ctx, tx, a.WorkspaceID, id, id); err != nil {
				return err
			}
		} else if err := gateManaged(ctx, tx, a, id); err != nil {
			return err
		}
		fam, err := loadFamily(ctx, tx, a, false, id, callerID(a))
		if err != nil {
			return err
		}
		path, caller := fam.path(id), fam.path(callerID(a))
		a := narrowed(a, caller)
		if id != callerID(a) {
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
			takeOver, err := checkTakeOver(ctx, tx, a, caller, label(p), p.FrozenBy)
			if e := (*domain.Error)(nil); errors.As(err, &e) {
				return e.With("status", p.Status).With("frozen_by", p.FrozenBy)
			}
			if err != nil {
				return err
			}
			if !takeOver {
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
		a, caller, path, err := loadManaged(ctx, tx, a, id)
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
		if err := checkUnfreeze(ctx, tx, a, caller, p); err != nil {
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
		// Holding this gate means nothing below id is in progress, so the gates of
		// its descendants are not needed.
		if err := gateLasting(ctx, tx, a, id); err != nil {
			return err
		}
		_, _, path, err := loadManaged(ctx, tx, a, id)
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
		if err := disableEndpoints(ctx, tx, a, id); err != nil {
			return err
		}
		for _, p := range revoked {
			if !a.Operator && isPerson(p) {
				return errPeople()
			}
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

// disableEndpoints stops the webhook endpoints that id or its descendants created: they would go
// on sending every event to whoever holds them. The event has the payload of a change made
// through the webhook service.
func disableEndpoints(ctx context.Context, tx pgx.Tx, a domain.Actor, id string) error {
	rows, err := tx.Query(ctx, subtreeCTE+`
		UPDATE lf.webhook_endpoints w SET enabled = false
		WHERE w.workspace_id = $1 AND w.enabled AND EXISTS (SELECT 1 FROM lf.events e
			WHERE e.workspace_id = $1 AND e.subject_type = 'webhook' AND e.subject_id = w.id
				AND e.type = $3 AND e.actor_id IN (SELECT id FROM subtree))
		RETURNING w.id, w.url, w.event_types, w.created_at`, a.WorkspaceID, id, store.EventWebhookCreated)
	if err != nil {
		return err
	}
	endpoints, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (e domain.WebhookEndpoint, err error) {
		return e, row.Scan(&e.ID, &e.URL, &e.EventTypes, &e.CreatedAt)
	})
	if err != nil {
		return err
	}
	for _, e := range endpoints {
		host := "" // only this part of the URL is journaled, because the rest may hold a token
		if u, err := url.Parse(e.URL); err == nil {
			host = u.Host
		}
		payload := map[string]any{"id": e.ID, "host": host, "event_types": e.EventTypes, "enabled": false, "created_at": e.CreatedAt.UTC()}
		if _, err := store.Append(ctx, tx, a.WorkspaceID, store.EventWebhookUpdated, e.ID, actorID(a), payload); err != nil {
			return err
		}
	}
	return nil
}
