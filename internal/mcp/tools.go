package mcp

import (
	"context"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const intentNote = "stated by the agent, not verified"

type pageIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"how many results to return, 1 to 100; default 20"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page"`
}

func (p pageIn) options() domain.ListOptions {
	if p.Limit == 0 {
		p.Limit = 20
	}
	return domain.ListOptions{Limit: p.Limit, Cursor: p.Cursor}
}

type idIn struct {
	ID string `json:"id" jsonschema:"the ID"`
}

type findAccountsIn struct {
	Query    string `json:"query,omitempty" jsonschema:"text to find in the account's name, code or ID, for example a supplier's name"`
	Asset    string `json:"asset,omitempty" jsonschema:"only accounts in this asset, for example USD"`
	LedgerID string `json:"ledger_id,omitempty" jsonschema:"only accounts in this ledger"`
	Limit    int    `json:"limit,omitempty" jsonschema:"how many results to return, 1 to 100; default 20"`
	Cursor   string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page"`
}

type listTransfersIn struct {
	Status      string     `json:"status,omitempty" jsonschema:"only transfers in this status"`
	AccountID   string     `json:"account_id,omitempty" jsonschema:"only transfers that touch this account"`
	InitiatedBy string     `json:"initiated_by,omitempty" jsonschema:"only transfers created by this principal; use your own ID from whoami to see yours"`
	Query       string     `json:"query,omitempty" jsonschema:"text to find in the reference, description or ID"`
	Since       *time.Time `json:"since,omitempty" jsonschema:"only transfers created at or after this RFC 3339 time"`
	Until       *time.Time `json:"until,omitempty" jsonschema:"only transfers created before this RFC 3339 time"`
	Limit       int        `json:"limit,omitempty" jsonschema:"how many results to return, 1 to 100; default 20"`
	Cursor      string     `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page"`
}

type listApprovalsIn struct {
	Status      string `json:"status,omitempty" jsonschema:"only approvals in this status"`
	RequestedBy string `json:"requested_by,omitempty" jsonschema:"only approvals requested by this principal"`
	Limit       int    `json:"limit,omitempty" jsonschema:"how many results to return, 1 to 100; default 20"`
	Cursor      string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous page"`
}

type legIn struct {
	Source      string `json:"source" jsonschema:"account that pays: an ID, or @code"`
	Destination string `json:"destination" jsonschema:"account that receives: an ID, or @code"`
	Asset       string `json:"asset" jsonschema:"asset code, for example USD"`
	Amount      string `json:"amount" jsonschema:"minor units as a string; 1250 is 12.50 USD"`
}

type transferIn struct {
	Reference   string          `json:"reference" jsonschema:"a unique name you choose for this payment, for example invoice-4417. Repeat the same reference when you retry, so that it is never paid twice"`
	Source      string          `json:"source,omitempty" jsonschema:"account that pays: an ID, or @code"`
	Destination string          `json:"destination,omitempty" jsonschema:"account that receives: an ID, or @code"`
	Asset       string          `json:"asset,omitempty" jsonschema:"asset code, for example USD"`
	Amount      string          `json:"amount,omitempty" jsonschema:"minor units as a string; 1250 is 12.50 USD"`
	Legs        []legIn         `json:"legs,omitempty" jsonschema:"only for payments with several parts that must succeed together; then leave out source, destination, asset and amount"`
	Mode        string          `json:"mode,omitempty" jsonschema:"post pays now; hold only reserves the funds until capture_transfer. Default post"`
	Rationale   string          `json:"rationale" jsonschema:"why this payment is needed, in one or two sentences. It is recorded permanently and shown to approvers"`
	TaskID      string          `json:"task_id,omitempty" jsonschema:"the task you are working on, if you have an ID for it"`
	TraceID     string          `json:"trace_id,omitempty" jsonschema:"a trace or conversation ID, if you have one"`
	Description string          `json:"description,omitempty" jsonschema:"short text for the statement"`
	ExecuteAt   *time.Time      `json:"execute_at,omitempty" jsonschema:"RFC 3339 time to pay later instead of now"`
	ExpiresAt   *time.Time      `json:"expires_at,omitempty" jsonschema:"with mode hold: RFC 3339 time when the funds are released automatically"`
	Metadata    domain.Metadata `json:"metadata,omitempty" jsonschema:"your own keys and values to store with the payment"`
}

// previewIn is transferIn without required fields: a preview is a question, not a payment.
type previewIn struct {
	Source      string  `json:"source,omitempty" jsonschema:"account that pays: an ID, or @code"`
	Destination string  `json:"destination,omitempty" jsonschema:"account that receives: an ID, or @code"`
	Asset       string  `json:"asset,omitempty" jsonschema:"asset code, for example USD"`
	Amount      string  `json:"amount,omitempty" jsonschema:"minor units as a string; 1250 is 12.50 USD"`
	Legs        []legIn `json:"legs,omitempty" jsonschema:"only for payments with several parts; then leave out source, destination, asset and amount"`
	Mode        string  `json:"mode,omitempty" jsonschema:"post or hold. Default post"`
	Rationale   string  `json:"rationale,omitempty" jsonschema:"why the payment is needed; some policies refuse payments without it"`
}

type partIn struct {
	Leg    int    `json:"leg" jsonschema:"position of the leg in the transfer's legs, starting at 0"`
	Amount string `json:"amount" jsonschema:"minor units as a string; 1250 is 12.50 USD"`
}

type captureIn struct {
	ID        string   `json:"id" jsonschema:"the held transfer's ID"`
	Reference string   `json:"reference" jsonschema:"a unique name you choose for this capture, for example shipment-1. It lets you repeat the call safely when you do not know whether it worked; a further capture of the same transfer needs a new one"`
	Legs      []partIn `json:"legs,omitempty" jsonschema:"how much to pay per leg; leave out to pay everything that is held"`
	KeepOpen  bool     `json:"keep_open,omitempty" jsonschema:"true keeps the rest reserved for a later capture; by default the rest is released"`
}

type reverseIn struct {
	ID          string   `json:"id" jsonschema:"the posted transfer's ID"`
	Reference   string   `json:"reference" jsonschema:"a unique name you choose for this reversal, for example refund-4417. Repeat it when you retry"`
	Rationale   string   `json:"rationale" jsonschema:"why the money must be returned"`
	TaskID      string   `json:"task_id,omitempty" jsonschema:"the task you are working on, if you have an ID for it"`
	TraceID     string   `json:"trace_id,omitempty" jsonschema:"a trace or conversation ID, if you have one"`
	Legs        []partIn `json:"legs,omitempty" jsonschema:"how much to return per leg; leave out to return everything not returned yet"`
	Description string   `json:"description,omitempty" jsonschema:"short text for the statement"`
}

// Schema refinements that struct tags cannot express.

func enumOf[T ~string](values ...T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}

func amounts(p map[string]*jsonschema.Schema) {
	if s := p["amount"]; s != nil {
		s.Pattern = `^[1-9][0-9]{0,35}$`
		s.Examples = []any{"1250"}
	}
	if s := p["legs"]; s != nil {
		amounts(s.Items.Properties)
	}
	if s := p["mode"]; s != nil {
		s.Enum = enumOf(domain.ModePost, domain.ModeHold)
	}
	one := 1
	for _, name := range []string{"reference", "rationale"} {
		if s := p[name]; s != nil {
			s.MinLength = &one
		}
	}
}

func paging(p map[string]*jsonschema.Schema) {
	lo, hi := 1.0, 100.0
	p["limit"].Minimum, p["limit"].Maximum = &lo, &hi
	// An empty filter would mean no filter. The empty cursor is the first page.
	one := 1
	for name, schema := range p {
		if schema.Type == "string" && name != "cursor" {
			schema.MinLength = &one
		}
	}
}

var no = false

func readOnly(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: &no}
}

func writing(title string) *mcp.ToolAnnotations {
	yes := true
	return &mcp.ToolAnnotations{Title: title, DestructiveHint: &yes, IdempotentHint: true, OpenWorldHint: &no}
}

var tools = []tool{
	define(mcp.Tool{Name: "whoami", Annotations: readOnly("Who am I, and what may I spend"),
		Description: "Your identity, scopes, spending policy and remaining budget, plus the scale of each asset. Call this first, and again before a large payment. " +
			"Amounts are minor units as strings: with scale 2, 1250 is 12.50."}, false, nil, whoami),
	define(mcp.Tool{Name: "find_accounts", Annotations: readOnly("Find accounts"),
		Description: "Search accounts by name, code or ID. Use it to get the account IDs for a payment, instead of guessing them. " +
			"balances.available is what an account can pay, in minor units as a string; 1250 is 12.50 USD."}, false, paging,
		func(ctx context.Context, c *caller, in findAccountsIn) (any, error) {
			return list(c.Ledger.ListAccounts(ctx, c.actor, domain.AccountFilter{ListOptions: pageIn{in.Limit, in.Cursor}.options(),
				LedgerID: in.LedgerID, Asset: in.Asset, Search: in.Query}))
		}),
	define(mcp.Tool{Name: "get_account", Annotations: readOnly("Get one account"),
		Description: "One account with its current balances. Use it when you know the account's ID or its code (written @code). " +
			"available = posted balance minus reserved funds, in minor units as a string; 1250 is 12.50 USD."}, false, describeID("the account's ID, or @code"),
		func(ctx context.Context, c *caller, in idIn) (any, error) {
			return c.Ledger.GetAccount(ctx, c.actor, in.ID)
		}),
	define(mcp.Tool{Name: "list_transfers", Annotations: readOnly("List transfers"),
		Description: "Transfers, newest first, with optional filters. Use it to see what was paid, or whether a payment already exists before you create one."}, false,
		func(p map[string]*jsonschema.Schema) {
			paging(p)
			p["status"].Enum = enumOf(domain.StatusScheduled, domain.StatusAwaitingApproval, domain.StatusHeld, domain.StatusPosted,
				domain.StatusReleased, domain.StatusRejected, domain.StatusExpired, domain.StatusFailed)
		},
		func(ctx context.Context, c *caller, in listTransfersIn) (any, error) {
			p, err := c.Ledger.ListTransfers(ctx, c.actor, domain.TransferFilter{ListOptions: pageIn{in.Limit, in.Cursor}.options(),
				Status: domain.TransferStatus(in.Status), AccountID: in.AccountID, InitiatedBy: in.InitiatedBy, Search: in.Query, Since: in.Since, Until: in.Until})
			views := make([]transferView, len(p.Data))
			for i, t := range p.Data {
				views[i] = view(t)
			}
			return list(domain.Page[transferView]{Data: views, NextCursor: p.NextCursor}, err)
		}),
	define(mcp.Tool{Name: "get_transfer", Annotations: readOnly("Get one transfer"),
		Description: "The current state of one transfer. Use it to check on a payment that was waiting for approval, held or scheduled. " +
			"Give its ID, or ref: followed by the reference you chose."}, false, describeID("the transfer's ID, or ref:<reference>"),
		func(ctx context.Context, c *caller, in idIn) (any, error) {
			t, err := c.Ledger.GetTransfer(ctx, c.actor, in.ID)
			if err != nil {
				return nil, err
			}
			return outcome(t, false), nil
		}),
	define(mcp.Tool{Name: "explain_transfer", Annotations: readOnly("Explain a transfer"),
		Description: "Everything known about one transfer: its legs, the policy decision that allowed it, its approval and its history of events. " +
			"Use it to answer why a payment was made, delayed or refused. Parts you may not see are listed under not_shown."}, false,
		describeID("the transfer's ID, or ref:<reference>"), explain),
	define(mcp.Tool{Name: "list_approvals", Annotations: readOnly("List approvals"),
		Description: "Payments that needed a person's decision, newest first, each with its transfer. Use status pending to see what is still waiting. " +
			"You can look but not decide: approval is always given by a person outside this interface."}, false,
		func(p map[string]*jsonschema.Schema) {
			paging(p)
			p["status"].Enum = enumOf(domain.ApprovalPending, domain.ApprovalApproved, domain.ApprovalRejected, domain.ApprovalExpired, domain.ApprovalCanceled)
		},
		func(ctx context.Context, c *caller, in listApprovalsIn) (any, error) {
			p, err := c.Agents.ListApprovals(ctx, c.actor, domain.ApprovalFilter{ListOptions: pageIn{in.Limit, in.Cursor}.options(),
				Status: domain.ApprovalStatus(in.Status), RequestedBy: in.RequestedBy})
			views := make([]approvalView, len(p.Data))
			for i, a := range p.Data {
				views[i] = viewApproval(a)
			}
			return list(domain.Page[approvalView]{Data: views, NextCursor: p.NextCursor}, err)
		}),
	define(mcp.Tool{Name: "get_audit_status", Annotations: readOnly("Audit status"),
		Description: "How far the tamper-evident audit chain has been sealed. Use it when someone asks whether the records are complete; unsealed events are normal for a few seconds."}, false, nil,
		func(ctx context.Context, c *caller, _ struct{}) (any, error) {
			return c.Audit.Status(ctx, c.actor)
		}),

	define(mcp.Tool{Name: "preview_transfer", Annotations: readOnly("Preview a payment"),
		Description: "Check what a payment would do, without paying or reserving anything: whether it would succeed, the policy decision, and, if you have the ledger:read scope, balances before and after. " +
			"Use it before create_transfer. amount is minor units as a string; 1250 is 12.50 USD. " +
			"If policy.decision is approval_required, the payment would wait for a person."}, true, amounts, preview),
	define(mcp.Tool{Name: "create_transfer", Annotations: writing("Make a payment"),
		Description: "Move money from one account to another, or reserve it with mode hold. amount is minor units as a string; 1250 is 12.50 USD. " +
			"A rationale is required. If outcome is approval_required, no money has moved: the funds are reserved until a person decides, so do not create the payment again. " +
			"After an error or timeout, repeat the call with the same reference and details; it cannot pay twice."}, true, amounts, createTransfer).retrying(retryReference),
	define(mcp.Tool{Name: "capture_transfer", Annotations: writing("Pay a held transfer"),
		Description: "Pay some or all of a transfer whose status is held. Whatever you do not capture is released, unless keep_open is true. " +
			"amount is minor units as a string; 1250 is 12.50 USD. A reference is always required, because without one a repeated call could pay again: " +
			"after an error or timeout, repeat the call with the same reference and details, and it cannot pay twice."}, true,
		amounts,
		func(ctx context.Context, c *caller, in captureIn) (any, error) {
			legs, err := parts(in.Legs)
			if err != nil {
				return nil, err
			}
			t, err := c.Ledger.CaptureTransfer(ctx, c.actor, in.ID, domain.CaptureTransfer{Reference: in.Reference, Legs: legs, KeepOpen: in.KeepOpen})
			if err != nil {
				return nil, err
			}
			return outcome(t, false), nil
		}).retrying(retryReference),
	define(mcp.Tool{Name: "release_transfer", Annotations: writing("Cancel a payment that has not been made"),
		Description: "Cancel a transfer that is held, scheduled or awaiting approval, and free its funds. No money moves. For a posted transfer use reverse_transfer."}, true,
		describeID("the transfer's ID"),
		func(ctx context.Context, c *caller, in idIn) (any, error) {
			t, err := c.Ledger.ReleaseTransfer(ctx, c.actor, in.ID)
			if err != nil {
				return nil, err
			}
			return outcome(t, false), nil
		}).retrying(retryRelease),
	define(mcp.Tool{Name: "reverse_transfer", Annotations: writing("Return a payment"),
		Description: "Send back some or all of a posted transfer as a new transfer in the opposite direction. The reversal follows your policy, so it can also be refused or need approval " +
			"(outcome approval_required: a person must decide). amount is minor units as a string; 1250 is 12.50 USD. A rationale is required."}, true, amounts, reverseTransfer).retrying(retryReference),
}

func describeID(text string) func(map[string]*jsonschema.Schema) {
	one := 1
	return func(p map[string]*jsonschema.Schema) { p["id"].Description, p["id"].MinLength = text, &one }
}
