// Package servicetest provides one fake of all four LedgerForge services, for testing the
// packages that expose them. It checks scopes the way the services promise to.
package servicetest

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// Call is one recorded service call.
type Call struct {
	Method string
	Actor  domain.Actor
	Args   []any
}

// Fake implements LedgerService, AgentService, AuditService and WebhookService.
type Fake struct {
	Keys     map[string]domain.Actor // secret to actor
	Results  map[string]any          // method to result; the zero value otherwise
	Errors   map[string]error        // method to error, returned after the scope check
	Panics   map[string]any          // method to panic value
	Replayed bool

	mu    sync.Mutex
	calls []Call
}

var (
	_ domain.LedgerService  = (*Fake)(nil)
	_ domain.AgentService   = (*Fake)(nil)
	_ domain.AuditService   = (*Fake)(nil)
	_ domain.WebhookService = (*Fake)(nil)
)

func New() *Fake {
	return &Fake{Keys: map[string]domain.Actor{}, Results: map[string]any{}, Errors: map[string]error{}, Panics: map[string]any{}}
}

// Key registers a secret for an agent with the given scopes.
func (f *Fake) Key(secret string, scopes ...string) domain.Actor {
	a := domain.Actor{WorkspaceID: "wsp_1", KeyID: "key_" + secret, Principal: domain.Principal{
		ID: "prn_" + secret, RootID: "prn_" + secret, Kind: domain.PrincipalAgent, Name: secret, Scopes: scopes, Status: domain.PrincipalActive}}
	f.Keys[secret] = a
	return a
}

// Calls returns the recorded calls, and Last the latest one to a method.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

func (f *Fake) Last(method string) (Call, bool) {
	calls := f.Calls()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Method == method {
			return calls[i], true
		}
	}
	return Call{}, false
}

func (f *Fake) enter(method string, a domain.Actor, scope string, args ...any) error {
	f.mu.Lock()
	f.calls = append(f.calls, Call{Method: method, Actor: a, Args: args})
	f.mu.Unlock()
	if p := f.Panics[method]; p != nil {
		panic(p)
	}
	switch scope {
	case "":
	case "operator":
		if !a.Operator {
			return domain.Forbidden("only an operator may do this")
		}
	default:
		if err := a.Require(scope); err != nil {
			return err
		}
	}
	return f.Errors[method]
}

func result[T any](f *Fake, method string) T {
	v, _ := f.Results[method].(T)
	return v
}

func (f *Fake) Authenticate(_ context.Context, secret string) (domain.Actor, error) {
	if err := f.Errors["Authenticate"]; err != nil {
		return domain.Actor{}, err
	}
	a, ok := f.Keys[secret]
	if !ok {
		return domain.Actor{}, domain.E(http.StatusUnauthorized, domain.CodeUnauthenticated, "the API key is not valid")
	}
	return a, nil
}

func (f *Fake) ActAsHuman(_ context.Context, operator domain.Actor, externalID, name string, scopes []string) (domain.Actor, error) {
	if err := f.enter("ActAsHuman", operator, "operator", externalID, name, scopes); err != nil {
		return domain.Actor{}, err
	}
	return domain.Actor{WorkspaceID: operator.WorkspaceID, Principal: domain.Principal{
		ID: "prn_human", RootID: "prn_human", Kind: domain.PrincipalHuman, ExternalID: externalID, Name: name, Scopes: scopes}}, nil
}

func (f *Fake) RunDue(context.Context, int) (int, error)     { return 0, f.Errors["RunDue"] }
func (f *Fake) Seal(context.Context, int) (int, error)       { return 0, f.Errors["Seal"] }
func (f *Fake) DeliverDue(context.Context, int) (int, error) { return 0, f.Errors["DeliverDue"] }

func (f *Fake) PutAsset(_ context.Context, a domain.Actor, code string, scale int) (domain.Asset, error) {
	if err := f.enter("PutAsset", a, domain.ScopeLedgerWrite, code, scale); err != nil {
		return domain.Asset{}, err
	}
	return result[domain.Asset](f, "PutAsset"), nil
}

func (f *Fake) ListAssets(_ context.Context, a domain.Actor) ([]domain.Asset, error) {
	if err := f.enter("ListAssets", a, domain.ScopeLedgerRead); err != nil {
		return nil, err
	}
	return result[[]domain.Asset](f, "ListAssets"), nil
}

func (f *Fake) CreateLedger(_ context.Context, a domain.Actor, in domain.CreateLedger) (domain.Ledger, error) {
	if err := f.enter("CreateLedger", a, domain.ScopeLedgerWrite, in); err != nil {
		return domain.Ledger{}, err
	}
	return result[domain.Ledger](f, "CreateLedger"), nil
}

func (f *Fake) GetLedger(_ context.Context, a domain.Actor, id string) (domain.Ledger, error) {
	if err := f.enter("GetLedger", a, domain.ScopeLedgerRead, id); err != nil {
		return domain.Ledger{}, err
	}
	return result[domain.Ledger](f, "GetLedger"), nil
}

func (f *Fake) ListLedgers(_ context.Context, a domain.Actor, o domain.ListOptions) (domain.Page[domain.Ledger], error) {
	if err := f.enter("ListLedgers", a, domain.ScopeLedgerRead, o); err != nil {
		return domain.Page[domain.Ledger]{}, err
	}
	return result[domain.Page[domain.Ledger]](f, "ListLedgers"), nil
}

func (f *Fake) CreateAccount(_ context.Context, a domain.Actor, in domain.CreateAccount) (domain.Account, error) {
	if err := f.enter("CreateAccount", a, domain.ScopeLedgerWrite, in); err != nil {
		return domain.Account{}, err
	}
	return result[domain.Account](f, "CreateAccount"), nil
}

func (f *Fake) GetAccount(_ context.Context, a domain.Actor, idOrCode string) (domain.Account, error) {
	if err := f.enter("GetAccount", a, domain.ScopeLedgerRead, idOrCode); err != nil {
		return domain.Account{}, err
	}
	return result[domain.Account](f, "GetAccount"), nil
}

func (f *Fake) ListAccounts(_ context.Context, a domain.Actor, filter domain.AccountFilter) (domain.Page[domain.Account], error) {
	if err := f.enter("ListAccounts", a, domain.ScopeLedgerRead, filter); err != nil {
		return domain.Page[domain.Account]{}, err
	}
	return result[domain.Page[domain.Account]](f, "ListAccounts"), nil
}

func (f *Fake) UpdateAccount(_ context.Context, a domain.Actor, id string, in domain.UpdateAccount) (domain.Account, error) {
	if err := f.enter("UpdateAccount", a, domain.ScopeLedgerWrite, id, in); err != nil {
		return domain.Account{}, err
	}
	return result[domain.Account](f, "UpdateAccount"), nil
}

func (f *Fake) BalancesAt(_ context.Context, a domain.Actor, id string, at time.Time) (domain.Balances, error) {
	if err := f.enter("BalancesAt", a, domain.ScopeLedgerRead, id, at); err != nil {
		return domain.Balances{}, err
	}
	return result[domain.Balances](f, "BalancesAt"), nil
}

func (f *Fake) ListEntries(_ context.Context, a domain.Actor, accountID string, o domain.ListOptions) (domain.Page[domain.Entry], error) {
	if err := f.enter("ListEntries", a, domain.ScopeLedgerRead, accountID, o); err != nil {
		return domain.Page[domain.Entry]{}, err
	}
	return result[domain.Page[domain.Entry]](f, "ListEntries"), nil
}

func (f *Fake) CreateTransfer(_ context.Context, a domain.Actor, in domain.CreateTransfer) (domain.Transfer, bool, error) {
	if err := f.enter("CreateTransfer", a, domain.ScopeTransfersWrite, in); err != nil {
		return domain.Transfer{}, false, err
	}
	return result[domain.Transfer](f, "CreateTransfer"), f.Replayed, nil
}

func (f *Fake) CreateBatch(_ context.Context, a domain.Actor, in []domain.CreateTransfer) ([]domain.Transfer, error) {
	if err := f.enter("CreateBatch", a, domain.ScopeTransfersWrite, in); err != nil {
		return nil, err
	}
	return result[[]domain.Transfer](f, "CreateBatch"), nil
}

func (f *Fake) PreviewTransfer(_ context.Context, a domain.Actor, in domain.CreateTransfer) (domain.Preview, error) {
	if err := f.enter("PreviewTransfer", a, domain.ScopeTransfersWrite, in); err != nil {
		return domain.Preview{}, err
	}
	return result[domain.Preview](f, "PreviewTransfer"), nil
}

func (f *Fake) GetTransfer(_ context.Context, a domain.Actor, idOrRef string) (domain.Transfer, error) {
	if err := f.enter("GetTransfer", a, domain.ScopeTransfersRead, idOrRef); err != nil {
		return domain.Transfer{}, err
	}
	return result[domain.Transfer](f, "GetTransfer"), nil
}

func (f *Fake) ListTransfers(_ context.Context, a domain.Actor, filter domain.TransferFilter) (domain.Page[domain.Transfer], error) {
	if err := f.enter("ListTransfers", a, domain.ScopeTransfersRead, filter); err != nil {
		return domain.Page[domain.Transfer]{}, err
	}
	return result[domain.Page[domain.Transfer]](f, "ListTransfers"), nil
}

func (f *Fake) CaptureTransfer(_ context.Context, a domain.Actor, id string, in domain.CaptureTransfer) (domain.Transfer, error) {
	if err := f.enter("CaptureTransfer", a, domain.ScopeTransfersWrite, id, in); err != nil {
		return domain.Transfer{}, err
	}
	return result[domain.Transfer](f, "CaptureTransfer"), nil
}

func (f *Fake) ReleaseTransfer(_ context.Context, a domain.Actor, id string) (domain.Transfer, error) {
	if err := f.enter("ReleaseTransfer", a, domain.ScopeTransfersWrite, id); err != nil {
		return domain.Transfer{}, err
	}
	return result[domain.Transfer](f, "ReleaseTransfer"), nil
}

func (f *Fake) ReverseTransfer(_ context.Context, a domain.Actor, id string, in domain.ReverseTransfer) (domain.Transfer, bool, error) {
	if err := f.enter("ReverseTransfer", a, domain.ScopeTransfersWrite, id, in); err != nil {
		return domain.Transfer{}, false, err
	}
	return result[domain.Transfer](f, "ReverseTransfer"), f.Replayed, nil
}

func (f *Fake) PreviewReversal(_ context.Context, a domain.Actor, id string, in domain.ReverseTransfer) (domain.Preview, error) {
	if err := f.enter("PreviewReversal", a, domain.ScopeTransfersWrite, id, in); err != nil {
		return domain.Preview{}, err
	}
	return result[domain.Preview](f, "PreviewReversal"), nil
}

func (f *Fake) CreatePrincipal(_ context.Context, a domain.Actor, in domain.CreatePrincipal) (domain.Principal, error) {
	if err := f.enter("CreatePrincipal", a, domain.ScopeAgentsDelegate, in); err != nil {
		return domain.Principal{}, err
	}
	return result[domain.Principal](f, "CreatePrincipal"), nil
}

func (f *Fake) GetPrincipal(_ context.Context, a domain.Actor, id string) (domain.Principal, error) {
	if err := f.enter("GetPrincipal", a, domain.ScopeAgentsRead, id); err != nil {
		return domain.Principal{}, err
	}
	return result[domain.Principal](f, "GetPrincipal"), nil
}

func (f *Fake) ListPrincipals(_ context.Context, a domain.Actor, filter domain.PrincipalFilter) (domain.Page[domain.Principal], error) {
	if err := f.enter("ListPrincipals", a, domain.ScopeAgentsRead, filter); err != nil {
		return domain.Page[domain.Principal]{}, err
	}
	return result[domain.Page[domain.Principal]](f, "ListPrincipals"), nil
}

func (f *Fake) FreezePrincipal(_ context.Context, a domain.Actor, id, reason string) (domain.Principal, error) {
	if err := f.enter("FreezePrincipal", a, domain.ScopeAgentsManage, id, reason); err != nil {
		return domain.Principal{}, err
	}
	return result[domain.Principal](f, "FreezePrincipal"), nil
}

func (f *Fake) UnfreezePrincipal(_ context.Context, a domain.Actor, id string) (domain.Principal, error) {
	if err := f.enter("UnfreezePrincipal", a, domain.ScopeAgentsManage, id); err != nil {
		return domain.Principal{}, err
	}
	return result[domain.Principal](f, "UnfreezePrincipal"), nil
}

func (f *Fake) RevokePrincipal(_ context.Context, a domain.Actor, id string) (domain.Principal, error) {
	if err := f.enter("RevokePrincipal", a, domain.ScopeAgentsManage, id); err != nil {
		return domain.Principal{}, err
	}
	return result[domain.Principal](f, "RevokePrincipal"), nil
}

func (f *Fake) CreateKey(_ context.Context, a domain.Actor, principalID string, in domain.CreateKey) (domain.APIKey, error) {
	if err := f.enter("CreateKey", a, domain.ScopeAgentsManage, principalID, in); err != nil {
		return domain.APIKey{}, err
	}
	return result[domain.APIKey](f, "CreateKey"), nil
}

func (f *Fake) ListKeys(_ context.Context, a domain.Actor, principalID string) ([]domain.APIKey, error) {
	if err := f.enter("ListKeys", a, domain.ScopeAgentsManage, principalID); err != nil {
		return nil, err
	}
	return result[[]domain.APIKey](f, "ListKeys"), nil
}

func (f *Fake) RevokeKey(_ context.Context, a domain.Actor, keyID string) (domain.APIKey, error) {
	if err := f.enter("RevokeKey", a, domain.ScopeAgentsManage, keyID); err != nil {
		return domain.APIKey{}, err
	}
	return result[domain.APIKey](f, "RevokeKey"), nil
}

func (f *Fake) GetPolicy(_ context.Context, a domain.Actor, principalID string) (domain.Policy, error) {
	if err := f.enter("GetPolicy", a, domain.ScopeAgentsRead, principalID); err != nil {
		return domain.Policy{}, err
	}
	return result[domain.Policy](f, "GetPolicy"), nil
}

func (f *Fake) PutPolicy(_ context.Context, a domain.Actor, principalID string, doc domain.PolicyDocument, expectedVersion *int64) (domain.Policy, error) {
	if err := f.enter("PutPolicy", a, domain.ScopeAgentsManage, principalID, doc, expectedVersion); err != nil {
		return domain.Policy{}, err
	}
	return result[domain.Policy](f, "PutPolicy"), nil
}

func (f *Fake) DeletePolicy(_ context.Context, a domain.Actor, principalID string, expectedVersion *int64) error {
	return f.enter("DeletePolicy", a, domain.ScopeAgentsManage, principalID, expectedVersion)
}

func (f *Fake) EffectivePolicy(_ context.Context, a domain.Actor, principalID string) (domain.EffectivePolicy, error) {
	if err := f.enter("EffectivePolicy", a, "", principalID); err != nil {
		return domain.EffectivePolicy{}, err
	}
	return result[domain.EffectivePolicy](f, "EffectivePolicy"), nil
}

func (f *Fake) ListAdmissions(_ context.Context, a domain.Actor, filter domain.AdmissionFilter) (domain.Page[domain.Admission], error) {
	if err := f.enter("ListAdmissions", a, domain.ScopeAgentsRead, filter); err != nil {
		return domain.Page[domain.Admission]{}, err
	}
	return result[domain.Page[domain.Admission]](f, "ListAdmissions"), nil
}

func (f *Fake) ListApprovals(_ context.Context, a domain.Actor, filter domain.ApprovalFilter) (domain.Page[domain.Approval], error) {
	if err := f.enter("ListApprovals", a, domain.ScopeApprovalsRead, filter); err != nil {
		return domain.Page[domain.Approval]{}, err
	}
	return result[domain.Page[domain.Approval]](f, "ListApprovals"), nil
}

func (f *Fake) GetApproval(_ context.Context, a domain.Actor, id string) (domain.Approval, error) {
	if err := f.enter("GetApproval", a, domain.ScopeApprovalsRead, id); err != nil {
		return domain.Approval{}, err
	}
	return result[domain.Approval](f, "GetApproval"), nil
}

func (f *Fake) DecideApproval(_ context.Context, a domain.Actor, id string, in domain.DecideApproval) (domain.Approval, error) {
	if err := f.enter("DecideApproval", a, domain.ScopeApprovalsDecide, id, in); err != nil {
		return domain.Approval{}, err
	}
	return result[domain.Approval](f, "DecideApproval"), nil
}

func (f *Fake) GetWorkspace(_ context.Context, a domain.Actor) (domain.Workspace, error) {
	if err := f.enter("GetWorkspace", a, ""); err != nil {
		return domain.Workspace{}, err
	}
	return result[domain.Workspace](f, "GetWorkspace"), nil
}

func (f *Fake) HaltWorkspace(_ context.Context, a domain.Actor, reason string) (domain.Workspace, error) {
	if err := f.enter("HaltWorkspace", a, domain.ScopeAgentsManage, reason); err != nil {
		return domain.Workspace{}, err
	}
	return result[domain.Workspace](f, "HaltWorkspace"), nil
}

func (f *Fake) ResumeWorkspace(_ context.Context, a domain.Actor) (domain.Workspace, error) {
	if err := f.enter("ResumeWorkspace", a, domain.ScopeAgentsManage); err != nil {
		return domain.Workspace{}, err
	}
	return result[domain.Workspace](f, "ResumeWorkspace"), nil
}

func (f *Fake) CreateWorkspace(_ context.Context, operator domain.Actor, name string, metadata domain.Metadata) (domain.Workspace, error) {
	if err := f.enter("CreateWorkspace", operator, "operator", name, metadata); err != nil {
		return domain.Workspace{}, err
	}
	return result[domain.Workspace](f, "CreateWorkspace"), nil
}

func (f *Fake) ListWorkspaces(_ context.Context, operator domain.Actor, o domain.ListOptions) (domain.Page[domain.Workspace], error) {
	if err := f.enter("ListWorkspaces", operator, "operator", o); err != nil {
		return domain.Page[domain.Workspace]{}, err
	}
	return result[domain.Page[domain.Workspace]](f, "ListWorkspaces"), nil
}

func (f *Fake) Usage(_ context.Context, operator domain.Actor, workspaceID string, from, to time.Time) (domain.Usage, error) {
	if err := f.enter("Usage", operator, "operator", workspaceID, from, to); err != nil {
		return domain.Usage{}, err
	}
	return result[domain.Usage](f, "Usage"), nil
}

func (f *Fake) ListEvents(_ context.Context, a domain.Actor, filter domain.EventFilter) (domain.Page[domain.Event], error) {
	if err := f.enter("ListEvents", a, domain.ScopeAuditRead, filter); err != nil {
		return domain.Page[domain.Event]{}, err
	}
	return result[domain.Page[domain.Event]](f, "ListEvents"), nil
}

func (f *Fake) Status(_ context.Context, a domain.Actor) (domain.AuditStatus, error) {
	if err := f.enter("Status", a, domain.ScopeAuditRead); err != nil {
		return domain.AuditStatus{}, err
	}
	return result[domain.AuditStatus](f, "Status"), nil
}

func (f *Fake) ResumeSealing(_ context.Context, operator domain.Actor) (domain.SealingResume, error) {
	if err := f.enter("ResumeSealing", operator, "operator"); err != nil {
		return domain.SealingResume{}, err
	}
	return result[domain.SealingResume](f, "ResumeSealing"), nil
}

func (f *Fake) Verify(_ context.Context, a domain.Actor, anchor []domain.Checkpoint) (domain.AuditReport, error) {
	if err := f.enter("Verify", a, domain.ScopeAuditRead, anchor); err != nil {
		return domain.AuditReport{}, err
	}
	return result[domain.AuditReport](f, "Verify"), nil
}

func (f *Fake) ListCheckpoints(_ context.Context, a domain.Actor, o domain.ListOptions) (domain.Page[domain.Checkpoint], error) {
	if err := f.enter("ListCheckpoints", a, domain.ScopeAuditRead, o); err != nil {
		return domain.Page[domain.Checkpoint]{}, err
	}
	return result[domain.Page[domain.Checkpoint]](f, "ListCheckpoints"), nil
}

func (f *Fake) TransferReceipts(_ context.Context, a domain.Actor, transferID string) ([]domain.Receipt, error) {
	if err := f.enter("TransferReceipts", a, domain.ScopeAuditRead, transferID); err != nil {
		return nil, err
	}
	return result[[]domain.Receipt](f, "TransferReceipts"), nil
}

func (f *Fake) CreateEndpoint(_ context.Context, a domain.Actor, in domain.CreateWebhook) (domain.WebhookEndpoint, error) {
	if err := f.enter("CreateEndpoint", a, domain.ScopeWebhooksManage, in); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	return result[domain.WebhookEndpoint](f, "CreateEndpoint"), nil
}

func (f *Fake) ListEndpoints(_ context.Context, a domain.Actor) ([]domain.WebhookEndpoint, error) {
	if err := f.enter("ListEndpoints", a, domain.ScopeWebhooksManage); err != nil {
		return nil, err
	}
	return result[[]domain.WebhookEndpoint](f, "ListEndpoints"), nil
}

func (f *Fake) SetEndpointEnabled(_ context.Context, a domain.Actor, id string, enabled bool) (domain.WebhookEndpoint, error) {
	if err := f.enter("SetEndpointEnabled", a, domain.ScopeWebhooksManage, id, enabled); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	return result[domain.WebhookEndpoint](f, "SetEndpointEnabled"), nil
}

func (f *Fake) ListDeliveries(_ context.Context, a domain.Actor, endpointID string, o domain.ListOptions) (domain.Page[domain.WebhookDelivery], error) {
	if err := f.enter("ListDeliveries", a, domain.ScopeWebhooksManage, endpointID, o); err != nil {
		return domain.Page[domain.WebhookDelivery]{}, err
	}
	return result[domain.Page[domain.WebhookDelivery]](f, "ListDeliveries"), nil
}

func (f *Fake) Redeliver(_ context.Context, a domain.Actor, deliveryID string) (domain.WebhookDelivery, error) {
	if err := f.enter("Redeliver", a, domain.ScopeWebhooksManage, deliveryID); err != nil {
		return domain.WebhookDelivery{}, err
	}
	return result[domain.WebhookDelivery](f, "Redeliver"), nil
}
