package httpapi

import (
	"net/http"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

func (s *server) healthz(c *call) error {
	return writeJSON(c.w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) readyz(c *call) error {
	if s.Ready != nil {
		if err := s.Ready(c.ctx); err != nil {
			s.Logger.Warn("not ready", "request_id", infoFrom(c.ctx).id, "error", err.Error())
			return domain.E(http.StatusServiceUnavailable, domain.CodeUnavailable, "the database is not reachable")
		}
	}
	return writeJSON(c.w, http.StatusOK, map[string]string{"status": "ready"})
}

// Me is the caller as LedgerForge sees it. An operator that is not acting for a person has no
// principal and no policy.
type Me struct {
	WorkspaceID     string                  `json:"workspace_id"`
	Operator        bool                    `json:"operator"`
	KeyID           string                  `json:"key_id,omitempty"`
	Principal       *domain.Principal       `json:"principal"`
	EffectivePolicy *domain.EffectivePolicy `json:"effective_policy"`
}

func (s *server) me(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	me := Me{WorkspaceID: c.actor.WorkspaceID, Operator: c.actor.Operator, KeyID: c.actor.KeyID}
	if c.actor.Principal.ID != "" {
		me.Principal = &c.actor.Principal
		policy, err := s.Agents.EffectivePolicy(c.ctx, c.actor, c.actor.Principal.ID)
		if err != nil {
			return err
		}
		me.EffectivePolicy = &policy
	}
	return writeJSON(c.w, http.StatusOK, me)
}

type reasonBody struct {
	Reason string `json:"reason"`
}

func (s *server) getWorkspace(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Agents.GetWorkspace(c.ctx, c.actor)
	return send(c, http.StatusOK, out, err)
}

func (s *server) haltWorkspace(c *call) error {
	var in reasonBody
	if err := c.optionalBody(&in); err != nil {
		return err
	}
	out, err := s.Agents.HaltWorkspace(c.ctx, c.actor, in.Reason)
	return send(c, http.StatusOK, out, err)
}

func (s *server) resumeWorkspace(c *call) error {
	if err := c.noBody(); err != nil {
		return err
	}
	out, err := s.Agents.ResumeWorkspace(c.ctx, c.actor)
	return send(c, http.StatusOK, out, err)
}

// Ledgers and accounts.

func (s *server) listAssets(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Ledger.ListAssets(c.ctx, c.actor)
	return sendPage(c, domain.Page[domain.Asset]{Data: out}, err)
}

func (s *server) putAsset(c *call) error {
	var in struct {
		Scale *int `json:"scale"`
	}
	if err := c.body(&in); err != nil {
		return err
	}
	if in.Scale == nil {
		return domain.Invalid("scale is required: the number of decimal places, for example 2 for USD").With("field", "scale")
	}
	out, err := s.Ledger.PutAsset(c.ctx, c.actor, c.r.PathValue("code"), *in.Scale)
	return send(c, http.StatusOK, out, err)
}

func (s *server) createLedger(c *call) error {
	return create(c, func(in domain.CreateLedger) (domain.Ledger, error) {
		return s.Ledger.CreateLedger(c.ctx, c.actor, in)
	})
}

func (s *server) listLedgers(c *call) error {
	return page(c, (*query).list, func(o domain.ListOptions) (domain.Page[domain.Ledger], error) {
		return s.Ledger.ListLedgers(c.ctx, c.actor, o)
	})
}

func (s *server) getLedger(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Ledger.GetLedger(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) createAccount(c *call) error {
	var in domain.CreateAccount
	if err := c.accountBody(&in); err != nil {
		return err
	}
	out, err := s.Ledger.CreateAccount(c.ctx, c.actor, in)
	return send(c, http.StatusCreated, out, err)
}

func (s *server) listAccounts(c *call) error {
	return page(c, func(q *query) domain.AccountFilter {
		return domain.AccountFilter{ListOptions: q.list(), LedgerID: q.str("ledger_id"),
			Asset: q.str("asset"), Code: q.str("code"), Search: q.str("search")}
	}, func(f domain.AccountFilter) (domain.Page[domain.Account], error) {
		return s.Ledger.ListAccounts(c.ctx, c.actor, f)
	})
}

func (s *server) getAccount(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Ledger.GetAccount(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) updateAccount(c *call) error {
	var in domain.UpdateAccount
	if err := c.accountBody(&in); err != nil {
		return err
	}
	out, err := s.Ledger.UpdateAccount(c.ctx, c.actor, c.id(), in)
	return send(c, http.StatusOK, out, err)
}

// balances returns the live counters, including holds, unless ?at= asks for a past moment.
func (s *server) balances(c *call) error {
	q, err := parseQuery(c.r.URL.RawQuery)
	if err != nil {
		return err
	}
	at := q.time("at")
	if err := q.done(); err != nil {
		return err
	}
	if at == nil {
		account, err := s.Ledger.GetAccount(c.ctx, c.actor, c.id())
		return send(c, http.StatusOK, account.Balances, err)
	}
	out, err := s.Ledger.BalancesAt(c.ctx, c.actor, c.id(), *at)
	return send(c, http.StatusOK, out, err)
}

func (s *server) listEntries(c *call) error {
	return page(c, (*query).list, func(o domain.ListOptions) (domain.Page[domain.Entry], error) {
		return s.Ledger.ListEntries(c.ctx, c.actor, c.id(), o)
	})
}

// Transfers.

// sendTransfer answers 200 for a replay, 202 while an approver must decide, and 201 otherwise.
func sendTransfer(c *call, t domain.Transfer, replayed bool, err error) error {
	status := http.StatusCreated
	switch {
	case err != nil:
		return err
	case replayed:
		c.w.Header().Set("Idempotent-Replayed", "true")
		status = http.StatusOK
	case t.Status == domain.StatusAwaitingApproval:
		status = http.StatusAccepted
	}
	return writeJSON(c.w, status, t)
}

func (s *server) createTransfer(c *call) error {
	var in domain.CreateTransfer
	if err := c.body(&in); err != nil {
		return err
	}
	t, replayed, err := s.Ledger.CreateTransfer(c.ctx, c.actor, in)
	return sendTransfer(c, t, replayed, err)
}

func (s *server) listTransfers(c *call) error {
	return page(c, func(q *query) domain.TransferFilter {
		return domain.TransferFilter{ListOptions: q.list(),
			Status: enum(q, "status", domain.StatusScheduled, domain.StatusAwaitingApproval, domain.StatusHeld, domain.StatusPosted,
				domain.StatusReleased, domain.StatusRejected, domain.StatusExpired, domain.StatusFailed),
			AccountID: q.str("account_id"), InitiatedBy: q.str("initiated_by"), Search: q.str("search"),
			Since: q.time("since"), Until: q.time("until")}
	}, func(f domain.TransferFilter) (domain.Page[domain.Transfer], error) {
		return s.Ledger.ListTransfers(c.ctx, c.actor, f)
	})
}

func (s *server) getTransfer(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Ledger.GetTransfer(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) previewTransfer(c *call) error {
	var in domain.CreateTransfer
	if err := c.body(&in); err != nil {
		return err
	}
	out, err := s.Ledger.PreviewTransfer(c.ctx, c.actor, in)
	return send(c, http.StatusOK, out, err)
}

func (s *server) createBatch(c *call) error {
	var in struct {
		Transfers []domain.CreateTransfer `json:"transfers"`
	}
	if err := c.body(&in); err != nil {
		return err
	}
	out, err := s.Ledger.CreateBatch(c.ctx, c.actor, in.Transfers)
	if err != nil {
		return err
	}
	return sendList(c, http.StatusCreated, out, "")
}

func (s *server) captureTransfer(c *call) error {
	var in domain.CaptureTransfer
	if err := c.optionalBody(&in); err != nil {
		return err
	}
	out, err := s.Ledger.CaptureTransfer(c.ctx, c.actor, c.id(), in)
	return send(c, http.StatusOK, out, err)
}

func (s *server) releaseTransfer(c *call) error {
	if err := c.noBody(); err != nil {
		return err
	}
	out, err := s.Ledger.ReleaseTransfer(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) reverseTransfer(c *call) error {
	var in domain.ReverseTransfer
	if err := c.body(&in); err != nil {
		return err
	}
	t, replayed, err := s.Ledger.ReverseTransfer(c.ctx, c.actor, c.id(), in)
	return sendTransfer(c, t, replayed, err)
}

func (s *server) previewReversal(c *call) error {
	var in domain.ReverseTransfer
	if err := c.optionalBody(&in); err != nil {
		return err
	}
	out, err := s.Ledger.PreviewReversal(c.ctx, c.actor, c.id(), in)
	return send(c, http.StatusOK, out, err)
}

func (s *server) transferReceipts(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Audit.TransferReceipts(c.ctx, c.actor, c.id())
	return sendPage(c, domain.Page[domain.Receipt]{Data: out}, err)
}

// Agents, keys and policies.

func (s *server) createAgent(c *call) error {
	return create(c, func(in domain.CreatePrincipal) (domain.Principal, error) {
		return s.Agents.CreatePrincipal(c.ctx, c.actor, in)
	})
}

func (s *server) listAgents(c *call) error {
	return page(c, func(q *query) domain.PrincipalFilter {
		return domain.PrincipalFilter{ListOptions: q.list(),
			Kind:     enum(q, "kind", domain.PrincipalAgent, domain.PrincipalService, domain.PrincipalHuman),
			ParentID: q.str("parent_id"), RootID: q.str("root_id")}
	}, func(f domain.PrincipalFilter) (domain.Page[domain.Principal], error) {
		return s.Agents.ListPrincipals(c.ctx, c.actor, f)
	})
}

func (s *server) getAgent(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Agents.GetPrincipal(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) freezeAgent(c *call) error {
	var in reasonBody
	if err := c.optionalBody(&in); err != nil {
		return err
	}
	out, err := s.Agents.FreezePrincipal(c.ctx, c.actor, c.id(), in.Reason)
	return send(c, http.StatusOK, out, err)
}

func (s *server) unfreezeAgent(c *call) error {
	if err := c.noBody(); err != nil {
		return err
	}
	out, err := s.Agents.UnfreezePrincipal(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) revokeAgent(c *call) error {
	if err := c.noBody(); err != nil {
		return err
	}
	out, err := s.Agents.RevokePrincipal(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) createKey(c *call) error {
	var in domain.CreateKey
	if err := c.optionalBody(&in); err != nil {
		return err
	}
	out, err := s.Agents.CreateKey(c.ctx, c.actor, c.id(), in)
	return send(c, http.StatusCreated, out, err)
}

func (s *server) listKeys(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Agents.ListKeys(c.ctx, c.actor, c.id())
	return sendPage(c, domain.Page[domain.APIKey]{Data: out}, err)
}

func (s *server) revokeKey(c *call) error {
	if err := c.noBody(); err != nil {
		return err
	}
	out, err := s.Agents.RevokeKey(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) getPolicy(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Agents.GetPolicy(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) putPolicy(c *call) error {
	var in domain.PutPolicy
	if err := c.body(&in); err != nil {
		return err
	}
	out, err := s.Agents.PutPolicy(c.ctx, c.actor, c.id(), in.PolicyDocument, in.ExpectedVersion)
	return send(c, http.StatusOK, out, err)
}

func (s *server) deletePolicy(c *call) error {
	q, err := parseQuery(c.r.URL.RawQuery)
	if err != nil {
		return err
	}
	expected := q.version("expected_version")
	if err := q.done(); err != nil {
		return err
	}
	if err := c.readOptional(&struct{}{}); err != nil {
		return err
	}
	if err := s.Agents.DeletePolicy(c.ctx, c.actor, c.id(), expected); err != nil {
		return err
	}
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *server) effectivePolicy(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Agents.EffectivePolicy(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) listAdmissions(c *call) error {
	return page(c, func(q *query) domain.AdmissionFilter {
		return domain.AdmissionFilter{ListOptions: q.list(), PrincipalID: q.str("principal_id"),
			Decision: enum(q, "decision", domain.DecisionAllowed, domain.DecisionApprovalRequired, domain.DecisionDenied)}
	}, func(f domain.AdmissionFilter) (domain.Page[domain.Admission], error) {
		return s.Agents.ListAdmissions(c.ctx, c.actor, f)
	})
}

// Approvals.

func (s *server) listApprovals(c *call) error {
	return page(c, func(q *query) domain.ApprovalFilter {
		return domain.ApprovalFilter{ListOptions: q.list(), RequestedBy: q.str("requested_by"),
			Status: enum(q, "status", domain.ApprovalPending, domain.ApprovalApproved, domain.ApprovalRejected,
				domain.ApprovalExpired, domain.ApprovalCanceled)}
	}, func(f domain.ApprovalFilter) (domain.Page[domain.Approval], error) {
		return s.Agents.ListApprovals(c.ctx, c.actor, f)
	})
}

func (s *server) getApproval(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Agents.GetApproval(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

func (s *server) decide(approve bool) func(*call) error {
	return func(c *call) error {
		var in reasonBody
		if err := c.optionalBody(&in); err != nil {
			return err
		}
		out, err := s.Agents.DecideApproval(c.ctx, c.actor, c.id(), domain.DecideApproval{Approve: approve, Reason: in.Reason})
		return send(c, http.StatusOK, out, err)
	}
}

// Audit.

func (s *server) listEvents(c *call) error {
	return page(c, func(q *query) domain.EventFilter {
		return domain.EventFilter{ListOptions: q.list(), Type: q.str("type"), SubjectID: q.str("subject_id"), ActorID: q.str("actor_id")}
	}, func(f domain.EventFilter) (domain.Page[domain.Event], error) {
		return s.Audit.ListEvents(c.ctx, c.actor, f)
	})
}

func (s *server) auditStatus(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Audit.Status(c.ctx, c.actor)
	return send(c, http.StatusOK, out, err)
}

func (s *server) listCheckpoints(c *call) error {
	return page(c, (*query).list, func(o domain.ListOptions) (domain.Page[domain.Checkpoint], error) {
		return s.Audit.ListCheckpoints(c.ctx, c.actor, o)
	})
}

func (s *server) verifyAudit(c *call) error {
	var in struct {
		Anchor []domain.Checkpoint `json:"anchor"`
	}
	if err := c.optionalBody(&in); err != nil {
		return err
	}
	out, err := s.Audit.Verify(c.ctx, c.actor, in.Anchor)
	if out.Findings == nil {
		out.Findings = []domain.Finding{}
	}
	return send(c, http.StatusOK, out, err)
}

// Webhooks.

func (s *server) createWebhook(c *call) error {
	return create(c, func(in domain.CreateWebhook) (domain.WebhookEndpoint, error) {
		return s.Webhooks.CreateEndpoint(c.ctx, c.actor, in)
	})
}

func (s *server) listWebhooks(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	out, err := s.Webhooks.ListEndpoints(c.ctx, c.actor)
	return sendPage(c, domain.Page[domain.WebhookEndpoint]{Data: out}, err)
}

func (s *server) updateWebhook(c *call) error {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.body(&in); err != nil {
		return err
	}
	if in.Enabled == nil {
		return domain.Invalid("enabled is required").With("field", "enabled")
	}
	out, err := s.Webhooks.SetEndpointEnabled(c.ctx, c.actor, c.id(), *in.Enabled)
	return send(c, http.StatusOK, out, err)
}

func (s *server) listDeliveries(c *call) error {
	return page(c, (*query).list, func(o domain.ListOptions) (domain.Page[domain.WebhookDelivery], error) {
		return s.Webhooks.ListDeliveries(c.ctx, c.actor, c.id(), o)
	})
}

func (s *server) redeliver(c *call) error {
	if err := c.noBody(); err != nil {
		return err
	}
	out, err := s.Webhooks.Redeliver(c.ctx, c.actor, c.id())
	return send(c, http.StatusOK, out, err)
}

// Operator.

func (s *server) createWorkspace(c *call) error {
	type input struct {
		Name     string          `json:"name"`
		Metadata domain.Metadata `json:"metadata"`
	}
	return create(c, func(in input) (domain.Workspace, error) {
		return s.Agents.CreateWorkspace(c.ctx, c.actor, in.Name, in.Metadata)
	})
}

func (s *server) listWorkspaces(c *call) error {
	return page(c, (*query).list, func(o domain.ListOptions) (domain.Page[domain.Workspace], error) {
		return s.Agents.ListWorkspaces(c.ctx, c.actor, o)
	})
}

func (s *server) usage(c *call) error {
	q, err := parseQuery(c.r.URL.RawQuery)
	if err != nil {
		return err
	}
	from, to := q.requiredTime("from"), q.requiredTime("to")
	if err := q.done(); err != nil {
		return err
	}
	if !from.Before(to) {
		return domain.Invalid("from must be before to")
	}
	out, err := s.Agents.Usage(c.ctx, c.actor, c.id(), from, to)
	return send(c, http.StatusOK, out, err)
}
