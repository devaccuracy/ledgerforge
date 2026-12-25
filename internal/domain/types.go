// Package domain holds the types, errors and ports shared by every LedgerForge package.
// The structs here are also the wire format of the v2 HTTP API.
package domain

import (
	"encoding/json"
	"time"
)

type Metadata map[string]any

type Workspace struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	HaltedAt   *time.Time `json:"halted_at,omitempty"`
	HaltedBy   string     `json:"halted_by,omitempty"`
	HaltReason string     `json:"halt_reason,omitempty"`
	Metadata   Metadata   `json:"metadata"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Asset is a currency or unit. Scale is its number of decimal places: USD has scale 2.
type Asset struct {
	Code      string    `json:"code"`
	Scale     int       `json:"scale"`
	CreatedAt time.Time `json:"created_at"`
}

type Ledger struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Metadata    Metadata  `json:"metadata"`
	CreatedAt   time.Time `json:"created_at"`
}

type AccountKind string

const (
	KindAsset     AccountKind = "asset"
	KindLiability AccountKind = "liability"
	KindEquity    AccountKind = "equity"
	KindRevenue   AccountKind = "revenue"
	KindExpense   AccountKind = "expense"
)

type AccountStatus string

const (
	AccountOpen   AccountStatus = "open"
	AccountFrozen AccountStatus = "frozen"
	AccountClosed AccountStatus = "closed"
)

// Balances are derived from four counters. Balance is credits minus debits;
// Available also subtracts funds reserved by holds.
type Balances struct {
	PostedDebits  Amount `json:"posted_debits"`
	PostedCredits Amount `json:"posted_credits"`
	HeldDebits    Amount `json:"held_debits"`
	HeldCredits   Amount `json:"held_credits"`
	Balance       Amount `json:"balance"`
	Available     Amount `json:"available"`
}

// Derive fills Balance and Available from the counters.
func (b *Balances) Derive() {
	b.Balance = b.PostedCredits.Sub(b.PostedDebits)
	b.Available = b.Balance.Sub(b.HeldDebits)
}

type Account struct {
	ID       string        `json:"id"`
	LedgerID string        `json:"ledger_id"`
	Asset    string        `json:"asset"`
	Name     string        `json:"name"`
	Code     string        `json:"code,omitempty"`
	Kind     AccountKind   `json:"kind"`
	Status   AccountStatus `json:"status"`
	// Floor is the lowest Available a debit may leave. Nil means unbounded.
	Floor     *Amount   `json:"floor"`
	Balances  Balances  `json:"balances"`
	Version   int64     `json:"version"`
	Metadata  Metadata  `json:"metadata"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type TransferStatus string

const (
	StatusScheduled        TransferStatus = "scheduled"
	StatusAwaitingApproval TransferStatus = "awaiting_approval"
	StatusHeld             TransferStatus = "held"
	StatusPosted           TransferStatus = "posted"
	StatusReleased         TransferStatus = "released"
	StatusRejected         TransferStatus = "rejected"
	StatusExpired          TransferStatus = "expired"
	StatusFailed           TransferStatus = "failed"
)

type TransferMode string

const (
	ModePost TransferMode = "post"
	ModeHold TransferMode = "hold"
)

type TransferKind string

const (
	TransferKindTransfer TransferKind = "transfer"
	TransferKindReversal TransferKind = "reversal"
)

// Leg moves Amount of Asset from Source to Destination.
type Leg struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Asset       string `json:"asset"`
	Amount      Amount `json:"amount"`
	Captured    Amount `json:"captured"`
	Released    Amount `json:"released"`
	Reversed    Amount `json:"reversed"`
}

// Intent is why an agent is moving money. It is hashed and sealed into the audit chain.
type Intent struct {
	Rationale string `json:"rationale,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	TraceID   string `json:"trace_id,omitempty"`
}

func (i *Intent) Empty() bool { return i == nil || *i == Intent{} }

type Transfer struct {
	ID          string         `json:"id"`
	Reference   string         `json:"reference"`
	Kind        TransferKind   `json:"kind"`
	Mode        TransferMode   `json:"mode"`
	Status      TransferStatus `json:"status"`
	ReversesID  string         `json:"reverses_id,omitempty"`
	Description string         `json:"description"`
	Legs        []Leg          `json:"legs"`
	InitiatedBy string         `json:"initiated_by"`
	AdmissionID string         `json:"admission_id,omitempty"`
	ApprovalID  string         `json:"approval_id,omitempty"`
	Intent      *Intent        `json:"intent,omitempty"`
	IntentHash  string         `json:"intent_hash,omitempty"`
	FailureCode string         `json:"failure_code,omitempty"`
	EffectiveAt time.Time      `json:"effective_at"`
	ExecuteAt   *time.Time     `json:"execute_at,omitempty"`
	ExpiresAt   *time.Time     `json:"expires_at,omitempty"`
	SettledAt   *time.Time     `json:"settled_at,omitempty"`
	Metadata    Metadata       `json:"metadata"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// Entry is one append-only change to one account counter.
type Entry struct {
	ID          int64     `json:"id"`
	TransferID  string    `json:"transfer_id"`
	LegNo       int       `json:"leg_no"`
	AccountID   string    `json:"account_id"`
	Bucket      string    `json:"bucket"` // posted | held
	Side        string    `json:"side"`   // debit | credit
	Amount      Amount    `json:"amount"`
	EffectiveAt time.Time `json:"effective_at"`
	CreatedAt   time.Time `json:"created_at"`
}

type PrincipalKind string

const (
	PrincipalAgent   PrincipalKind = "agent"
	PrincipalService PrincipalKind = "service"
	PrincipalHuman   PrincipalKind = "human"
)

type PrincipalStatus string

const (
	PrincipalActive  PrincipalStatus = "active"
	PrincipalFrozen  PrincipalStatus = "frozen"
	PrincipalRevoked PrincipalStatus = "revoked"
)

// Principal is anyone who can act on a workspace: an AI agent, a service or a human.
// Delegation is a tree: a child never has more authority than its parent.
type Principal struct {
	ID           string          `json:"id"`
	Kind         PrincipalKind   `json:"kind"`
	Name         string          `json:"name"`
	ExternalID   string          `json:"external_id,omitempty"`
	ParentID     string          `json:"parent_id,omitempty"`
	RootID       string          `json:"root_id"`
	Depth        int             `json:"depth"`
	Scopes       []string        `json:"scopes"`
	Status       PrincipalStatus `json:"status"`
	FrozenBy     string          `json:"frozen_by,omitempty"`
	FrozenReason string          `json:"frozen_reason,omitempty"`
	FrozenAt     *time.Time      `json:"frozen_at,omitempty"`
	Metadata     Metadata        `json:"metadata"`
	CreatedAt    time.Time       `json:"created_at"`
}

// APIKey never carries the secret except in the response that creates it.
type APIKey struct {
	ID          string     `json:"id"`
	PrincipalID string     `json:"principal_id"`
	Name        string     `json:"name"`
	Hint        string     `json:"hint"`
	Secret      string     `json:"secret,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Rule limits spending in one asset. Nil fields are uncapped; zero is a real limit.
type Rule struct {
	Asset               string  `json:"asset"`
	MaxTransfer         *Amount `json:"max_transfer,omitempty"`
	HourlyLimit         *Amount `json:"hourly_limit,omitempty"`
	DailyLimit          *Amount `json:"daily_limit,omitempty"`
	LifetimeLimit       *Amount `json:"lifetime_limit,omitempty"`
	MaxTransfersPerHour *int64  `json:"max_transfers_per_hour,omitempty"`
	MaxTransfersPerDay  *int64  `json:"max_transfers_per_day,omitempty"`
	// ApprovalAbove holds a transfer for independent approval when its total is strictly greater.
	ApprovalAbove      *Amount `json:"approval_above,omitempty"`
	ApprovalTTLSeconds *int64  `json:"approval_ttl_seconds,omitempty"`
}

// PolicyDocument is an allowlist: an asset without a rule is denied.
// An empty account or ledger list adds no restriction at that level.
type PolicyDocument struct {
	DenyAll             bool     `json:"deny_all,omitempty"`
	Rules               []Rule   `json:"rules"`
	SourceAccounts      []string `json:"source_accounts,omitempty"`
	DestinationAccounts []string `json:"destination_accounts,omitempty"`
	SourceLedgers       []string `json:"source_ledgers,omitempty"`
	DestinationLedgers  []string `json:"destination_ledgers,omitempty"`
	// RequireIntent rejects transfers that do not state a rationale.
	RequireIntent bool `json:"require_intent,omitempty"`
}

// PutPolicy is the body of a request to save a policy.
type PutPolicy struct {
	PolicyDocument
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

type Policy struct {
	PrincipalID string         `json:"principal_id"`
	Version     int64          `json:"version"`
	Document    PolicyDocument `json:"document"`
	UpdatedBy   string         `json:"updated_by"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// BudgetWindow is one limit and how much of it is used, for one principal in the path.
type BudgetWindow struct {
	PrincipalID   string     `json:"principal_id"`
	Asset         string     `json:"asset"`
	Window        string     `json:"window"` // hour | day | lifetime
	Limit         *Amount    `json:"limit,omitempty"`
	Used          Amount     `json:"used"`
	Remaining     *Amount    `json:"remaining,omitempty"`
	TransferLimit *int64     `json:"transfer_limit,omitempty"`
	TransfersUsed int64      `json:"transfers_used"`
	ResetsAt      *time.Time `json:"resets_at,omitempty"`
}

// EffectivePolicy is the intersection of a principal's policy with all of its ancestors'.
type EffectivePolicy struct {
	PrincipalID   string         `json:"principal_id"`
	Unrestricted  bool           `json:"unrestricted"`
	Document      PolicyDocument `json:"document"`
	InheritedFrom []string       `json:"inherited_from"`
	Frozen        bool           `json:"frozen"`
	FrozenAt      string         `json:"frozen_at_principal,omitempty"`
	Budgets       []BudgetWindow `json:"budgets"`
}

type Decision string

const (
	DecisionAllowed          Decision = "allowed"
	DecisionApprovalRequired Decision = "approval_required"
	DecisionDenied           Decision = "denied"
	// DecisionNotEvaluated appears only in previews that fail before policy is consulted.
	DecisionNotEvaluated Decision = "not_evaluated"
)

type PolicyOutcome struct {
	Decision Decision       `json:"decision"`
	Code     Code           `json:"code,omitempty"`
	Message  string         `json:"message,omitempty"`
	Details  map[string]any `json:"details,omitempty"`
}

type Admission struct {
	ID            string         `json:"id"`
	PrincipalID   string         `json:"principal_id"`
	TransferID    string         `json:"transfer_id,omitempty"`
	Reference     string         `json:"reference"`
	Decision      Decision       `json:"decision"`
	Code          Code           `json:"code,omitempty"`
	Details       map[string]any `json:"details,omitempty"`
	PolicyVersion int64          `json:"policy_version"`
	ApprovalID    string         `json:"approval_id,omitempty"`
	ApprovalUntil *time.Time     `json:"approval_until,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
}

type ApprovalStatus string

const (
	ApprovalPending  ApprovalStatus = "pending"
	ApprovalApproved ApprovalStatus = "approved"
	ApprovalRejected ApprovalStatus = "rejected"
	ApprovalExpired  ApprovalStatus = "expired"
	ApprovalCanceled ApprovalStatus = "canceled"
)

type Approval struct {
	ID             string         `json:"id"`
	TransferID     string         `json:"transfer_id"`
	AdmissionID    string         `json:"admission_id"`
	RequestedBy    string         `json:"requested_by"`
	Status         ApprovalStatus `json:"status"`
	Trigger        map[string]any `json:"trigger"`
	ExpiresAt      *time.Time     `json:"expires_at,omitempty"`
	DecidedBy      string         `json:"decided_by,omitempty"`
	DecidedAt      *time.Time     `json:"decided_at,omitempty"`
	DecisionReason string         `json:"decision_reason,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	// Transfer is embedded so an approver sees what they decide without a second request.
	Transfer *Transfer `json:"transfer,omitempty"`
}

// AccountEffect is a preview of one account before and after a transfer.
type AccountEffect struct {
	AccountID string   `json:"account_id"`
	Asset     string   `json:"asset"`
	Before    Balances `json:"before"`
	After     Balances `json:"after"`
}

// Preview reports what a transfer would do now. It reserves nothing and promises nothing.
type Preview struct {
	WouldSucceed bool            `json:"would_succeed"`
	Status       TransferStatus  `json:"status,omitempty"`
	Error        *Error          `json:"error,omitempty"`
	Policy       PolicyOutcome   `json:"policy"`
	Effects      []AccountEffect `json:"effects"`
}

type Event struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	SubjectType string          `json:"subject_type"`
	SubjectID   string          `json:"subject_id"`
	ActorID     string          `json:"actor_id"`
	Payload     json.RawMessage `json:"payload"`
	OccurredAt  time.Time       `json:"occurred_at"`
	Seq         *int64          `json:"seq,omitempty"`
	PrevHash    string          `json:"prev_hash,omitempty"`
	Hash        string          `json:"hash,omitempty"`
}

type Checkpoint struct {
	WorkspaceID string    `json:"workspace_id"`
	FromSeq     int64     `json:"from_seq"`
	ToSeq       int64     `json:"to_seq"`
	MerkleRoot  string    `json:"merkle_root"`
	HeadHash    string    `json:"head_hash"`
	KeyID       string    `json:"key_id,omitempty"`
	Signature   string    `json:"signature,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// Receipt proves offline that an event is covered by a checkpoint.
type Receipt struct {
	Version   string `json:"version"` // ledgerforge.receipt.v1
	Workspace string `json:"workspace_id"`
	Event     Event  `json:"event"`
	// EventPayload holds the exact payload bytes that were hashed, as a JSON string. JSON tools
	// may re-indent or re-escape event.payload; the contents of a string survive all of them.
	EventPayload string      `json:"event_payload"`
	Proof        []ProofStep `json:"proof"`
	Checkpoint   Checkpoint  `json:"checkpoint"`
}

type ProofStep struct {
	Side string `json:"side"` // left | right: where the sibling sits
	Hash string `json:"hash"`
}

type WebhookEndpoint struct {
	ID         string    `json:"id"`
	URL        string    `json:"url"`
	Secret     string    `json:"secret,omitempty"`
	EventTypes []string  `json:"event_types"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
}

type WebhookDelivery struct {
	ID             string     `json:"id"`
	EndpointID     string     `json:"endpoint_id"`
	EventID        string     `json:"event_id"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	NextAttemptAt  time.Time  `json:"next_attempt_at"`
	ResponseStatus int        `json:"response_status,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
	DeliveredAt    *time.Time `json:"delivered_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// Page is a cursor page, newest first. NextCursor is empty on the last page.
type Page[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor,omitempty"`
}
