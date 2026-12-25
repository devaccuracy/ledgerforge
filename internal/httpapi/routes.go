package httpapi

import (
	"net/http"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

func (s *server) routes() []route {
	op := accessOperator
	return []route{
		{method: "GET", path: "/healthz", access: accessPublic, handle: s.healthz},
		{method: "GET", path: "/readyz", access: accessPublic, timeout: readyTimeout, handle: s.readyz},
		{method: "GET", path: "/metrics", access: op, handle: s.metrics},

		{method: "GET", path: "/v2/me", handle: s.me},
		{method: "GET", path: "/v2/workspace", handle: s.getWorkspace},
		{method: "POST", path: "/v2/workspace/halt", effect: store.Writes, handle: s.haltWorkspace},
		{method: "POST", path: "/v2/workspace/resume", effect: store.Writes, handle: s.resumeWorkspace},

		{method: "GET", path: "/v2/assets", handle: s.listAssets},
		{method: "PUT", path: "/v2/assets/{code}", effect: store.Writes, handle: s.putAsset},
		{method: "POST", path: "/v2/ledgers", effect: store.Writes, handle: s.createLedger},
		{method: "GET", path: "/v2/ledgers", handle: s.listLedgers},
		{method: "GET", path: "/v2/ledgers/{id}", handle: s.getLedger},
		{method: "POST", path: "/v2/accounts", effect: store.Writes, handle: s.createAccount},
		{method: "GET", path: "/v2/accounts", handle: s.listAccounts},
		{method: "GET", path: "/v2/accounts/{id}", handle: s.getAccount},
		{method: "PATCH", path: "/v2/accounts/{id}", effect: store.Writes, handle: s.updateAccount},
		{method: "GET", path: "/v2/accounts/{id}/balances", handle: s.balances},
		{method: "GET", path: "/v2/accounts/{id}/entries", handle: s.listEntries},

		{method: "POST", path: "/v2/transfers", effect: store.WritesOnce, handle: s.createTransfer},
		{method: "GET", path: "/v2/transfers", handle: s.listTransfers},
		{method: "GET", path: "/v2/transfers/{id}", handle: s.getTransfer},
		{method: "POST", path: "/v2/transfers/preview", handle: s.previewTransfer},
		{method: "POST", path: "/v2/transfers/batch", timeout: batchTimeout, effect: store.WritesOnce, handle: s.createBatch},
		{method: "POST", path: "/v2/transfers/{id}/capture", effect: store.WritesOnce, handle: s.captureTransfer},
		{method: "POST", path: "/v2/transfers/{id}/release", effect: store.Writes, handle: s.releaseTransfer},
		{method: "POST", path: "/v2/transfers/{id}/reverse", effect: store.WritesOnce, handle: s.reverseTransfer},
		{method: "POST", path: "/v2/transfers/{id}/reverse/preview", handle: s.previewReversal},
		{method: "GET", path: "/v2/transfers/{id}/receipts", timeout: receiptTimeout, handle: s.transferReceipts},

		{method: "POST", path: "/v2/agents", effect: store.Writes, handle: s.createAgent},
		{method: "GET", path: "/v2/agents", handle: s.listAgents},
		{method: "GET", path: "/v2/agents/{id}", handle: s.getAgent},
		{method: "POST", path: "/v2/agents/{id}/freeze", effect: store.Writes, handle: s.freezeAgent},
		{method: "POST", path: "/v2/agents/{id}/unfreeze", effect: store.Writes, handle: s.unfreezeAgent},
		{method: "POST", path: "/v2/agents/{id}/revoke", effect: store.Writes, handle: s.revokeAgent},
		{method: "POST", path: "/v2/agents/{id}/keys", effect: store.Writes, handle: s.createKey},
		{method: "GET", path: "/v2/agents/{id}/keys", handle: s.listKeys},
		{method: "DELETE", path: "/v2/keys/{id}", effect: store.Writes, handle: s.revokeKey},
		{method: "GET", path: "/v2/agents/{id}/policy", handle: s.getPolicy},
		{method: "PUT", path: "/v2/agents/{id}/policy", effect: store.Writes, handle: s.putPolicy},
		{method: "DELETE", path: "/v2/agents/{id}/policy", effect: store.Writes, handle: s.deletePolicy},
		{method: "GET", path: "/v2/agents/{id}/effective-policy", handle: s.effectivePolicy},
		{method: "GET", path: "/v2/admissions", handle: s.listAdmissions},

		{method: "GET", path: "/v2/approvals", handle: s.listApprovals},
		{method: "GET", path: "/v2/approvals/{id}", handle: s.getApproval},
		{method: "POST", path: "/v2/approvals/{id}/approve", effect: store.Writes, handle: s.decide(true)},
		{method: "POST", path: "/v2/approvals/{id}/reject", effect: store.Writes, handle: s.decide(false)},

		{method: "GET", path: "/v2/events", handle: s.listEvents},
		{method: "GET", path: "/v2/audit/status", handle: s.auditStatus},
		{method: "GET", path: "/v2/audit/checkpoints", handle: s.listCheckpoints},
		{method: "POST", path: "/v2/audit/verify", timeout: verifyTimeout, handle: s.verifyAudit},

		{method: "POST", path: "/v2/webhooks", effect: store.Writes, handle: s.createWebhook},
		{method: "GET", path: "/v2/webhooks", handle: s.listWebhooks},
		{method: "PATCH", path: "/v2/webhooks/{id}", effect: store.Writes, handle: s.updateWebhook},
		{method: "GET", path: "/v2/webhooks/{id}/deliveries", handle: s.listDeliveries},
		{method: "POST", path: "/v2/webhook-deliveries/{id}/redeliver", effect: store.Writes, handle: s.redeliver},

		{method: "POST", path: "/v2/operator/workspaces", access: op, effect: store.Writes, handle: s.createWorkspace},
		{method: "GET", path: "/v2/operator/workspaces", access: op, handle: s.listWorkspaces},
		{method: "GET", path: "/v2/operator/workspaces/{id}/usage", access: op, handle: s.usage},
	}
}

// listBody is the wire form of every list. Data is never null.
type listBody[T any] struct {
	Data       []T    `json:"data"`
	NextCursor string `json:"next_cursor"`
}

func sendList[T any](c *call, status int, data []T, next string) error {
	if data == nil {
		data = []T{}
	}
	return writeJSON(c.w, status, listBody[T]{Data: data, NextCursor: next})
}

func sendPage[T any](c *call, p domain.Page[T], err error) error {
	if err != nil {
		return err
	}
	return sendList(c, http.StatusOK, p.Data, p.NextCursor)
}

func send[T any](c *call, status int, v T, err error) error {
	if err != nil {
		return err
	}
	return writeJSON(c.w, status, v)
}

// page handles list endpoints: read filters, check that nothing is left over, call, send.
func page[F, T any](c *call, read func(*query) F, list func(F) (domain.Page[T], error)) error {
	q, err := parseQuery(c.r.URL.RawQuery)
	if err != nil {
		return err
	}
	filter := read(q)
	if err := q.done(); err != nil {
		return err
	}
	p, err := list(filter)
	return sendPage(c, p, err)
}

// create handles endpoints that take a required body and return 201.
func create[In, Out any](c *call, do func(In) (Out, error)) error {
	var in In
	if err := c.body(&in); err != nil {
		return err
	}
	out, err := do(in)
	return send(c, http.StatusCreated, out, err)
}
