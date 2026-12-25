package domain

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Actor is the authenticated caller. Handlers build it from the credential, never from input.
type Actor struct {
	WorkspaceID string
	Principal   Principal
	KeyID       string
	// Operator is deployment-level authority: it manages workspaces and bypasses spending policy.
	Operator bool
}

// Scopes. A child principal can only hold scopes its parent holds. ScopeAll covers
// everything except the Explicit scopes, which must always be granted by name.
const (
	ScopeAll             = "*"
	ScopeLedgerRead      = "ledger:read"
	ScopeLedgerWrite     = "ledger:write"
	ScopeTransfersRead   = "transfers:read"
	ScopeTransfersWrite  = "transfers:write"
	ScopeAgentsRead      = "agents:read"
	ScopeAgentsDelegate  = "agents:delegate"
	ScopeAgentsManage    = "agents:manage"
	ScopeApprovalsRead   = "approvals:read"
	ScopeApprovalsDecide = "approvals:decide"
	ScopeAuditRead       = "audit:read"
	ScopeWebhooksManage  = "webhooks:manage"
)

var AllScopes = []string{
	ScopeLedgerRead, ScopeLedgerWrite, ScopeTransfersRead, ScopeTransfersWrite,
	ScopeAgentsRead, ScopeAgentsDelegate, ScopeAgentsManage,
	ScopeApprovalsRead, ScopeApprovalsDecide, ScopeAuditRead, ScopeWebhooksManage,
}

var explicitScopes = []string{ScopeAgentsManage, ScopeApprovalsDecide}

func (a Actor) Can(scope string) bool {
	if a.Operator || slices.Contains(a.Principal.Scopes, scope) {
		return true
	}
	return slices.Contains(a.Principal.Scopes, ScopeAll) && !slices.Contains(explicitScopes, scope)
}

func (a Actor) Require(scope string) error {
	if a.Can(scope) {
		return nil
	}
	return Forbidden("this credential does not have the %s scope", scope).With("required_scope", scope)
}

// ID names the actor in events and audit records.
func (a Actor) ID() string {
	if a.Operator && a.Principal.ID == "" {
		return "operator"
	}
	return a.Principal.ID
}

// Querier is satisfied by a pool, a connection and a transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Lock order inside any transaction, to rule out deadlocks:
//  1. transfer row   2. approval row   3. policy_usage rows sorted by primary key
//  4. account rows sorted by id
//
// Skipping a step is fine; going backwards is not.

// AdmissionRequest describes one transfer to the policy engine.
type AdmissionRequest struct {
	Actor      Actor
	TransferID string
	Reference  string
	Legs       []Leg
	Intent     *Intent
	Now        time.Time
}

// Admitter decides whether a principal may move money. Implemented by internal/policy,
// used by internal/ledger.
type Admitter interface {
	// Authority loads a principal as an actor holding only the scopes it has right now, after
	// intersecting its whole delegation path. A principal revoked anywhere on the path gives
	// policy_denied. The ledger calls it before acting for someone who is not present, as when
	// a scheduled transfer comes due.
	Authority(ctx context.Context, tx pgx.Tx, workspaceID, principalID string) (Actor, error)

	// CheckCaller starts every write that none of the other checks cover. It makes a freeze or
	// revocation of the caller, or of its key, wait until tx ends, and refuses a caller that is
	// stopped already or lacks one of the scopes.
	CheckCaller(ctx context.Context, tx pgx.Tx, actor Actor, scopes ...string) error

	// Preview evaluates the request without locking, charging or writing.
	Preview(ctx context.Context, q Querier, req AdmissionRequest) (PolicyOutcome, error)

	// LockBudgets takes, in primary key order, every policy_usage row that admitting all of reqs
	// will touch. A batch calls it once before its first Admit: locking transfer by transfer
	// would go backwards in the lock order and deadlock with other batches.
	LockBudgets(ctx context.Context, tx pgx.Tx, reqs []AdmissionRequest) error

	// Admit runs inside the transfer's transaction. It locks and charges the budget of every
	// principal in the delegation path and records the admission. Operators, and services
	// or humans with no policy on their path, are unrestricted. Agents with none are refused.
	// A refusal is returned as a policy_* *Error and nothing is charged.
	// It does NOT create the approval row, because the transfer must exist first.
	Admit(ctx context.Context, tx pgx.Tx, req AdmissionRequest) (Admission, error)

	// OpenApproval creates the pending approval once the transfer row exists.
	OpenApproval(ctx context.Context, tx pgx.Tx, adm Admission, transferID string) (Approval, error)

	// RecordDenial persists a refused admission and its policy.denied event in its own
	// transaction, because the transfer's transaction has rolled back.
	// For an operator that names no person it writes only the event.
	RecordDenial(ctx context.Context, req AdmissionRequest, denial *Error) error

	// RecordDenialTx is RecordDenial inside the caller's transaction, for a refusal that is
	// stored together with its consequence, such as a scheduled transfer that fails.
	RecordDenialTx(ctx context.Context, tx pgx.Tx, req AdmissionRequest, denial *Error) error

	// CheckSettle runs before a hold is captured: the initiator's path and the actor's path
	// must not be frozen, the workspace must not be halted, no approval may be pending, and
	// CheckRelease must pass.
	CheckSettle(ctx context.Context, tx pgx.Tx, transfer Transfer, actor Actor) error

	// CheckRelease runs before a hold is released on request. A principal of kind agent may
	// settle only transfers started by itself or by its descendants, otherwise policy_denied.
	// Freezes and halts do not block a release.
	CheckRelease(ctx context.Context, tx pgx.Tx, transfer Transfer, actor Actor) error

	// Release returns unused budget when held funds are released. released is keyed by asset.
	// final is true when nothing remains held; the transfer count is returned only if no part
	// of the transfer was ever captured.
	Release(ctx context.Context, tx pgx.Tx, transfer Transfer, released map[string]Amount, final bool) error

	// CloseApproval marks a still-pending approval expired or canceled when its transfer
	// stops waiting for any reason other than a decision.
	CloseApproval(ctx context.Context, tx pgx.Tx, transferID string, status ApprovalStatus, actorID string) error
}

// Settler finishes a transfer that was waiting for approval. Implemented by internal/ledger,
// used by internal/policy inside the deciding transaction, which already holds the transfer lock.
type Settler interface {
	// LockTransfer locks and loads a transfer (step 1 of the lock order).
	LockTransfer(ctx context.Context, tx pgx.Tx, workspaceID, transferID string) (Transfer, error)
	// SettleApproved posts a mode=post transfer, or turns a mode=hold transfer into a normal hold.
	SettleApproved(ctx context.Context, tx pgx.Tx, transfer Transfer, actor Actor) (Transfer, error)
	// RejectHeld releases the funds and marks the transfer rejected.
	RejectHeld(ctx context.Context, tx pgx.Tx, transfer Transfer, actor Actor) (Transfer, error)
}

// ListOptions are common to every list operation. Limit is clamped to 1..200, default 50.
type ListOptions struct {
	Limit  int
	Cursor string
}

func (o ListOptions) Size() int {
	switch {
	case o.Limit <= 0:
		return 50
	case o.Limit > 200:
		return 200
	}
	return o.Limit
}
