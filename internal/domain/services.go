package domain

import (
	"context"
	"time"
)

// These interfaces are the contract between the packages that implement behaviour and the
// packages that expose it (HTTP, MCP, CLI). Every method enforces scopes itself, so a new
// transport cannot forget to. Request structs are the JSON bodies of the HTTP API.

type CreateLedger struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Metadata    Metadata `json:"metadata"`
}

type CreateAccount struct {
	LedgerID string      `json:"ledger_id"`
	Asset    string      `json:"asset"`
	Name     string      `json:"name"`
	Code     string      `json:"code"`
	Kind     AccountKind `json:"kind"` // default liability
	// Floor defaults to "0". Unbounded removes the floor; setting both is invalid.
	Floor     *Amount  `json:"floor"`
	Unbounded bool     `json:"unbounded"`
	Metadata  Metadata `json:"metadata"`
}

// UpdateAccount changes only the fields that are present. Metadata is merged; a null value
// deletes its key.
type UpdateAccount struct {
	Name      *string        `json:"name"`
	Status    *AccountStatus `json:"status"`
	Floor     *Amount        `json:"floor"`
	Unbounded *bool          `json:"unbounded"`
	Metadata  Metadata       `json:"metadata"`
}

type LegInput struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Asset       string `json:"asset"`
	Amount      Amount `json:"amount"`
}

// CreateTransfer takes either legs or the single-leg shorthand fields, never both.
// source and destination accept an account ID or "@code".
type CreateTransfer struct {
	Reference   string       `json:"reference"`
	Description string       `json:"description"`
	Mode        TransferMode `json:"mode"` // default post
	Legs        []LegInput   `json:"legs"`
	Source      string       `json:"source"`
	Destination string       `json:"destination"`
	Asset       string       `json:"asset"`
	Amount      *Amount      `json:"amount"`
	EffectiveAt *time.Time   `json:"effective_at"`
	ExecuteAt   *time.Time   `json:"execute_at"`
	ExpiresAt   *time.Time   `json:"expires_at"`
	Intent      *Intent      `json:"intent"`
	Metadata    Metadata     `json:"metadata"`
}

type LegAmount struct {
	Leg    int    `json:"leg"`
	Amount Amount `json:"amount"`
}

// CaptureTransfer posts some or all of a hold. No legs means everything still held.
// Whatever is not captured is released, unless KeepOpen is true.
type CaptureTransfer struct {
	// Reference identifies this capture, so repeating it cannot capture twice. It is unique
	// per transfer and required with KeepOpen, because only then can a second capture succeed.
	Reference string      `json:"reference"`
	Legs      []LegAmount `json:"legs"`
	KeepOpen  bool        `json:"keep_open"`
}

// ReverseTransfer moves posted funds back. No legs means everything not yet reversed.
type ReverseTransfer struct {
	Reference   string      `json:"reference"`
	Description string      `json:"description"`
	Legs        []LegAmount `json:"legs"`
	Intent      *Intent     `json:"intent"`
	Metadata    Metadata    `json:"metadata"`
}

type AccountFilter struct {
	ListOptions
	LedgerID, Asset, Code string
	Search                string // case-insensitive match on name, code or ID
}

type TransferFilter struct {
	ListOptions
	Status       TransferStatus
	AccountID    string
	InitiatedBy  string
	Search       string // matches reference, description or ID
	Since, Until *time.Time
}

type LedgerService interface {
	PutAsset(ctx context.Context, a Actor, code string, scale int) (Asset, error) // scale cannot change once set
	ListAssets(ctx context.Context, a Actor) ([]Asset, error)

	CreateLedger(ctx context.Context, a Actor, in CreateLedger) (Ledger, error)
	GetLedger(ctx context.Context, a Actor, id string) (Ledger, error)
	ListLedgers(ctx context.Context, a Actor, o ListOptions) (Page[Ledger], error)

	CreateAccount(ctx context.Context, a Actor, in CreateAccount) (Account, error)
	GetAccount(ctx context.Context, a Actor, idOrCode string) (Account, error)
	ListAccounts(ctx context.Context, a Actor, f AccountFilter) (Page[Account], error)
	UpdateAccount(ctx context.Context, a Actor, id string, in UpdateAccount) (Account, error)
	// BalancesAt replays posted entries with effective_at <= at. Held counters are zero.
	BalancesAt(ctx context.Context, a Actor, id string, at time.Time) (Balances, error)
	ListEntries(ctx context.Context, a Actor, accountID string, o ListOptions) (Page[Entry], error)

	// CreateTransfer reports replayed=true when the reference already exists with the same details.
	CreateTransfer(ctx context.Context, a Actor, in CreateTransfer) (t Transfer, replayed bool, err error)
	// CreateBatch is all or nothing, up to 500 transfers.
	CreateBatch(ctx context.Context, a Actor, in []CreateTransfer) ([]Transfer, error)
	PreviewTransfer(ctx context.Context, a Actor, in CreateTransfer) (Preview, error)
	GetTransfer(ctx context.Context, a Actor, idOrRef string) (Transfer, error) // "ref:<reference>" looks up by reference
	ListTransfers(ctx context.Context, a Actor, f TransferFilter) (Page[Transfer], error)
	CaptureTransfer(ctx context.Context, a Actor, id string, in CaptureTransfer) (Transfer, error)
	ReleaseTransfer(ctx context.Context, a Actor, id string) (Transfer, error)
	ReverseTransfer(ctx context.Context, a Actor, id string, in ReverseTransfer) (t Transfer, replayed bool, err error)
	PreviewReversal(ctx context.Context, a Actor, id string, in ReverseTransfer) (Preview, error)

	// RunDue executes scheduled transfers and expires holds and approvals. Safe to run on many
	// processes at once. It returns how many transfers it advanced.
	RunDue(ctx context.Context, limit int) (int, error)
}

type CreatePrincipal struct {
	Kind       PrincipalKind   `json:"kind"` // default agent
	Name       string          `json:"name"`
	ExternalID string          `json:"external_id"`
	ParentID   string          `json:"parent_id"`
	Scopes     []string        `json:"scopes"`
	Policy     *PolicyDocument `json:"policy"` // optional, saved in the same transaction
	Metadata   Metadata        `json:"metadata"`
}

type CreateKey struct {
	Name      string     `json:"name"`
	ExpiresAt *time.Time `json:"expires_at"`
}

type PrincipalFilter struct {
	ListOptions
	Kind     PrincipalKind
	ParentID string
	RootID   string
}

type ApprovalFilter struct {
	ListOptions
	Status      ApprovalStatus
	RequestedBy string
}

type AdmissionFilter struct {
	ListOptions
	PrincipalID string
	Decision    Decision
}

type DecideApproval struct {
	Approve bool   `json:"-"`
	Reason  string `json:"reason"`
}

// AgentService owns principals, keys, policies, approvals and the kill switch.
type AgentService interface {
	// Authenticate resolves a bearer secret. Every failure is the same unauthenticated error.
	Authenticate(ctx context.Context, secret string) (Actor, error)
	// ActAsHuman finds or creates the human principal for externalID and sets its name.
	// scopes are held by the returned actor only, and never stored. Only an operator may call it.
	// The returned actor is not an operator.
	ActAsHuman(ctx context.Context, operator Actor, externalID, name string, scopes []string) (Actor, error)

	CreatePrincipal(ctx context.Context, a Actor, in CreatePrincipal) (Principal, error)
	GetPrincipal(ctx context.Context, a Actor, id string) (Principal, error)
	ListPrincipals(ctx context.Context, a Actor, f PrincipalFilter) (Page[Principal], error)
	// FreezePrincipal stops the principal and everything it delegated to.
	FreezePrincipal(ctx context.Context, a Actor, id, reason string) (Principal, error)
	UnfreezePrincipal(ctx context.Context, a Actor, id string) (Principal, error)
	// RevokePrincipal permanently disables the principal, its descendants and all their keys.
	RevokePrincipal(ctx context.Context, a Actor, id string) (Principal, error)

	CreateKey(ctx context.Context, a Actor, principalID string, in CreateKey) (APIKey, error)
	ListKeys(ctx context.Context, a Actor, principalID string) ([]APIKey, error)
	RevokeKey(ctx context.Context, a Actor, keyID string) (APIKey, error)

	GetPolicy(ctx context.Context, a Actor, principalID string) (Policy, error)
	// PutPolicy and DeletePolicy give version_conflict if expectedVersion is set and is not the
	// version in force. 0 stands for no policy.
	PutPolicy(ctx context.Context, a Actor, principalID string, doc PolicyDocument, expectedVersion *int64) (Policy, error)
	DeletePolicy(ctx context.Context, a Actor, principalID string, expectedVersion *int64) error
	EffectivePolicy(ctx context.Context, a Actor, principalID string) (EffectivePolicy, error)
	ListAdmissions(ctx context.Context, a Actor, f AdmissionFilter) (Page[Admission], error)

	ListApprovals(ctx context.Context, a Actor, f ApprovalFilter) (Page[Approval], error)
	GetApproval(ctx context.Context, a Actor, id string) (Approval, error)
	// DecideApproval is idempotent for the same decision by the same actor.
	DecideApproval(ctx context.Context, a Actor, id string, in DecideApproval) (Approval, error)

	GetWorkspace(ctx context.Context, a Actor) (Workspace, error)
	// HaltWorkspace refuses every new transfer, capture and approval until ResumeWorkspace.
	HaltWorkspace(ctx context.Context, a Actor, reason string) (Workspace, error)
	ResumeWorkspace(ctx context.Context, a Actor) (Workspace, error)

	// Operator only.
	CreateWorkspace(ctx context.Context, operator Actor, name string, metadata Metadata) (Workspace, error)
	ListWorkspaces(ctx context.Context, operator Actor, o ListOptions) (Page[Workspace], error)
	Usage(ctx context.Context, operator Actor, workspaceID string, from, to time.Time) (Usage, error)
}

// Usage is what Cloud meters, for from <= created_at < to.
type Usage struct {
	WorkspaceID    string    `json:"workspace_id"`
	From           time.Time `json:"from"`
	To             time.Time `json:"to"`
	Transfers      int64     `json:"transfers"`
	ActiveAgents   int64     `json:"active_agents"`
	Accounts       int64     `json:"accounts"`
	PolicyDenials  int64     `json:"policy_denials"`
	ApprovalsAsked int64     `json:"approvals_asked"`
}

type EventFilter struct {
	ListOptions
	Type      string // exact, or a prefix ending in ".*"
	SubjectID string
	ActorID   string
}

type AuditStatus struct {
	SealedSeq      int64       `json:"sealed_seq"`
	HeadHash       string      `json:"head_hash"`
	Unsealed       int64       `json:"unsealed"`
	OldestUnsealed *time.Time  `json:"oldest_unsealed,omitempty"`
	LastCheckpoint *Checkpoint `json:"last_checkpoint,omitempty"`
	// SealingStopped says why the sealer refuses to seal the workspace, if it does.
	SealingStopped string `json:"sealing_stopped,omitempty"`
	// SealingWaits says what keeps events unsealed although nothing is wrong with the chain.
	SealingWaits string `json:"sealing_waits,omitempty"`
	SigningKeyID string `json:"signing_key_id,omitempty"`
	PublicKey    string `json:"public_key,omitempty"` // base64 Ed25519
}

// SealingResume is what an operator accepted: the present chain head and, if sealing had
// stopped, why and which head a sealer remembered. A current seq of 0 means no sealed event.
type SealingResume struct {
	Problem        string     `json:"problem,omitempty"` // empty if there was no stop
	StoppedAt      *time.Time `json:"stopped_at,omitempty"`
	RememberedSeq  int64      `json:"remembered_seq,omitempty"`
	RememberedHash string     `json:"remembered_hash,omitempty"`
	CurrentSeq     int64      `json:"current_seq"`
	CurrentHash    string     `json:"current_hash"`
}

type Finding struct {
	Kind     string `json:"kind"`
	Subject  string `json:"subject"`
	Expected string `json:"expected,omitempty"`
	Actual   string `json:"actual,omitempty"`
	Message  string `json:"message"`
}

// AuditReport separates evidence of change (Findings) from events not sealed yet (Pending).
type AuditReport struct {
	OK          bool  `json:"ok"`
	Accounts    int64 `json:"accounts_checked"`
	Entries     int64 `json:"entries_replayed"`
	Transfers   int64 `json:"transfers_checked"`
	Events      int64 `json:"events_checked"`
	Checkpoints int64 `json:"checkpoints_checked"`
	// Signed and Unsigned count the checkpoints with and without a signature.
	Signed   int64 `json:"checkpoints_signed"`
	Unsigned int64 `json:"checkpoints_unsigned"`
	// SignedFromSeq is the first event under a signature, or 0. No signature covers the events
	// before it, so only a checkpoint kept elsewhere shows whether they were rewritten.
	SignedFromSeq int64 `json:"signed_from_seq"`
	Pending       int64 `json:"pending"`
	Anchored      bool  `json:"anchored"`
	// AnchoredSeq is the newest event covered by an anchor checkpoint that matched. Without a
	// newer anchor, nothing outside the database vouches for later events.
	AnchoredSeq int64     `json:"anchored_seq"`
	Findings    []Finding `json:"findings"`
	CheckedAt   time.Time `json:"checked_at"`
}

type AuditService interface {
	ListEvents(ctx context.Context, a Actor, f EventFilter) (Page[Event], error)
	Status(ctx context.Context, a Actor) (AuditStatus, error)
	// Verify replays every entry, recomputes the chain and compares anchor, if given, with
	// the stored checkpoints. It runs in one read-only snapshot and repairs nothing.
	Verify(ctx context.Context, a Actor, anchor []Checkpoint) (AuditReport, error)
	ListCheckpoints(ctx context.Context, a Actor, o ListOptions) (Page[Checkpoint], error)
	// TransferReceipts returns one receipt per sealed event of the transfer and its approval.
	// It fails with invalid_state and details.pending while any of them is unsealed.
	TransferReceipts(ctx context.Context, a Actor, transferID string) ([]Receipt, error)
	// Seal chains events that have not been sealed yet, for every workspace.
	Seal(ctx context.Context, batch int) (int, error)
	// ResumeSealing accepts the chain as the database has it now, for operators only,
	// whether or not a sealer has noticed the change and stopped.
	ResumeSealing(ctx context.Context, operator Actor) (SealingResume, error)
}

type CreateWebhook struct {
	URL        string   `json:"url"`
	EventTypes []string `json:"event_types"`
}

type WebhookService interface {
	CreateEndpoint(ctx context.Context, a Actor, in CreateWebhook) (WebhookEndpoint, error) // the only response with Secret
	ListEndpoints(ctx context.Context, a Actor) ([]WebhookEndpoint, error)
	SetEndpointEnabled(ctx context.Context, a Actor, id string, enabled bool) (WebhookEndpoint, error)
	ListDeliveries(ctx context.Context, a Actor, endpointID string, o ListOptions) (Page[WebhookDelivery], error)
	Redeliver(ctx context.Context, a Actor, deliveryID string) (WebhookDelivery, error)
	DeliverDue(ctx context.Context, limit int) (int, error)
}
