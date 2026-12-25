package main

import (
	"context"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// maxCounted bounds the work of one scrape. A count that reaches it means "at least".
const maxCounted = 10_000

// queueStats walks partial indexes that hold only waiting rows, one workspace or endpoint at a
// time, and stops at maxCounted, so history and backlogs do not make it slow. The ORDER BY of
// each count is there to make PostgreSQL use the index.
//
// A due transfer that failed is put off by up to 10 minutes and sits in its index at the time
// of its next attempt, so the search goes that far ahead and then compares the real due time.
const queueStats = `
WITH RECURSIVE unsealed AS (
	(SELECT workspace_id FROM lf.events WHERE seq IS NULL ORDER BY workspace_id LIMIT 1)
	UNION ALL
	SELECT (SELECT e.workspace_id FROM lf.events e WHERE e.seq IS NULL AND e.workspace_id > u.workspace_id
	        ORDER BY e.workspace_id LIMIT 1) FROM unsealed u WHERE u.workspace_id IS NOT NULL),
endpoints AS MATERIALIZED (SELECT id FROM lf.webhook_endpoints WHERE enabled)
SELECT
	(SELECT count(*) FROM (SELECT 1 FROM lf.events WHERE seq IS NULL LIMIT $1) x),
	(SELECT min(o.occurred_at) FROM unsealed u CROSS JOIN LATERAL (
		SELECT e.occurred_at FROM lf.events e WHERE e.seq IS NULL AND e.workspace_id = u.workspace_id ORDER BY e.pos LIMIT 1) o),
	(SELECT count(*) FROM lf.sealing_stops),
	(SELECT count(*) FROM (SELECT 1 FROM lf.workspaces w CROSS JOIN LATERAL (
		SELECT 1 FROM lf.transfers t WHERE t.workspace_id = w.id AND t.status = 'scheduled'
			AND COALESCE(t.next_attempt_at, t.execute_at) <= $2::timestamptz + interval '10 minutes' AND t.execute_at <= $2
		ORDER BY COALESCE(t.next_attempt_at, t.execute_at) LIMIT $1) d LIMIT $1) x),
	(SELECT count(*) FROM (SELECT 1 FROM lf.workspaces w CROSS JOIN LATERAL (
		SELECT 1 FROM lf.transfers t WHERE t.workspace_id = w.id AND t.status IN ('held', 'awaiting_approval')
			AND COALESCE(t.next_attempt_at, t.expires_at) <= $2::timestamptz + interval '10 minutes' AND t.expires_at <= $2
		ORDER BY COALESCE(t.next_attempt_at, t.expires_at) LIMIT $1) d LIMIT $1) x),
	(SELECT count(*) FROM (SELECT 1 FROM lf.workspaces w CROSS JOIN LATERAL (
		SELECT 1 FROM lf.approvals a WHERE a.workspace_id = w.id AND a.status = 'pending' AND a.expires_at <= $2 ORDER BY a.expires_at LIMIT $1) d LIMIT $1) x),
	(SELECT count(*) FROM (SELECT 1 FROM endpoints w CROSS JOIN LATERAL (
		SELECT 1 FROM lf.webhook_deliveries d WHERE d.endpoint_id = w.id AND d.status = 'pending' ORDER BY d.created_at LIMIT $1) d LIMIT $1) x),
	(SELECT min(o.created_at) FROM endpoints w CROSS JOIN LATERAL (
		SELECT d.created_at FROM lf.webhook_deliveries d WHERE d.endpoint_id = w.id AND d.status = 'pending' ORDER BY d.created_at LIMIT 1) o)`

// databaseStats are the metrics of the database and its pool. Those of the pool are returned
// even if the database does not answer.
func databaseStats(ctx context.Context, db *store.DB) ([]httpapi.Metric, error) {
	pool := db.Pool.Stat()
	const connections = "ledgerforge_db_pool_connections"
	const connectionsHelp = "Connections of this server's pool by state."
	state := func(s string, n int32) httpapi.Metric {
		return httpapi.Metric{Name: connections, Help: connectionsHelp, Labels: [][2]string{{"state", s}}, Value: float64(n)}
	}
	out := []httpapi.Metric{
		state("in_use", pool.AcquiredConns()), state("idle", pool.IdleConns()), state("opening", pool.ConstructingConns()),
		{Name: "ledgerforge_db_pool_max_connections", Help: "Largest size of this server's pool.", Value: float64(pool.MaxConns())},
		{Name: "ledgerforge_db_pool_waits_total", Help: "Times that no connection was free at once.", Counter: true, Value: float64(pool.EmptyAcquireCount())},
		{Name: "ledgerforge_db_pool_wait_seconds_total", Help: "Time spent waiting for a free connection.", Counter: true, Value: pool.EmptyAcquireWaitTime().Seconds()},
	}
	now := store.Now()
	var unsealed, stopped, scheduled, holds, approvals, deliveries int64
	var oldestEvent, oldestDelivery *time.Time
	if err := db.Pool.QueryRow(ctx, queueStats, maxCounted, now).Scan(&unsealed, &oldestEvent, &stopped,
		&scheduled, &holds, &approvals, &deliveries, &oldestDelivery); err != nil {
		return out, err
	}
	age := func(t *time.Time) float64 {
		if t == nil {
			return 0
		}
		return max(0, now.Sub(*t).Seconds())
	}
	const overdue = "ledgerforge_overdue_transfers"
	const overdueHelp = "Transfers past the time to run (scheduled), expire (held) or be decided (approval), counted up to 10000."
	return append(out,
		httpapi.Metric{Name: "ledgerforge_unsealed_events", Help: "Events waiting to be sealed, counted up to 10000.", Value: float64(unsealed)},
		httpapi.Metric{Name: "ledgerforge_oldest_unsealed_event_age_seconds", Help: "Age of the oldest event waiting to be sealed; 0 if there is none.", Value: age(oldestEvent)},
		httpapi.Metric{Name: "ledgerforge_sealing_stopped_workspaces", Help: "Workspaces that are not sealed any more because their chain changed.", Value: float64(stopped)},
		httpapi.Metric{Name: overdue, Help: overdueHelp, Labels: [][2]string{{"kind", "scheduled"}}, Value: float64(scheduled)},
		httpapi.Metric{Name: overdue, Help: overdueHelp, Labels: [][2]string{{"kind", "held"}}, Value: float64(holds)},
		httpapi.Metric{Name: overdue, Help: overdueHelp, Labels: [][2]string{{"kind", "approval"}}, Value: float64(approvals)},
		httpapi.Metric{Name: "ledgerforge_pending_webhook_deliveries", Help: "Deliveries waiting for an enabled endpoint, counted up to 10000.", Value: float64(deliveries)},
		httpapi.Metric{Name: "ledgerforge_oldest_pending_webhook_delivery_age_seconds", Help: "Age of the oldest delivery waiting for an enabled endpoint; 0 if there is none.", Value: age(oldestDelivery)},
	), nil
}
