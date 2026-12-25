package mcp

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

type explainOut struct {
	Outcome  string            `json:"outcome"`
	Next     string            `json:"next"`
	Transfer transferView      `json:"transfer"`
	Policy   *domain.Admission `json:"policy_decision,omitempty"`
	Approval *domain.Approval  `json:"approval,omitempty"`
	Events   []eventView       `json:"events,omitempty"`
	NotShown []notShown        `json:"not_shown,omitempty"`
}

// eventView leaves out the payload, which would repeat the resources shown beside it.
type eventView struct {
	Type       string    `json:"type"`
	SubjectID  string    `json:"subject_id"`
	ActorID    string    `json:"actor_id"`
	OccurredAt time.Time `json:"occurred_at"`
	Seq        *int64    `json:"seq,omitempty"`
}

type notShown struct {
	Part   string `json:"part"`
	Reason string `json:"reason"`
}

func rationale(s string) error {
	if strings.TrimSpace(s) == "" {
		return domain.Invalid("rationale is required: say why this payment is needed").With("field", "rationale")
	}
	return nil
}

// explain gathers what the caller may see. A part it may not see is named, not failed on.
func explain(ctx context.Context, c *caller, in idIn) (any, error) {
	t, err := c.Ledger.GetTransfer(ctx, c.actor, in.ID)
	if err != nil {
		return nil, err
	}
	o := outcome(t, false)
	out := explainOut{Outcome: o.Outcome, Next: o.Next, Transfer: o.Transfer}
	hide := func(part string, err error) error {
		e := domain.AsError(err)
		if e.Status >= 500 || e.Status == 0 {
			return err
		}
		out.NotShown = append(out.NotShown, notShown{Part: part, Reason: e.Message})
		return nil
	}

	if t.AdmissionID != "" {
		adm, err := c.findAdmission(ctx, t)
		if err == nil {
			out.Policy = &adm
		} else if err := hide("policy_decision", err); err != nil {
			return nil, err
		}
	}
	subjects := []string{t.ID}
	if t.ApprovalID != "" {
		subjects = append(subjects, t.ApprovalID)
		approval, err := c.Agents.GetApproval(ctx, c.actor, t.ApprovalID)
		if err == nil {
			approval.Transfer = nil // already shown
			out.Approval = &approval
		} else if err := hide("approval", err); err != nil {
			return nil, err
		}
	}
	for _, id := range subjects {
		history, err := c.Audit.ListEvents(ctx, c.actor, domain.EventFilter{ListOptions: domain.ListOptions{Limit: 100}, SubjectID: id})
		if err != nil {
			if err := hide("events", err); err != nil {
				return nil, err
			}
			break
		}
		for _, e := range history.Data {
			out.Events = append(out.Events, eventView{e.Type, e.SubjectID, e.ActorID, e.OccurredAt, e.Seq})
		}
	}
	slices.SortStableFunc(out.Events, func(a, b eventView) int { return a.OccurredAt.Compare(b.OccurredAt) })
	return out, nil
}

// findAdmission pages through the initiator's admissions, because the services have no lookup
// by ID. The search is bounded; an old admission may be out of reach.
func (c *caller) findAdmission(ctx context.Context, t domain.Transfer) (domain.Admission, error) {
	filter := domain.AdmissionFilter{ListOptions: domain.ListOptions{Limit: 200}, PrincipalID: t.InitiatedBy}
	for range 5 {
		p, err := c.Agents.ListAdmissions(ctx, c.actor, filter)
		if err != nil {
			return domain.Admission{}, err
		}
		for _, a := range p.Data {
			if a.ID == t.AdmissionID {
				return a, nil
			}
		}
		if p.NextCursor == "" {
			break
		}
		filter.Cursor = p.NextCursor
	}
	return domain.Admission{}, domain.Invalid("the policy decision %s is older than the ones searched; look it up in the HTTP API at /v2/admissions", t.AdmissionID)
}
