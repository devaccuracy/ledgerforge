package policy

import (
	"net/http"
	"slices"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// covers reports whether holding scopes includes scope. "*" covers everything except the scopes
// that must be granted by name.
func covers(held []string, scope string) bool {
	return domain.Actor{Principal: domain.Principal{Scopes: held}}.Can(scope)
}

// cleanScopes validates, sorts and deduplicates scopes. It never returns nil.
func cleanScopes(scopes []string) ([]string, error) {
	out := append([]string{}, scopes...)
	for _, scope := range out {
		if scope != domain.ScopeAll && !slices.Contains(domain.AllScopes, scope) {
			return nil, domain.Invalid("unknown scope %q", scope).With("field", "scopes")
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// humanScopes can never be held by an agent or by anything below one: with them an agent could
// create authority outside its own tree, or approve payments.
var humanScopes = []string{domain.ScopeAgentsManage, domain.ScopeApprovalsDecide}

// effectiveScopes intersects scopes along the path. humanScopes are dropped below any agent,
// whatever the stored rows say. A person's scopes arrive with each request and are not stored,
// so they limit what the person can grant, but not what its children hold afterwards.
func effectiveScopes(path []node) []string {
	if len(path) == 0 {
		return []string{}
	}
	last := path[len(path)-1].Principal
	limits := slices.DeleteFunc(slices.Clone(path), func(n node) bool { return isPerson(n.Principal) && n.Principal.ID != last.ID })
	held := slices.Clone(limits[0].Principal.Scopes)
	if slices.ContainsFunc(path, func(n node) bool { return n.Principal.Kind == domain.PrincipalAgent }) {
		held = slices.DeleteFunc(held, func(scope string) bool { return slices.Contains(humanScopes, scope) })
	}
	for _, n := range limits[1:] {
		var next []string
		for _, scope := range append([]string{domain.ScopeAll}, domain.AllScopes...) {
			if slices.Contains(next, domain.ScopeAll) && covers(next, scope) {
				continue // already said by "*"
			}
			if covers(held, scope) && covers(n.Principal.Scopes, scope) {
				next = append(next, scope)
			}
		}
		held = next
	}
	return append([]string{}, held...)
}

// narrowed limits the caller to what its path holds. A person that an operator acts for holds
// the scopes of its request instead.
func narrowed(a domain.Actor, path []node) domain.Actor {
	if !a.Operator && !(isPerson(a.Principal) && a.KeyID == "") {
		a.Principal.Scopes = effectiveScopes(append(slices.Clone(path), node{Principal: a.Principal}))
	}
	return a
}

// checkGrant refuses scopes that the parent or the caller does not hold. Only an operator grants
// approvals:decide: otherwise a requester could make itself an approver.
func checkGrant(a domain.Actor, scopes []string, parent []node) error {
	if len(parent) > 0 {
		held := effectiveScopes(append(slices.Clone(parent), node{Principal: domain.Principal{Scopes: scopes}}))
		for _, scope := range scopes {
			if !covers(held, scope) {
				return domain.E(http.StatusUnprocessableEntity, domain.CodeScopeExceedsParent,
					"the parent does not hold the %s scope", scope).
					With("scope", scope).With("principal_id", parent[len(parent)-1].Principal.ID)
			}
		}
	}
	for _, scope := range scopes {
		if scope == domain.ScopeApprovalsDecide && !a.Operator {
			return domain.Forbidden("only an operator can grant the %s scope", scope).With("scope", scope)
		}
		if !a.Can(scope) {
			return domain.Forbidden("you cannot grant the %s scope, because you do not hold it", scope).With("required_scope", scope)
		}
	}
	return nil
}
