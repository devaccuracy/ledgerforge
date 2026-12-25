package ledgerforge

import (
	"encoding/json"
	"time"
)

// Amount is an integer number of minor units as a decimal string: with scale 2, "1250" is
// 12.50. Use ToMinorUnits and FromMinorUnits to convert.
type Amount string

type Metadata map[string]any

// Page is one page of a list. NextCursor is empty on the last one.
type Page[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor"`
}

// ListParams are common to all lists. Limit 0 means the server's default.
type ListParams struct {
	Limit  int
	Cursor string
}

type Ledger struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Metadata    Metadata  `json:"metadata"`
	CreatedAt   time.Time `json:"created_at"`
}

type CreateLedger struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Metadata    Metadata `json:"metadata,omitempty"`
}

type Balances struct {
	PostedDebits  Amount `json:"posted_debits"`
	PostedCredits Amount `json:"posted_credits"`
	HeldDebits    Amount `json:"held_debits"`
	HeldCredits   Amount `json:"held_credits"`
	Balance       Amount `json:"balance"`
	Available     Amount `json:"available"`
}

type Account struct {
	ID       string `json:"id"`
	LedgerID string `json:"ledger_id"`
	Asset    string `json:"asset"`
	Name     string `json:"name"`
	Code     string `json:"code,omitempty"`
	Kind     string `json:"kind"`   // asset, liability, equity, revenue or expense
	Status   string `json:"status"` // open, frozen or closed
	// Floor is the lowest Available a debit may leave. Nil means unbounded.
	Floor     *Amount   `json:"floor"`
	Balances  Balances  `json:"balances"`
	Version   int64     `json:"version"`
	Metadata  Metadata  `json:"metadata"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type CreateAccount struct {
	LedgerID  string   `json:"ledger_id"`
	Asset     string   `json:"asset"`
	Name      string   `json:"name"`
	Code      string   `json:"code,omitempty"`
	Kind      string   `json:"kind,omitempty"`
	Floor     Amount   `json:"floor,omitempty"`
	Unbounded bool     `json:"unbounded,omitempty"`
	Metadata  Metadata `json:"metadata,omitempty"`
}

// UpdateAccount changes only the fields that are set. A nil metadata value deletes its key.
type UpdateAccount struct {
	Name      *string  `json:"name,omitempty"`
	Status    *string  `json:"status,omitempty"`
	Floor     *Amount  `json:"floor,omitempty"`
	Unbounded *bool    `json:"unbounded,omitempty"`
	Metadata  Metadata `json:"metadata,omitempty"`
}

type AccountFilter struct {
	ListParams
	LedgerID, Asset, Code, Search string
}

type Entry struct {
	ID          int64     `json:"id"`
	TransferID  string    `json:"transfer_id"`
	LegNo       int       `json:"leg_no"`
	AccountID   string    `json:"account_id"`
	Bucket      string    `json:"bucket"` // posted or held
	Side        string    `json:"side"`   // debit or credit
	Amount      Amount    `json:"amount"`
	EffectiveAt time.Time `json:"effective_at"`
	CreatedAt   time.Time `json:"created_at"`
}

type TransferStatus string

const (
	StatusScheduled        TransferStatus = "scheduled"
	StatusAwaitingApproval TransferStatus = "awaiting_approval" // nothing has moved yet
	StatusHeld             TransferStatus = "held"
	StatusPosted           TransferStatus = "posted"
	StatusReleased         TransferStatus = "released"
	StatusRejected         TransferStatus = "rejected"
	StatusExpired          TransferStatus = "expired"
	StatusFailed           TransferStatus = "failed"
)

// Intent is why money is moved. It is stated by the agent, not verified.
type Intent struct {
	Rationale string `json:"rationale,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	TraceID   string `json:"trace_id,omitempty"`
}

type LegInput struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Asset       string `json:"asset"`
	Amount      Amount `json:"amount"`
}

type Leg struct {
	LegInput
	Captured Amount `json:"captured"`
	Released Amount `json:"released"`
	Reversed Amount `json:"reversed"`
}

type Transfer struct {
	ID          string         `json:"id"`
	Reference   string         `json:"reference"`
	Kind        string         `json:"kind"` // transfer or reversal
	Mode        string         `json:"mode"` // post or hold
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

	// Replayed is set by Create, Hold and Reverse when the reference had been used for this
	// same transfer before.
	Replayed bool `json:"-"`
}

// CreateTransfer takes either Legs, or Source, Destination, Asset and Amount. Accounts are IDs
// or "@code". Reference is your unique name for the transfer and makes creation safe to retry.
type CreateTransfer struct {
	Reference   string     `json:"reference"`
	Description string     `json:"description,omitempty"`
	Mode        string     `json:"mode,omitempty"`
	Legs        []LegInput `json:"legs,omitempty"`
	Source      string     `json:"source,omitempty"`
	Destination string     `json:"destination,omitempty"`
	Asset       string     `json:"asset,omitempty"`
	Amount      Amount     `json:"amount,omitempty"`
	EffectiveAt *time.Time `json:"effective_at,omitempty"`
	ExecuteAt   *time.Time `json:"execute_at,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Intent      *Intent    `json:"intent,omitempty"`
	Metadata    Metadata   `json:"metadata,omitempty"`
}

type LegAmount struct {
	Leg    int    `json:"leg"`
	Amount Amount `json:"amount"`
}

// CaptureTransfer pays everything held when Legs is empty. The rest is released unless KeepOpen,
// which requires a Reference. It is unique per transfer and makes the capture safe to repeat.
type CaptureTransfer struct {
	Reference string      `json:"reference,omitempty"`
	Legs      []LegAmount `json:"legs,omitempty"`
	KeepOpen  bool        `json:"keep_open,omitempty"`
}

type ReverseTransfer struct {
	Reference   string      `json:"reference"`
	Description string      `json:"description,omitempty"`
	Legs        []LegAmount `json:"legs,omitempty"`
	Intent      *Intent     `json:"intent,omitempty"`
	Metadata    Metadata    `json:"metadata,omitempty"`
}

type TransferFilter struct {
	ListParams
	Status                         TransferStatus
	AccountID, InitiatedBy, Search string
	Since, Until                   time.Time
}

type PolicyOutcome struct {
	// Decision is allowed, approval_required or denied, or not_evaluated if the preview failed
	// before policy was consulted.
	Decision string         `json:"decision"`
	Code     string         `json:"code,omitempty"` // an error code, or approval_required
	Message  string         `json:"message,omitempty"`
	Details  map[string]any `json:"details,omitempty"`
}

type AccountEffect struct {
	AccountID string   `json:"account_id"`
	Asset     string   `json:"asset"`
	Before    Balances `json:"before"`
	After     Balances `json:"after"`
}

// Preview says what a transfer would do now. It reserves nothing.
type Preview struct {
	WouldSucceed bool            `json:"would_succeed"`
	Status       TransferStatus  `json:"status,omitempty"`
	Error        *Error          `json:"error,omitempty"`
	Policy       PolicyOutcome   `json:"policy"`
	Effects      []AccountEffect `json:"effects"`
}

// Principal is an agent, a service or a human.
type Principal struct {
	ID           string     `json:"id"`
	Kind         string     `json:"kind"`
	Name         string     `json:"name"`
	ExternalID   string     `json:"external_id,omitempty"`
	ParentID     string     `json:"parent_id,omitempty"`
	RootID       string     `json:"root_id"`
	Depth        int        `json:"depth"`
	Scopes       []string   `json:"scopes"`
	Status       string     `json:"status"` // active, frozen or revoked
	FrozenBy     string     `json:"frozen_by,omitempty"`
	FrozenReason string     `json:"frozen_reason,omitempty"`
	FrozenAt     *time.Time `json:"frozen_at,omitempty"`
	Metadata     Metadata   `json:"metadata"`
	CreatedAt    time.Time  `json:"created_at"`
}

type CreateAgent struct {
	Kind       string          `json:"kind,omitempty"` // default agent
	Name       string          `json:"name"`
	ExternalID string          `json:"external_id,omitempty"`
	ParentID   string          `json:"parent_id,omitempty"`
	Scopes     []string        `json:"scopes,omitempty"`
	Policy     *PolicyDocument `json:"policy,omitempty"`
	Metadata   Metadata        `json:"metadata,omitempty"`
}

type AgentFilter struct {
	ListParams
	Kind, ParentID, RootID string
}

// APIKey has a Secret only in the response that creates it.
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

type CreateKey struct {
	Name      string     `json:"name"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Rule limits one asset. A nil limit is unlimited; "0" is a real limit.
type Rule struct {
	Asset               string  `json:"asset"`
	MaxTransfer         *Amount `json:"max_transfer,omitempty"`
	HourlyLimit         *Amount `json:"hourly_limit,omitempty"`
	DailyLimit          *Amount `json:"daily_limit,omitempty"`
	LifetimeLimit       *Amount `json:"lifetime_limit,omitempty"`
	MaxTransfersPerHour *int64  `json:"max_transfers_per_hour,omitempty"`
	MaxTransfersPerDay  *int64  `json:"max_transfers_per_day,omitempty"`
	ApprovalAbove       *Amount `json:"approval_above,omitempty"`
	ApprovalTTLSeconds  *int64  `json:"approval_ttl_seconds,omitempty"`
}

// PolicyDocument is an allowlist: an asset without a rule is denied.
type PolicyDocument struct {
	DenyAll             bool     `json:"deny_all,omitempty"`
	Rules               []Rule   `json:"rules"`
	SourceAccounts      []string `json:"source_accounts,omitempty"`
	DestinationAccounts []string `json:"destination_accounts,omitempty"`
	SourceLedgers       []string `json:"source_ledgers,omitempty"`
	DestinationLedgers  []string `json:"destination_ledgers,omitempty"`
	RequireIntent       bool     `json:"require_intent,omitempty"`
}

// PutPolicy is a policy to save.
type PutPolicy struct {
	PolicyDocument
	// ExpectedVersion is the version the change is based on, 0 if no policy exists. If another
	// one is in force, the change is refused with version_conflict.
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

type Policy struct {
	PrincipalID string         `json:"principal_id"`
	Version     int64          `json:"version"`
	Document    PolicyDocument `json:"document"`
	UpdatedBy   string         `json:"updated_by"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

type BudgetWindow struct {
	PrincipalID   string     `json:"principal_id"`
	Asset         string     `json:"asset"`
	Window        string     `json:"window"` // hour, day or lifetime
	Limit         *Amount    `json:"limit,omitempty"`
	Used          Amount     `json:"used"`
	Remaining     *Amount    `json:"remaining,omitempty"`
	TransferLimit *int64     `json:"transfer_limit,omitempty"`
	TransfersUsed int64      `json:"transfers_used"`
	ResetsAt      *time.Time `json:"resets_at,omitempty"`
}

type EffectivePolicy struct {
	PrincipalID       string         `json:"principal_id"`
	Unrestricted      bool           `json:"unrestricted"`
	Document          PolicyDocument `json:"document"`
	InheritedFrom     []string       `json:"inherited_from"`
	Frozen            bool           `json:"frozen"`
	FrozenAtPrincipal string         `json:"frozen_at_principal,omitempty"`
	Budgets           []BudgetWindow `json:"budgets"`
}

type Me struct {
	WorkspaceID     string           `json:"workspace_id"`
	Operator        bool             `json:"operator"`
	KeyID           string           `json:"key_id,omitempty"`
	Principal       *Principal       `json:"principal"`
	EffectivePolicy *EffectivePolicy `json:"effective_policy"`
}

type Approval struct {
	ID             string         `json:"id"`
	TransferID     string         `json:"transfer_id"`
	AdmissionID    string         `json:"admission_id"`
	RequestedBy    string         `json:"requested_by"`
	Status         string         `json:"status"` // pending, approved, rejected, expired or canceled
	Trigger        map[string]any `json:"trigger"`
	ExpiresAt      *time.Time     `json:"expires_at,omitempty"`
	DecidedBy      string         `json:"decided_by,omitempty"`
	DecidedAt      *time.Time     `json:"decided_at,omitempty"`
	DecisionReason string         `json:"decision_reason,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	Transfer       *Transfer      `json:"transfer,omitempty"`
}

type ApprovalFilter struct {
	ListParams
	Status, RequestedBy string
}

type Event struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	SubjectType string          `json:"subject_type"`
	SubjectID   string          `json:"subject_id"`
	ActorID     string          `json:"actor_id"`
	Payload     json.RawMessage `json:"payload"`
	OccurredAt  time.Time       `json:"occurred_at"`
	Seq         *int64          `json:"seq,omitempty"` // nil until the event is sealed
	PrevHash    string          `json:"prev_hash,omitempty"`
	Hash        string          `json:"hash,omitempty"`
}

// EventFilter's Type is exact, or a prefix such as "transfer.*".
type EventFilter struct {
	ListParams
	Type, SubjectID, ActorID string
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

// Receipt proves offline that a checkpoint covers an event. See VerifyReceipt. Decoding one from
// JSON fails on unknown, inexact and repeated names, because another reader of the same file could
// see something else than what was verified.
type Receipt struct {
	Version     string `json:"version"`
	WorkspaceID string `json:"workspace_id"`
	Event       Event  `json:"event"`
	// EventPayload is the exact text that was hashed; Event.Payload may have been reformatted.
	EventPayload string      `json:"event_payload"`
	Proof        []ProofStep `json:"proof"`
	Checkpoint   Checkpoint  `json:"checkpoint"`
}

type ProofStep struct {
	Side string `json:"side"` // left or right: where the sibling sits
	Hash string `json:"hash"`
}

// WebhookEvent is the body of a webhook delivery. A delivery can arrive twice: deduplicate on ID.
type WebhookEvent struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	SubjectID  string          `json:"subject_id"`
	ActorID    string          `json:"actor_id"`
	OccurredAt time.Time       `json:"occurred_at"`
	Data       json.RawMessage `json:"data"`
}
