// Package policy owns principals, scopes, keys, spending policies, budgets, approvals and the
// kill switch. evaluate makes every spending decision and touches no database; the rest of the
// package loads its input, charges budgets and records what was decided.
//
// # Freeze and halt against transfers in progress
//
// Every principal and workspace has a gate: a transaction-level advisory lock. Anything that
// moves money (LockBudgets, Admit, CheckSettle, DecideApproval) takes the gates of the workspace and of every
// principal on the paths involved in SHARED mode, and only then reads their rows, also FOR SHARE.
// Freeze, revoke (of a principal or a key), halt and policy changes take the one gate they change in EXCLUSIVE mode. Like
// everything else that changes authority, they also take the gates of the caller's own path in
// SHARED mode, so that no action of a caller can outlive its revocation or freeze.
//
//   - A freeze therefore waits for transfers that already passed the gate, and they commit first.
//     Every transfer that reaches the gate later reads the committed freeze. Once
//     FreezePrincipal returns, nothing below that principal can still commit.
//   - Row locks alone would be correct but unfair: PostgreSQL lets new FOR SHARE lockers join
//     while an UPDATE waits, so steady traffic could hold off a freeze forever. Advisory locks
//     queue, so a waiting freeze blocks newcomers and is bounded by the transactions in flight.
//   - FOR SHARE is kept because it also covers a writer that does not know about the gates.
//
// Gates sit between steps 2 and 3 of the lock order in internal/domain/ports.go: transfer,
// approval, gates (workspace first, then principals by ID), policy_usage, accounts. One
// statement takes all gates of a transaction in that order. A transaction holding an exclusive
// gate never waits for a transfer, approval, usage or account row, so it cannot close a cycle.
package policy

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// Event types this package needs beyond the shared list in internal/store.
const (
	eventAgentUpdated     = "agent.updated"
	eventWorkspaceCreated = "workspace.created"
	eventApprovalCanceled = "approval.canceled"
)

const operatorID = "operator"

// Service implements domain.AgentService and domain.Admitter.
type Service struct {
	db      *store.DB
	settler domain.Settler
}

var (
	_ domain.AgentService = (*Service)(nil)
	_ domain.Admitter     = (*Service)(nil)
)

func New(db *store.DB) *Service { return &Service{db: db} }

// UseSettler connects the ledger. Call it once, before serving requests.
func (s *Service) UseSettler(settler domain.Settler) { s.settler = settler }

// write and read run fn in the actor's workspace.
func (s *Service) write(ctx context.Context, a domain.Actor, fn func(pgx.Tx) error) error {
	if a.WorkspaceID == "" {
		return domain.Invalid("a workspace is required")
	}
	return store.ClientError(s.db.InWorkspace(ctx, a.WorkspaceID, fn))
}

func (s *Service) read(ctx context.Context, a domain.Actor, fn func(pgx.Tx) error) error {
	if a.WorkspaceID == "" {
		return domain.Invalid("a workspace is required")
	}
	return store.ClientError(s.db.ReadWorkspace(ctx, a.WorkspaceID, fn))
}

// actorID names the actor in events. An operator is always "operator", so that a freeze it sets
// can be told apart from one set by a principal.
func actorID(a domain.Actor) string {
	if a.Operator {
		return operatorID
	}
	return a.Principal.ID
}

func requireOperator(a domain.Actor) error {
	if !a.Operator {
		return domain.Forbidden("only an operator can do this")
	}
	return nil
}

func checkName(field, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 200 {
		return "", domain.Invalid("%s must have 1 to 200 characters", field).With("field", field)
	}
	return name, nil
}

func checkReason(reason string) error {
	if utf8.RuneCountInString(reason) > 1000 {
		return domain.Invalid("reason can have at most 1000 characters").With("field", "reason")
	}
	return nil
}

const principalColumns = `p.id, p.kind, p.name, COALESCE(p.external_id, ''), COALESCE(p.parent_id, ''), p.root_id, p.depth,
	p.scopes, p.status, COALESCE(p.frozen_by, ''), COALESCE(p.frozen_reason, ''), p.frozen_at, p.metadata, p.created_at`

func principalFields(p *domain.Principal) []any {
	return []any{&p.ID, &p.Kind, &p.Name, &p.ExternalID, &p.ParentID, &p.RootID, &p.Depth,
		&p.Scopes, &p.Status, &p.FrozenBy, &p.FrozenReason, &p.FrozenAt, &p.Metadata, &p.CreatedAt}
}

const workspaceColumns = `w.id, w.name, w.halted_at, COALESCE(w.halted_by, ''), COALESCE(w.halt_reason, ''), w.metadata, w.created_at`

func workspaceFields(w *domain.Workspace) []any {
	return []any{&w.ID, &w.Name, &w.HaltedAt, &w.HaltedBy, &w.HaltReason, &w.Metadata, &w.CreatedAt}
}

// pathCTE selects the IDs of the principals in $2 and all of their ancestors in workspace $1.
// Ancestry is immutable, so reading it needs no lock.
const pathCTE = `WITH RECURSIVE path AS (
		SELECT id, parent_id FROM lf.principals WHERE workspace_id = $1 AND id = ANY($2::text[])
		UNION
		SELECT p.id, p.parent_id FROM lf.principals p JOIN path c ON p.workspace_id = $1 AND p.id = c.parent_id
	) `

const gateSeed = `7810758464529655` // keeps gates apart from other advisory locks

// passGates takes the gates of the workspace and of every principal on the given paths in
// shared mode, except for the one named exclusive, if any. Taking all of them in one ordered
// pass, whatever their mode, is what rules out deadlocks between gates.
func passGates(ctx context.Context, q domain.Querier, ws, exclusive string, principals ...string) error {
	_, err := q.Exec(ctx, pathCTE+`
		SELECT CASE WHEN id = $3 THEN pg_advisory_xact_lock(hashtextextended(id, `+gateSeed+`))
			ELSE pg_advisory_xact_lock_shared(hashtextextended(id, `+gateSeed+`)) END
		FROM (SELECT 0 AS step, $1::text AS id UNION ALL SELECT 1, id FROM path ORDER BY step, id) gates`, ws, principals, exclusive)
	return err
}

// family holds a workspace and some principals together with all of their ancestors.
type family struct {
	workspace domain.Workspace
	nodes     map[string]node
}

// path returns the delegation path of id, root first. It is empty for an unknown principal.
func (f family) path(id string) []node {
	var out []node
	for n, ok := f.nodes[id]; ok; n, ok = f.nodes[n.Principal.ParentID] {
		out = append(out, n)
	}
	slices.Reverse(out)
	return out
}

// loadFamily reads principals, their ancestors and all their policies in one statement. With
// lock it first passes the gates and holds the rows FOR SHARE; see the package comment.
//
// The same statement refuses an actor whose key was revoked or has expired since it was
// authenticated. RevokeKey takes the owner's gate, so behind the gates the answer is final.
func loadFamily(ctx context.Context, q domain.Querier, a domain.Actor, lock bool, principals ...string) (family, error) {
	ws := a.WorkspaceID
	f := family{nodes: map[string]node{}}
	principals = slices.DeleteFunc(slices.Clone(principals), func(id string) bool { return id == "" })
	workspaceLock, rowLock := "", ""
	if lock {
		workspaceLock, rowLock = " FOR SHARE", " FOR SHARE OF w, p"
		if err := passGates(ctx, q, ws, "", append([]string{}, principals...)...); err != nil {
			return f, err
		}
	}
	if len(principals) == 0 {
		err := q.QueryRow(ctx, `SELECT `+workspaceColumns+` FROM lf.workspaces w WHERE w.id = $1`+workspaceLock, ws).
			Scan(workspaceFields(&f.workspace)...)
		if errors.Is(err, pgx.ErrNoRows) {
			err = domain.NotFound("workspace", ws)
		}
		return f, err
	}
	rows, err := q.Query(ctx, pathCTE+`
		SELECT $3 = '' OR EXISTS (SELECT 1 FROM lf.api_keys k WHERE k.workspace_id = $1 AND k.id = $3 AND k.principal_id = $4
				AND k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at > clock_timestamp())),
			`+workspaceColumns+`, `+principalColumns+`, o.version, o.document, COALESCE(o.updated_by, ''), o.updated_at
		FROM lf.workspaces w
		JOIN lf.principals p ON p.workspace_id = w.id
		LEFT JOIN lf.policies o ON o.workspace_id = p.workspace_id AND o.principal_id = p.id
		WHERE w.id = $1 AND p.id IN (SELECT id FROM path)
		ORDER BY p.id`+rowLock, ws, principals, a.KeyID, a.Principal.ID)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	for rows.Next() {
		var n node
		var row policyRow
		var keyValid bool
		fields := slices.Concat([]any{&keyValid}, workspaceFields(&f.workspace), principalFields(&n.Principal), row.fields())
		if err := rows.Scan(fields...); err != nil {
			return f, err
		}
		if !keyValid {
			return f, unauthenticated()
		}
		if n.Policy, err = row.policy(n.Principal.ID); err != nil {
			return f, err
		}
		f.nodes[n.Principal.ID] = n
	}
	if err := rows.Err(); err != nil {
		return f, err
	}
	for _, id := range principals {
		if _, ok := f.nodes[id]; !ok {
			return f, domain.NotFound("principal", id)
		}
	}
	return f, nil
}

func containsPrincipal(path []node, id string) bool {
	return id != "" && slices.ContainsFunc(path, func(n node) bool { return n.Principal.ID == id })
}

// delegated reports whether the last principal of path is a strict descendant of a.
func delegated(a domain.Actor, path []node) bool {
	return len(path) > 1 && containsPrincipal(path[:len(path)-1], a.Principal.ID)
}

// requireManage allows operators, agents:manage, and agents:delegate over one's own descendants.
func requireManage(a domain.Actor, path []node) error {
	if a.Can(domain.ScopeAgentsManage) || a.Can(domain.ScopeAgentsDelegate) && delegated(a, path) {
		return nil
	}
	return domain.Forbidden("this needs %s, or %s over your own descendants", domain.ScopeAgentsManage, domain.ScopeAgentsDelegate).
		With("required_scope", domain.ScopeAgentsManage)
}

// requireRead allows agents:read, and always one's own subtree.
func requireRead(a domain.Actor, path []node) error {
	if a.Can(domain.ScopeAgentsRead) || containsPrincipal(path, a.Principal.ID) {
		return nil
	}
	return a.Require(domain.ScopeAgentsRead)
}

// requireActive stops a frozen or revoked caller from using what authority it has left, such as
// creating a fresh principal to continue with.
func requireActive(a domain.Actor, path []node) error {
	if a.Operator {
		return nil
	}
	if len(path) == 0 {
		return domain.Forbidden("the caller is not a principal of this workspace")
	}
	if out := pathBlocked(path); out != nil {
		err := domain.Forbidden("%s", out.Message)
		err.Details = out.Details
		return err
	}
	return nil
}

// CheckCaller takes the caller's gates, checks that neither it nor its key has been stopped, and
// that it holds scopes. Every write outside this package that passes no other gated check starts
// with it. A halt stops money, not administration, so it does not refuse.
func CheckCaller(ctx context.Context, tx pgx.Tx, a domain.Actor, scopes ...string) error {
	fam, err := loadFamily(ctx, tx, a, true, callerID(a))
	if err != nil {
		return err
	}
	path := fam.path(callerID(a))
	if err := requireActive(a, path); err != nil {
		return err
	}
	a = narrowed(a, path)
	for _, scope := range scopes {
		if err := a.Require(scope); err != nil {
			return err
		}
	}
	return nil
}

// CheckCaller implements domain.Admitter for packages that do not import this one.
func (s *Service) CheckCaller(ctx context.Context, tx pgx.Tx, a domain.Actor, scopes ...string) error {
	return CheckCaller(ctx, tx, a, scopes...)
}

// loadManaged loads a target and the caller, and checks that the caller may manage the target.
// The returned actor holds only what the caller holds now.
func loadManaged(ctx context.Context, q domain.Querier, a domain.Actor, target string) (now domain.Actor, caller, path []node, err error) {
	if target == "" {
		return a, nil, nil, domain.Invalid("a principal is required")
	}
	fam, err := loadFamily(ctx, q, a, false, target, callerID(a))
	if err != nil {
		return a, nil, nil, err
	}
	caller, path = fam.path(callerID(a)), fam.path(target)
	if err := requireActive(a, caller); err != nil {
		return a, nil, nil, err
	}
	a = narrowed(a, caller)
	return a, caller, path, requireManage(a, path)
}

// requireOwnTree keeps a caller that is bound by a policy inside its own subtree. Even with
// agents:manage it could otherwise create or take over a principal that its limits do not cover.
// path is the principal it wants to act on, empty for a new root.
func requireOwnTree(a domain.Actor, caller, path []node) error {
	if a.Operator || !hasPolicy(caller) || containsPrincipal(path, a.Principal.ID) {
		return nil
	}
	return domain.Forbidden("a spending policy applies to you, so you can only do this for yourself and your own descendants")
}

// gateManaged takes the exclusive gate of a principal, and the caller's own gates in shared
// mode, so that freezing or revoking the caller waits for this action or prevents it. It checks
// the caller first: one that is frozen or has no authority must not hold up someone else's
// transfers. The caller of this function checks again after it.
func gateManaged(ctx context.Context, tx pgx.Tx, a domain.Actor, id string) error {
	if _, _, _, err := loadManaged(ctx, tx, a, id); err != nil {
		return err
	}
	return passGates(ctx, tx, a.WorkspaceID, id, id, callerID(a))
}

// gateLasting is gateManaged for a revocation or a policy change. Only an operator can do that to
// a person that it signs in, or one manager could lock the others out for good.
func gateLasting(ctx context.Context, tx pgx.Tx, a domain.Actor, id string) error {
	if id == callerID(a) && isPerson(a.Principal) {
		return errPeople()
	}
	_, _, path, err := loadManaged(ctx, tx, a, id)
	if err != nil {
		return err
	}
	if !a.Operator && isPerson(path[len(path)-1].Principal) {
		return errPeople()
	}
	return passGates(ctx, tx, a.WorkspaceID, id, id, callerID(a))
}

// isPerson reports whether an operator manages this principal through ActAsHuman.
func isPerson(p domain.Principal) bool {
	return p.Kind == domain.PrincipalHuman && p.ExternalID != ""
}

func errPeople() error {
	return domain.Forbidden("people are managed by whoever runs LedgerForge, so only an operator can revoke them or change their policy; you can freeze them instead")
}

func callerID(a domain.Actor) string {
	if a.Operator {
		return ""
	}
	return a.Principal.ID
}

// subtreeCTE selects principal $2 and all of its descendants in workspace $1.
const subtreeCTE = `WITH RECURSIVE subtree AS (
		SELECT id FROM lf.principals WHERE workspace_id = $1 AND id = $2
		UNION ALL
		SELECT p.id FROM lf.principals p JOIN subtree c ON p.workspace_id = $1 AND p.parent_id = c.id
	) `

// visibleTo returns the subtree root to filter a list by, or "" when the caller sees everything.
func visibleTo(a domain.Actor, scope string) string {
	if a.Can(scope) {
		return ""
	}
	return a.Principal.ID
}

// page cuts rows fetched with one extra row into a page.
func page[T any](rows []T, size int, id func(T) string) domain.Page[T] {
	out := domain.Page[T]{Data: rows}
	if len(rows) > size {
		out.Data = rows[:size]
		out.NextCursor = id(out.Data[size-1])
	}
	if out.Data == nil {
		out.Data = []T{}
	}
	return out
}

func orEmpty(m domain.Metadata) domain.Metadata {
	if m == nil {
		return domain.Metadata{}
	}
	return m
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
