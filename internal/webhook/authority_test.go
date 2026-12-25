package webhook

import (
	"testing"

	"github.com/devaccuracy/ledgerforge/v2/internal/audit"
	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func TestStoppedCallersCannotChangeWebhooks(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db)
	engine := policy.New(db)
	op := domain.Actor{Operator: true, WorkspaceID: f.actor.WorkspaceID}
	e := f.endpoint("https://example.com/a")
	f.event("ledger.created")
	var delivery string
	if err := db.Pool.QueryRow(ctx, `UPDATE lf.webhook_deliveries SET status = 'failed' WHERE endpoint_id = $1 RETURNING id`, e.ID).Scan(&delivery); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.FreezePrincipal(ctx, op, f.actor.ID(), ""); err != nil {
		t.Fatal(err)
	}
	_, create := f.svc.CreateEndpoint(ctx, f.actor, domain.CreateWebhook{URL: "https://example.com/b"})
	_, disable := f.svc.SetEndpointEnabled(ctx, f.actor, e.ID, false)
	_, redeliver := f.svc.Redeliver(ctx, f.actor, delivery)
	for name, err := range map[string]error{"create": create, "disable": disable, "redeliver": redeliver} {
		if !domain.IsCode(err, domain.CodeForbidden) {
			t.Errorf("%s by a frozen caller: %v", name, err)
		}
	}
}

func TestEndpointsNeedAuditReadAndEndWithTheirCreator(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db)
	engine := policy.New(db)
	ws := f.actor.WorkspaceID
	op := domain.Actor{Operator: true, WorkspaceID: ws}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	feed := domain.CreateWebhook{URL: "https://example.com/a"}
	blind := storetest.Actor(t, db, ws, domain.PrincipalAgent, nil, domain.ScopeWebhooksManage)
	if _, err := f.svc.CreateEndpoint(ctx, blind, feed); !domain.IsCode(err, domain.CodeForbidden) {
		t.Errorf("without audit:read: %v", err)
	}
	both := []string{domain.ScopeWebhooksManage, domain.ScopeAuditRead}
	parent := storetest.Actor(t, db, ws, domain.PrincipalAgent, nil, both...)
	child := storetest.Actor(t, db, ws, domain.PrincipalAgent, &parent, both...)
	ended := map[string]bool{}
	for _, a := range []domain.Actor{parent, child, f.actor, op} {
		e, err := f.svc.CreateEndpoint(ctx, a, feed)
		must(err)
		ended[e.ID] = a.ID() == parent.ID() || a.ID() == child.ID()
	}
	for id := range ended { // stopping the flow needs no audit:read, starting it again does
		if _, err := f.svc.SetEndpointEnabled(ctx, blind, id, false); err != nil {
			t.Errorf("disabling without audit:read: %v", err)
		}
		if _, err := f.svc.SetEndpointEnabled(ctx, blind, id, true); !domain.IsCode(err, domain.CodeForbidden) {
			t.Errorf("enabling without audit:read: %v", err)
		}
		_, err := f.svc.SetEndpointEnabled(ctx, f.actor, id, true)
		must(err)
		break
	}
	_, err := engine.RevokePrincipal(ctx, op, parent.ID())
	must(err)
	list, err := f.svc.ListEndpoints(ctx, f.actor)
	must(err)
	for _, e := range list {
		if e.Enabled == ended[e.ID] {
			t.Errorf("endpoint %s: enabled=%v, want %v", e.ID, e.Enabled, !ended[e.ID])
		}
	}
	var events int
	must(db.Pool.QueryRow(ctx, `SELECT count(*) FROM lf.events WHERE type = 'webhook.updated' AND payload->>'enabled' = 'false'
		AND payload->>'host' = 'example.com' AND actor_id = 'operator'`).Scan(&events))
	if events != 2 {
		t.Errorf("%d events for 2 disabled endpoints", events)
	}
	// The verifier compares the stored endpoints with their events.
	report, err := audit.New(db, nil).Verify(ctx, op, nil)
	must(err)
	for _, finding := range report.Findings {
		if finding.Kind != "" && len(finding.Subject) > 3 && finding.Subject[:3] == "whk" {
			t.Errorf("finding %+v", finding)
		}
	}
}
