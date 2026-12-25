package mcp

import (
	"context"
	"crypto/rand"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

type listOut[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor"`
}

func list[T any](p domain.Page[T], err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if p.Data == nil {
		p.Data = []T{}
	}
	return listOut[T]{Data: p.Data, NextCursor: p.NextCursor}, nil
}

// transferView labels the intent, because a model reading it could take a claim for a fact.
type transferView struct {
	domain.Transfer
	IntentNote string `json:"intent_note,omitempty"`
}

func view(t domain.Transfer) transferView {
	v := transferView{Transfer: t}
	if !t.Intent.Empty() {
		v.IntentNote = intentNote
	}
	return v
}

type approvalView struct {
	domain.Approval
	Transfer *transferView `json:"transfer,omitempty"`
}

func viewApproval(a domain.Approval) approvalView {
	v := approvalView{Approval: a}
	if a.Transfer != nil {
		t := view(*a.Transfer)
		v.Transfer = &t
	}
	return v
}

type outcomeOut struct {
	Outcome  string       `json:"outcome"`
	Next     string       `json:"next"`
	Replayed bool         `json:"replayed,omitempty"`
	Transfer transferView `json:"transfer"`
}

func outcome(t domain.Transfer, replayed bool) outcomeOut {
	out := outcomeOut{Outcome: string(t.Status), Next: statusNext(t), Replayed: replayed, Transfer: view(t)}
	if t.Status == domain.StatusAwaitingApproval {
		out.Outcome = string(domain.DecisionApprovalRequired)
	}
	if partlyPaid(t) != "" {
		out.Outcome = "partly_paid"
	}
	return out
}

type whoamiOut struct {
	WorkspaceID string                  `json:"workspace_id"`
	Operator    bool                    `json:"operator,omitempty"`
	Principal   *domain.Principal       `json:"principal"`
	Policy      *domain.EffectivePolicy `json:"effective_policy"`
	Assets      []domain.Asset          `json:"assets,omitempty"`
	CanPay      bool                    `json:"can_pay"`
	Reason      string                  `json:"cannot_pay_reason,omitempty"`
	Note        string                  `json:"note"`
}

func whoami(ctx context.Context, c *caller, _ struct{}) (any, error) {
	out := whoamiOut{WorkspaceID: c.actor.WorkspaceID, Operator: c.actor.Operator,
		Note: "effective_policy.budgets shows what is left in each window; budgets of agents above you count too. Amounts are minor units: divide by 10 to the power of the asset's scale to read them."}
	if c.actor.Principal.ID != "" {
		out.Principal = &c.actor.Principal
		policy, err := c.Agents.EffectivePolicy(ctx, c.actor, c.actor.Principal.ID)
		if err != nil {
			return nil, err
		}
		out.Policy = &policy
	}
	workspace, err := c.Agents.GetWorkspace(ctx, c.actor)
	if err != nil {
		return nil, err
	}
	out.Reason = cannotPay(c.actor, workspace, out.Policy)
	out.CanPay = out.Reason == ""
	if c.actor.Can(domain.ScopeLedgerRead) {
		assets, err := c.Ledger.ListAssets(ctx, c.actor)
		if err != nil {
			return nil, err
		}
		out.Assets = assets
	}
	return out, nil
}

// cannotPay says why no payment by a can succeed now, or returns "". Policy reasons come in the
// order in which the policy itself is evaluated. Limits and balances depend on the payment.
func cannotPay(a domain.Actor, w domain.Workspace, p *domain.EffectivePolicy) string {
	because := func(code domain.Code, what string) string {
		return string(code) + ": " + what + " " + advice(code)
	}
	switch {
	case p == nil:
		return "An operator cannot move money without acting for a person."
	case !a.Can(domain.ScopeTransfersWrite):
		return "Your credential lacks the scope " + domain.ScopeTransfersWrite + "."
	case w.HaltedAt != nil:
		return because(domain.CodePolicyWorkspaceHalted, "The workspace is halted.")
	case p.Frozen:
		return because(domain.CodePolicyFrozen, "Principal "+p.FrozenAt+" is frozen.")
	case p.Unrestricted:
		return ""
	case p.Document.DenyAll:
		return because(domain.CodePolicyDenied, "Your policy, or the lack of one, denies every payment.")
	case len(p.Document.Rules) == 0:
		return because(domain.CodePolicyAssetNotAllowed, "Your effective policy has no rule for any asset.")
	}
	return ""
}

type previewOut struct {
	domain.Preview
	Next string `json:"next"`
}

func preview(ctx context.Context, c *caller, in previewIn) (any, error) {
	req, err := transferIn{Reference: "preview-" + rand.Text(), Source: in.Source, Destination: in.Destination, Asset: in.Asset, Amount: in.Amount,
		Legs: in.Legs, Mode: in.Mode, Rationale: in.Rationale}.request()
	if err != nil {
		return nil, err
	}
	p, err := c.Ledger.PreviewTransfer(ctx, c.actor, req)
	if err != nil {
		return nil, err
	}
	out := previewOut{Preview: p, Next: "Nothing was paid or reserved. Call create_transfer to make the payment."}
	switch {
	case p.Error != nil:
		out.Next = "Nothing was paid. " + previewNext(p.Error.Code)
	case !p.WouldSucceed && p.Policy.Decision == domain.DecisionDenied:
		out.Next = "Nothing was paid. " + previewNext(p.Policy.Code)
	case p.Policy.Decision == domain.DecisionApprovalRequired:
		out.Next = "Nothing was paid or reserved. If you call create_transfer, the funds are reserved and a person must approve before any money moves."
	}
	return out, nil
}

func previewNext(code domain.Code) string { return tool{}.next(code) }

func (in transferIn) request() (domain.CreateTransfer, error) {
	out := domain.CreateTransfer{Reference: in.Reference, Description: in.Description, Mode: domain.TransferMode(in.Mode),
		Source: in.Source, Destination: in.Destination, Asset: in.Asset, ExecuteAt: in.ExecuteAt, ExpiresAt: in.ExpiresAt, Metadata: in.Metadata}
	if intent := (domain.Intent{Rationale: in.Rationale, TaskID: in.TaskID, TraceID: in.TraceID}); !intent.Empty() {
		out.Intent = &intent
	}
	if in.Amount != "" {
		amount, err := domain.ParseAmount(in.Amount)
		if err != nil {
			return out, domain.Invalid("amount: %v", err)
		}
		out.Amount = &amount
	}
	for i, l := range in.Legs {
		amount, err := domain.ParseAmount(l.Amount)
		if err != nil {
			return out, domain.Invalid("legs[%d].amount: %v", i, err)
		}
		out.Legs = append(out.Legs, domain.LegInput{Source: l.Source, Destination: l.Destination, Asset: l.Asset, Amount: amount})
	}
	return out, nil
}

func createTransfer(ctx context.Context, c *caller, in transferIn) (any, error) {
	if err := rationale(in.Rationale); err != nil {
		return nil, err
	}
	req, err := in.request()
	if err != nil {
		return nil, err
	}
	t, replayed, err := c.Ledger.CreateTransfer(ctx, c.actor, req)
	if err != nil {
		return nil, err
	}
	return outcome(t, replayed), nil
}

func reverseTransfer(ctx context.Context, c *caller, in reverseIn) (any, error) {
	if err := rationale(in.Rationale); err != nil {
		return nil, err
	}
	legs, err := parts(in.Legs)
	if err != nil {
		return nil, err
	}
	t, replayed, err := c.Ledger.ReverseTransfer(ctx, c.actor, in.ID, domain.ReverseTransfer{Reference: in.Reference, Description: in.Description,
		Legs: legs, Intent: &domain.Intent{Rationale: in.Rationale, TaskID: in.TaskID, TraceID: in.TraceID}})
	if err != nil {
		return nil, err
	}
	return outcome(t, replayed), nil
}

func parts(in []partIn) ([]domain.LegAmount, error) {
	var out []domain.LegAmount
	for i, p := range in {
		amount, err := domain.ParseAmount(p.Amount)
		if err != nil {
			return nil, domain.Invalid("legs[%d].amount: %v", i, err)
		}
		out = append(out, domain.LegAmount{Leg: p.Leg, Amount: amount})
	}
	return out, nil
}
