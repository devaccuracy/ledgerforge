package ledgerforge

import (
	"context"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type reason struct {
	Reason string `json:"reason"`
}

type Transfers struct{ c *Client }

// Create moves money. It is retried, because the reference makes that safe. Check Status:
// StatusAwaitingApproval means that nothing has moved yet.
func (s *Transfers) Create(ctx context.Context, in CreateTransfer) (Transfer, error) {
	return s.make(ctx, path("transfers"), in)
}

// Hold reserves money until Capture or Release.
func (s *Transfers) Hold(ctx context.Context, in CreateTransfer) (Transfer, error) {
	in.Mode = "hold"
	return s.Create(ctx, in)
}

func (s *Transfers) Preview(ctx context.Context, in CreateTransfer) (Preview, error) {
	var out Preview
	_, err := s.c.send(ctx, http.MethodPost, path("transfers", "preview"), nil, in, &out, read, "would_succeed")
	return out, err
}

// Capture pays a hold. It is retried only with a Reference, which makes sure that it cannot
// pay twice.
func (s *Transfers) Capture(ctx context.Context, id string, in CaptureTransfer) (Transfer, error) {
	var out Transfer
	rep := never
	if in.Reference != "" {
		rep = capture
	}
	_, err := s.c.send(ctx, http.MethodPost, path("transfers", id, "capture"), nil, in, &out, rep, "id")
	return out, err
}

func (s *Transfers) Release(ctx context.Context, id string) (Transfer, error) {
	return post[Transfer](ctx, s.c, path("transfers", id, "release"), nil)
}

// Reverse returns money. It is retried, because the reference makes that safe.
func (s *Transfers) Reverse(ctx context.Context, id string, in ReverseTransfer) (Transfer, error) {
	return s.make(ctx, path("transfers", id, "reverse"), in)
}

func (s *Transfers) Get(ctx context.Context, id string) (Transfer, error) {
	return get[Transfer](ctx, s.c, path("transfers", id), nil)
}

func (s *Transfers) GetByReference(ctx context.Context, reference string) (Transfer, error) {
	return s.Get(ctx, "ref:"+reference)
}

func (f TransferFilter) query() url.Values {
	return f.ListParams.query("status", string(f.Status), "account_id", f.AccountID, "initiated_by", f.InitiatedBy,
		"search", f.Search, "since", formatTime(f.Since), "until", formatTime(f.Until))
}

func (s *Transfers) List(ctx context.Context, f TransferFilter) (Page[Transfer], error) {
	return getPage[Transfer](ctx, s.c, path("transfers"), f.query())
}

func (s *Transfers) All(ctx context.Context, f TransferFilter) iter.Seq2[Transfer, error] {
	return all[Transfer](ctx, s.c, path("transfers"), f.query())
}

func (s *Transfers) make(ctx context.Context, path string, in any) (Transfer, error) {
	var out Transfer
	header, err := s.c.send(ctx, http.MethodPost, path, nil, in, &out, transfer, "id")
	out.Replayed = err == nil && header.Get("Idempotent-Replayed") == "true"
	return out, err
}

// Accounts can be named by ID or by "@code".
type Accounts struct{ c *Client }

func (s *Accounts) Create(ctx context.Context, in CreateAccount) (Account, error) {
	return post[Account](ctx, s.c, path("accounts"), in)
}

func (s *Accounts) Get(ctx context.Context, account string) (Account, error) {
	return get[Account](ctx, s.c, path("accounts", account), nil)
}

func (s *Accounts) Update(ctx context.Context, account string, in UpdateAccount) (Account, error) {
	return call[Account](ctx, s.c, http.MethodPatch, path("accounts", account), nil, in, never, "id")
}

// Balances returns the live balances, with holds.
func (s *Accounts) Balances(ctx context.Context, account string) (Balances, error) {
	return getWith[Balances](ctx, s.c, path("accounts", account, "balances"), nil, "balance")
}

// BalancesAt returns the posted balances at a past time, without holds.
func (s *Accounts) BalancesAt(ctx context.Context, account string, at time.Time) (Balances, error) {
	return getWith[Balances](ctx, s.c, path("accounts", account, "balances"), url.Values{"at": {at.UTC().Format(time.RFC3339Nano)}}, "balance")
}

func (f AccountFilter) query() url.Values {
	return f.ListParams.query("ledger_id", f.LedgerID, "asset", f.Asset, "code", f.Code, "search", f.Search)
}

func (s *Accounts) List(ctx context.Context, f AccountFilter) (Page[Account], error) {
	return getPage[Account](ctx, s.c, path("accounts"), f.query())
}

func (s *Accounts) All(ctx context.Context, f AccountFilter) iter.Seq2[Account, error] {
	return all[Account](ctx, s.c, path("accounts"), f.query())
}

func (s *Accounts) ListEntries(ctx context.Context, account string, p ListParams) (Page[Entry], error) {
	return getPage[Entry](ctx, s.c, path("accounts", account, "entries"), p.query())
}

func (s *Accounts) AllEntries(ctx context.Context, account string, p ListParams) iter.Seq2[Entry, error] {
	return all[Entry](ctx, s.c, path("accounts", account, "entries"), p.query())
}

type Ledgers struct{ c *Client }

func (s *Ledgers) Create(ctx context.Context, in CreateLedger) (Ledger, error) {
	return post[Ledger](ctx, s.c, path("ledgers"), in)
}

func (s *Ledgers) Get(ctx context.Context, id string) (Ledger, error) {
	return get[Ledger](ctx, s.c, path("ledgers", id), nil)
}

func (s *Ledgers) List(ctx context.Context, p ListParams) (Page[Ledger], error) {
	return getPage[Ledger](ctx, s.c, path("ledgers"), p.query())
}

func (s *Ledgers) All(ctx context.Context, p ListParams) iter.Seq2[Ledger, error] {
	return all[Ledger](ctx, s.c, path("ledgers"), p.query())
}

// Agents manages agents, and also services and humans.
type Agents struct{ c *Client }

func (s *Agents) Create(ctx context.Context, in CreateAgent) (Principal, error) {
	return post[Principal](ctx, s.c, path("agents"), in)
}

func (s *Agents) Get(ctx context.Context, id string) (Principal, error) {
	return get[Principal](ctx, s.c, path("agents", id), nil)
}

func (f AgentFilter) query() url.Values {
	return f.ListParams.query("kind", f.Kind, "parent_id", f.ParentID, "root_id", f.RootID)
}

func (s *Agents) List(ctx context.Context, f AgentFilter) (Page[Principal], error) {
	return getPage[Principal](ctx, s.c, path("agents"), f.query())
}

func (s *Agents) All(ctx context.Context, f AgentFilter) iter.Seq2[Principal, error] {
	return all[Principal](ctx, s.c, path("agents"), f.query())
}

// Freeze stops the agent and everything it delegated to, at once.
func (s *Agents) Freeze(ctx context.Context, id, why string) (Principal, error) {
	return post[Principal](ctx, s.c, path("agents", id, "freeze"), reason{why})
}

func (s *Agents) Unfreeze(ctx context.Context, id string) (Principal, error) {
	return post[Principal](ctx, s.c, path("agents", id, "unfreeze"), nil)
}

// Revoke is permanent, and includes descendants and keys.
func (s *Agents) Revoke(ctx context.Context, id string) (Principal, error) {
	return post[Principal](ctx, s.c, path("agents", id, "revoke"), nil)
}

type Keys struct{ c *Client }

// Create returns the only response that has the key's Secret.
func (s *Keys) Create(ctx context.Context, agentID string, in CreateKey) (APIKey, error) {
	return post[APIKey](ctx, s.c, path("agents", agentID, "keys"), in)
}

func (s *Keys) List(ctx context.Context, agentID string) ([]APIKey, error) {
	p, err := getPage[APIKey](ctx, s.c, path("agents", agentID, "keys"), nil)
	return p.Data, err
}

func (s *Keys) Revoke(ctx context.Context, keyID string) (APIKey, error) {
	return call[APIKey](ctx, s.c, http.MethodDelete, path("keys", keyID), nil, nil, never, "id")
}

type Policies struct{ c *Client }

func (s *Policies) Get(ctx context.Context, agentID string) (Policy, error) {
	return getWith[Policy](ctx, s.c, path("agents", agentID, "policy"), nil, "principal_id")
}

func (s *Policies) Put(ctx context.Context, agentID string, doc PolicyDocument) (Policy, error) {
	return s.PutVersion(ctx, agentID, PutPolicy{PolicyDocument: doc})
}

// PutVersion is Put that can name the version the change is based on.
func (s *Policies) PutVersion(ctx context.Context, agentID string, in PutPolicy) (Policy, error) {
	if in.Rules == nil {
		in.Rules = []Rule{}
	}
	return call[Policy](ctx, s.c, http.MethodPut, path("agents", agentID, "policy"), nil, in, never, "principal_id")
}

func (s *Policies) Delete(ctx context.Context, agentID string) error {
	_, err := s.c.send(ctx, http.MethodDelete, path("agents", agentID, "policy"), nil, nil, nil, never, "")
	return err
}

// DeleteVersion is Delete that is refused with version_conflict unless expected is in force.
func (s *Policies) DeleteVersion(ctx context.Context, agentID string, expected int64) error {
	query := url.Values{"expected_version": {strconv.FormatInt(expected, 10)}}
	_, err := s.c.send(ctx, http.MethodDelete, path("agents", agentID, "policy"), query, nil, nil, never, "")
	return err
}

// Effective returns what the agent may really do after its ancestors' policies, with budgets.
func (s *Policies) Effective(ctx context.Context, agentID string) (EffectivePolicy, error) {
	return getWith[EffectivePolicy](ctx, s.c, path("agents", agentID, "effective-policy"), nil, "principal_id")
}

type Approvals struct{ c *Client }

func (s *Approvals) Get(ctx context.Context, id string) (Approval, error) {
	return get[Approval](ctx, s.c, path("approvals", id), nil)
}

func (f ApprovalFilter) query() url.Values {
	return f.ListParams.query("status", f.Status, "requested_by", f.RequestedBy)
}

func (s *Approvals) List(ctx context.Context, f ApprovalFilter) (Page[Approval], error) {
	return getPage[Approval](ctx, s.c, path("approvals"), f.query())
}

func (s *Approvals) All(ctx context.Context, f ApprovalFilter) iter.Seq2[Approval, error] {
	return all[Approval](ctx, s.c, path("approvals"), f.query())
}

func (s *Approvals) Approve(ctx context.Context, id, why string) (Approval, error) {
	return post[Approval](ctx, s.c, path("approvals", id, "approve"), reason{why})
}

func (s *Approvals) Reject(ctx context.Context, id, why string) (Approval, error) {
	return post[Approval](ctx, s.c, path("approvals", id, "reject"), reason{why})
}

type Events struct{ c *Client }

func (f EventFilter) query() url.Values {
	return f.ListParams.query("type", f.Type, "subject_id", f.SubjectID, "actor_id", f.ActorID)
}

func (s *Events) List(ctx context.Context, f EventFilter) (Page[Event], error) {
	return getPage[Event](ctx, s.c, path("events"), f.query())
}

func (s *Events) All(ctx context.Context, f EventFilter) iter.Seq2[Event, error] {
	return all[Event](ctx, s.c, path("events"), f.query())
}

type Receipts struct{ c *Client }

// ForTransfer fails with code "invalid_state" until every event of the transfer is sealed,
// which usually takes seconds.
func (s *Receipts) ForTransfer(ctx context.Context, transferID string) ([]Receipt, error) {
	p, err := getPage[Receipt](ctx, s.c, path("transfers", transferID, "receipts"), nil)
	return p.Data, err
}
