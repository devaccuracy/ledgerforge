package audit

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/proof"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const maxFindings = 1000

// findings keeps the first ones and counts the rest, so a badly damaged workspace cannot
// exhaust memory.
type findings struct {
	list   []domain.Finding
	byKind map[string]int
	total  int
}

func (f *findings) add(kind, subject, expected, actual, format string, args ...any) {
	f.total++
	f.byKind[kind]++
	if len(f.list) < maxFindings {
		f.list = append(f.list, domain.Finding{Kind: kind, Subject: subject, Expected: expected, Actual: actual, Message: fmt.Sprintf(format, args...)})
	}
}

// result returns at most maxFindings; when some were left out, the last one says so.
func (f *findings) result() []domain.Finding {
	if f.total <= maxFindings {
		return f.list
	}
	var kinds []string
	for _, k := range slices.Sorted(maps.Keys(f.byKind)) {
		kinds = append(kinds, fmt.Sprintf("%s: %d", k, f.byKind[k]))
	}
	return append(f.list[:maxFindings-1], domain.Finding{
		Kind: "findings_truncated", Subject: "report", Expected: strconv.Itoa(maxFindings - 1), Actual: strconv.Itoa(f.total),
		Message: fmt.Sprintf("the list was cut: %d of %d findings are shown (%s)", maxFindings-1, f.total, strings.Join(kinds, ", ")),
	})
}

// Verify checks the workspace in one read-only snapshot and repairs nothing.
func (s *Service) Verify(ctx context.Context, a domain.Actor, anchor []domain.Checkpoint) (domain.AuditReport, error) {
	var report domain.AuditReport
	if err := a.Require(domain.ScopeAuditRead); err != nil {
		return report, err
	}
	err := s.db.ReadWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		v := verifier{ctx: ctx, tx: tx, svc: s, ws: a.WorkspaceID, out: findings{list: []domain.Finding{}, byKind: map[string]int{}}}
		report = domain.AuditReport{Anchored: len(anchor) > 0, CheckedAt: store.Now()}
		// Every check reads whole tables. On tables without statistics, such as after an import,
		// the planner may still pick nested loops, which take hours instead of seconds.
		if _, err := tx.Exec(ctx, `SELECT set_config('enable_nestloop', 'off', true), set_config('work_mem', '64MB', true)`); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM lf.accounts WHERE workspace_id = $1), (SELECT count(*) FROM lf.entries WHERE workspace_id = $1),
			(SELECT count(*) FROM lf.transfers WHERE workspace_id = $1), (SELECT count(*) FROM lf.events WHERE workspace_id = $1),
			(SELECT count(*) FROM lf.checkpoints WHERE workspace_id = $1),
			(SELECT count(*) FROM lf.events WHERE workspace_id = $1 AND seq IS NULL)`, a.WorkspaceID).
			Scan(&report.Accounts, &report.Entries, &report.Transfers, &report.Events, &report.Checkpoints, &report.Pending)
		if err != nil {
			return err
		}
		for _, step := range []func() error{v.money, v.transfers, v.chain, func() error { return v.anchor(anchor) }} {
			if err := step(); err != nil {
				return err
			}
		}
		report.Findings, report.OK = v.out.result(), v.out.total == 0
		return nil
	})
	if err != nil {
		return domain.AuditReport{}, wrap(err)
	}
	return report, nil
}

type verifier struct {
	ctx context.Context
	tx  pgx.Tx
	svc *Service
	ws  string
	out findings
}

// Each check selects only what is wrong: subject, expected, actual, message.
// $1 is the workspace.
var moneyChecks = []struct{ kind, sql string }{
	{"account_counter", `
		SELECT a.id, x.replayed::text, x.stored::text, x.counter || ' differs from the sum of the account''s entries'
		FROM lf.accounts a
		LEFT JOIN (SELECT account_id,
				sum(amount) FILTER (WHERE bucket = 'posted' AND side = 'debit') AS pd,
				sum(amount) FILTER (WHERE bucket = 'posted' AND side = 'credit') AS pc,
				sum(amount) FILTER (WHERE bucket = 'held' AND side = 'debit') AS hd,
				sum(amount) FILTER (WHERE bucket = 'held' AND side = 'credit') AS hc
			FROM lf.entries WHERE workspace_id = $1 GROUP BY account_id) e ON e.account_id = a.id
		CROSS JOIN LATERAL (VALUES
			('posted_debits', a.posted_debits, coalesce(e.pd, 0)), ('posted_credits', a.posted_credits, coalesce(e.pc, 0)),
			('held_debits', a.held_debits, coalesce(e.hd, 0)), ('held_credits', a.held_credits, coalesce(e.hc, 0))
		) AS x(counter, stored, replayed)
		WHERE a.workspace_id = $1 AND x.stored <> x.replayed ORDER BY a.id`},
	{"account_closed", `
		SELECT id, '0', (posted_credits - posted_debits)::text, 'a closed account must have a zero balance and nothing held'
		FROM lf.accounts WHERE workspace_id = $1 AND status = 'closed'
		  AND (posted_credits <> posted_debits OR held_debits <> 0 OR held_credits <> 0) ORDER BY id`},
	{"asset_unbalanced", `
		SELECT coalesce(a.asset, '(account missing)'), sum(e.amount) FILTER (WHERE side = 'debit')::text, sum(e.amount) FILTER (WHERE side = 'credit')::text,
			'total ' || e.bucket || ' debits (expected) and credits (actual) of the asset differ'
		FROM (SELECT account_id, bucket, side, sum(amount) AS amount FROM lf.entries WHERE workspace_id = $1 GROUP BY 1, 2, 3) e
		LEFT JOIN lf.accounts a ON a.id = e.account_id
		GROUP BY a.asset, e.bucket
		HAVING coalesce(sum(e.amount) FILTER (WHERE side = 'debit'), 0) <> coalesce(sum(e.amount) FILTER (WHERE side = 'credit'), 0)
			OR a.asset IS NULL ORDER BY 1`},
	{"transfer_entries", `
		WITH ent AS (SELECT transfer_id, leg_no,
				sum(amount) FILTER (WHERE bucket = 'posted' AND side = 'debit') AS pd,
				sum(amount) FILTER (WHERE bucket = 'posted' AND side = 'credit') AS pc,
				sum(amount) FILTER (WHERE bucket = 'held' AND side = 'debit') AS hd,
				sum(amount) FILTER (WHERE bucket = 'held' AND side = 'credit') AS hc,
				bool_or(bucket = 'held') AS was_held
			FROM lf.entries WHERE workspace_id = $1 GROUP BY 1, 2)
		SELECT t.id, x.want::text, x.got::text, 'leg ' || l.leg_no || ' of a ' || t.status || ' transfer: ' || x.what
		FROM lf.transfer_legs l
		JOIN lf.transfers t ON t.id = l.transfer_id
		LEFT JOIN ent e ON e.transfer_id = l.transfer_id AND e.leg_no = l.leg_no
		CROSS JOIN LATERAL (SELECT CASE WHEN t.status IN ('held','awaiting_approval') THEN l.amount - l.captured - l.released ELSE 0 END AS reserved) o
		CROSS JOIN LATERAL (VALUES
			('posted debit entries differ from the captured amount', l.captured, coalesce(e.pd, 0)),
			('posted credit entries differ from the captured amount', l.captured, coalesce(e.pc, 0)),
			('held debit entries differ from what is still reserved', o.reserved, coalesce(e.hd, 0)),
			('held credit entries differ from what is still reserved', o.reserved, coalesce(e.hc, 0)),
			('funds were captured in a status where none can be', CASE WHEN t.status IN ('held','posted') THEN l.captured ELSE 0 END, l.captured),
			('captured plus released must equal the amount once settled',
				CASE WHEN t.status = 'posted' OR (e.was_held AND t.status IN ('released','rejected','expired')) THEN l.amount ELSE l.captured + l.released END,
				l.captured + l.released)
		) AS x(what, want, got)
		WHERE l.workspace_id = $1 AND x.want <> x.got ORDER BY t.id, l.leg_no`},
	{"transfer_status", `
		SELECT t.id, 'some funds captured', '0', 'a posted transfer moved no funds'
		FROM lf.transfers t WHERE t.workspace_id = $1 AND t.status = 'posted'
		  AND EXISTS (SELECT 1 FROM lf.transfer_legs l WHERE l.transfer_id = t.id)
		  AND NOT EXISTS (SELECT 1 FROM lf.transfer_legs l WHERE l.transfer_id = t.id AND l.captured > 0) ORDER BY t.id`},
	{"transfer_legs", `
		SELECT t.id, 'at least one leg', '0', 'the transfer has no legs'
		FROM lf.transfers t WHERE t.workspace_id = $1 AND NOT EXISTS (SELECT 1 FROM lf.transfer_legs l WHERE l.transfer_id = t.id)
		UNION ALL
		SELECT l.transfer_id, 'a transfer', 'none', 'leg ' || l.leg_no || ' belongs to a transfer that does not exist'
		FROM lf.transfer_legs l WHERE l.workspace_id = $1 AND NOT EXISTS (SELECT 1 FROM lf.transfers t WHERE t.id = l.transfer_id)
		UNION ALL
		SELECT l.transfer_id, l.asset, coalesce(s.asset, 'no account') || ' to ' || coalesce(d.asset, 'no account'),
			'leg ' || l.leg_no || ' moves an asset that its accounts do not hold'
		FROM lf.transfer_legs l LEFT JOIN lf.accounts s ON s.id = l.source_account_id LEFT JOIN lf.accounts d ON d.id = l.destination_account_id
		WHERE l.workspace_id = $1 AND (s.asset IS DISTINCT FROM l.asset OR d.asset IS DISTINCT FROM l.asset)`},
	{"entry", `
		SELECT e.id::text, coalesce(CASE e.side WHEN 'debit' THEN l.source_account_id ELSE l.destination_account_id END, 'a transfer leg'), e.account_id,
			CASE WHEN l.transfer_id IS NULL THEN 'the entry belongs to no leg; transfer ' ELSE 'the ' || e.side || ' entry is on the wrong account; transfer ' END || e.transfer_id
		FROM lf.entries e LEFT JOIN lf.transfer_legs l ON l.transfer_id = e.transfer_id AND l.leg_no = e.leg_no
		WHERE e.workspace_id = $1 AND (l.transfer_id IS NULL
			OR e.account_id <> CASE e.side WHEN 'debit' THEN l.source_account_id ELSE l.destination_account_id END) ORDER BY e.id`},
	// Reversal legs need not keep the original leg numbers, so they are matched by direction.
	// A reversal that is still open may already count as reversed.
	{"transfer_reversed", `
		WITH rev AS (SELECT t.reverses_id AS id, l.destination_account_id AS src, l.source_account_id AS dst, l.asset,
				sum(l.captured) AS done, coalesce(sum(l.amount - l.captured) FILTER (WHERE t.status IN ('scheduled','awaiting_approval','held')), 0) AS open
			FROM lf.transfers t JOIN lf.transfer_legs l ON l.transfer_id = t.id
			WHERE t.workspace_id = $1 AND t.kind = 'reversal' GROUP BY 1, 2, 3, 4),
		orig AS (SELECT transfer_id AS id, source_account_id AS src, destination_account_id AS dst, asset, sum(reversed) AS reversed, sum(captured) AS captured
			FROM lf.transfer_legs WHERE workspace_id = $1 GROUP BY 1, 2, 3, 4)
		SELECT id, coalesce(rev.done, 0)::text, coalesce(orig.reversed, 0)::text, 'the reversed amount from ' || src || ' to ' || dst || ' differs from its reversal transfers'
		FROM orig FULL JOIN rev USING (id, src, dst, asset)
		WHERE coalesce(orig.reversed, 0) < coalesce(rev.done, 0) OR coalesce(orig.reversed, 0) > coalesce(rev.done, 0) + coalesce(rev.open, 0)
			OR coalesce(orig.reversed, 0) > coalesce(orig.captured, 0) ORDER BY id`},
	{"approval", `
		SELECT ap.id, x.want, x.got, x.what || '; transfer ' || ap.transfer_id
		FROM lf.approvals ap
		LEFT JOIN lf.transfers t ON t.id = ap.transfer_id
		LEFT JOIN lf.admissions ad ON ad.id = ap.admission_id
		LEFT JOIN lf.principals rq ON rq.id = ap.requested_by
		LEFT JOIN lf.principals de ON de.id = ap.decided_by
		CROSS JOIN LATERAL (VALUES
			('the approval is ' || ap.status || ' but its transfer is not in a matching status',
				CASE ap.status WHEN 'pending' THEN 'awaiting_approval' WHEN 'approved' THEN 'posted, held, released or expired'
					WHEN 'canceled' THEN 'no longer waiting' ELSE ap.status END, coalesce(t.status, 'missing'),
				CASE ap.status WHEN 'pending' THEN t.status = 'awaiting_approval' WHEN 'approved' THEN t.status IN ('posted','held','released','expired')
					WHEN 'canceled' THEN t.status NOT IN ('awaiting_approval','rejected') ELSE t.status = ap.status END),
			('the approval was not requested by the initiator of the transfer', t.initiated_by, ap.requested_by, t.initiated_by = ap.requested_by),
			('the approval does not match the admission of the transfer', t.admission_id, ap.admission_id,
				t.admission_id = ap.admission_id AND ad.transfer_id = ap.transfer_id AND ad.decision = 'approval_required'),
			('the approval has the wrong decision record', CASE WHEN ap.status IN ('approved','rejected') THEN 'a decider and a time' ELSE 'no decider' END,
				coalesce(ap.decided_by, 'no decider') || CASE WHEN ap.decided_at IS NULL THEN ' without a time' ELSE '' END,
				CASE ap.status WHEN 'pending' THEN ap.decided_by IS NULL WHEN 'approved' THEN ap.decided_by IS NOT NULL AND ap.decided_at IS NOT NULL
					WHEN 'rejected' THEN ap.decided_by IS NOT NULL AND ap.decided_at IS NOT NULL ELSE true END),
			('the approval was decided inside the requester''s own delegation tree', 'another tree than ' || rq.root_id, de.id, de.root_id IS DISTINCT FROM rq.root_id)
		) AS x(what, want, got, ok)
		WHERE ap.workspace_id = $1 AND x.ok IS NOT TRUE ORDER BY ap.id`},
	{"approval_event", `
		SELECT ap.id, x.type || CASE WHEN x.decided THEN ' by ' || coalesce(ap.decided_by, '?') ELSE '' END, 'no such event',
			'no event records the approval''s status ' || ap.status
		FROM lf.approvals ap
		CROSS JOIN LATERAL (SELECT 'approval.' || CASE ap.status WHEN 'pending' THEN 'requested' ELSE ap.status END AS type, ap.status IN ('approved','rejected') AS decided) x
		WHERE ap.workspace_id = $1 AND ap.status <> 'canceled' AND NOT EXISTS (
			SELECT 1 FROM lf.events e WHERE e.workspace_id = $1 AND e.subject_type = 'approval' AND e.subject_id = ap.id
			  AND e.type = x.type AND (NOT x.decided OR e.actor_id = ap.decided_by))
		UNION ALL
		SELECT e.subject_id, 'an approval', 'none', 'event ' || e.id || ' describes an approval that does not exist'
		FROM lf.events e WHERE e.workspace_id = $1 AND e.subject_type = 'approval'
		  AND NOT EXISTS (SELECT 1 FROM lf.approvals ap WHERE ap.id = e.subject_id)`},
	{"transfer_approval", `
		SELECT t.id, 'an approval', 'none', 'the transfer is ' || t.status || ' but has no approval'
		FROM lf.transfers t LEFT JOIN lf.admissions ad ON ad.id = t.admission_id
		WHERE t.workspace_id = $1 AND (t.status IN ('awaiting_approval','rejected') OR ad.decision = 'approval_required')
		  AND NOT EXISTS (SELECT 1 FROM lf.approvals ap WHERE ap.transfer_id = t.id) ORDER BY t.id`},
	{"admission", `
		SELECT t.id, x.want, x.got, x.what
		FROM lf.transfers t
		LEFT JOIN lf.admissions ad ON ad.id = t.admission_id
		LEFT JOIN lf.principals p ON p.id = t.initiated_by
		CROSS JOIN LATERAL (VALUES
			('the admission of the transfer is missing', coalesce(t.admission_id, 'an admission'), 'none',
				CASE WHEN t.admission_id IS NULL THEN p.kind <> 'agent' OR t.status NOT IN ('posted','held','awaiting_approval') ELSE ad.id IS NOT NULL END),
			('the admission is for another transfer', t.id, ad.transfer_id, ad.id IS NULL OR ad.transfer_id = t.id),
			('the admission is for another principal', t.initiated_by, ad.principal_id, ad.id IS NULL OR ad.principal_id = t.initiated_by),
			('the admission is for another reference', t.reference, ad.reference, ad.id IS NULL OR ad.reference = t.reference),
			('the transfer exists although it was refused', 'allowed or approval_required', ad.decision, ad.id IS NULL OR ad.decision <> 'denied')
		) AS x(what, want, got, ok)
		WHERE t.workspace_id = $1 AND x.ok IS NOT TRUE
		UNION ALL
		SELECT ad.id, coalesce(ad.transfer_id, 'a transfer'), 'none', 'the admission allowed a transfer that does not exist'
		FROM lf.admissions ad WHERE ad.workspace_id = $1 AND ad.decision <> 'denied'
		  AND NOT EXISTS (SELECT 1 FROM lf.transfers t WHERE t.id = ad.transfer_id)`},
	{"transfer_missing", `
		SELECT e.subject_id, 'a transfer', 'none', 'event ' || e.id || ' (' || e.type || ') describes a transfer that does not exist'
		FROM lf.events e WHERE e.workspace_id = $1 AND e.subject_type = 'transfer'
		  AND NOT EXISTS (SELECT 1 FROM lf.transfers t WHERE t.id = e.subject_id) ORDER BY e.id`},
}

// money replays entries against counters and compares transfers, legs, approvals and admissions.
func (v *verifier) money() error {
	for _, check := range moneyChecks {
		rows, err := v.tx.Query(v.ctx, check.sql, v.ws)
		if err != nil {
			return fmt.Errorf("check %s: %w", check.kind, err)
		}
		var subject, want, got, message *string
		_, err = pgx.ForEachRow(rows, []any{&subject, &want, &got, &message}, func() error {
			v.out.add(check.kind, text(subject), text(want), text(got), "%s", text(message))
			return nil
		})
		if err != nil {
			return fmt.Errorf("check %s: %w", check.kind, err)
		}
	}
	return nil
}

func text(s *string) string {
	if s == nil {
		return "none"
	}
	return *s
}

type legFacts struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Asset       string `json:"asset"`
	Amount      string `json:"amount"`
	Captured    string `json:"captured"`
	Released    string `json:"released"`
}

// transferFacts are the parts of a transfer that its events must agree with.
type transferFacts struct {
	ID          string         `json:"id"`
	Status      string         `json:"status"`
	Reference   string         `json:"reference"`
	Kind        string         `json:"kind"`
	Mode        string         `json:"mode"`
	ReversesID  string         `json:"reverses_id"`
	InitiatedBy string         `json:"initiated_by"`
	IntentHash  string         `json:"intent_hash"`
	Intent      *domain.Intent `json:"intent"`
	Legs        []legFacts     `json:"legs"`
}

// Statuses only move forward, so the furthest event decides the status. This does not depend
// on the order of event IDs, which come from the clocks of different processes.
var progress = map[string]int{
	store.EventTransferScheduled: 1, store.EventTransferAwaiting: 2, store.EventTransferHeld: 3, store.EventTransferCaptured: 3,
	store.EventTransferPosted: 4, store.EventTransferReleased: 4, store.EventTransferRejected: 4,
	store.EventTransferExpired: 4, store.EventTransferFailed: 4,
}

// transfers compares every transfer with its journaled events. The replay above cannot see a
// change made consistently to a transfer, its entries and its accounts; the events can.
func (v *verifier) transfers() error {
	rows, err := v.tx.Query(v.ctx, `SELECT t.id, t.status, t.reference, t.kind, t.mode, coalesce(t.reverses_id, ''), t.initiated_by,
			coalesce(t.intent_hash, ''), coalesce(t.intent::text, 'null'), coalesce(l.legs, '[]'), coalesce(e.id, ''), coalesce(e.type, ''), coalesce(e.payload::text, '')
		FROM lf.transfers t
		LEFT JOIN (SELECT transfer_id, json_agg(json_build_object('source', source_account_id, 'destination', destination_account_id, 'asset', asset,
				'amount', amount::text, 'captured', captured::text, 'released', released::text) ORDER BY leg_no)::text AS legs
			FROM lf.transfer_legs WHERE workspace_id = $1 GROUP BY transfer_id) l ON l.transfer_id = t.id
		LEFT JOIN lf.events e ON e.workspace_id = $1 AND e.subject_type = 'transfer' AND e.subject_id = t.id
		WHERE t.workspace_id = $1 ORDER BY t.id`, v.ws)
	if err != nil {
		return err
	}
	defer rows.Close()

	var cur transferFacts
	furthest := "" // event type that decides the status
	finish := func() {
		want := strings.TrimPrefix(furthest, "transfer.")
		if furthest == store.EventTransferCaptured {
			want = string(domain.StatusHeld)
		}
		switch {
		case cur.ID == "":
		case furthest == "":
			v.out.add("transfer_event_missing", cur.ID, "an event for status "+cur.Status, "none", "no event records this transfer")
		case want != cur.Status:
			v.out.add("transfer_status", cur.ID, want, cur.Status, "the transfer's status differs from its events")
		}
	}
	for rows.Next() {
		var t transferFacts
		var intent, legs, eventID, eventType, payload string
		if err := rows.Scan(&t.ID, &t.Status, &t.Reference, &t.Kind, &t.Mode, &t.ReversesID, &t.InitiatedBy, &t.IntentHash,
			&intent, &legs, &eventID, &eventType, &payload); err != nil {
			return err
		}
		if t.ID != cur.ID {
			finish()
			if err := json.Unmarshal([]byte(legs), &t.Legs); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(intent), &t.Intent); err != nil {
				v.out.add("transfer_event", t.ID, "a readable intent", intent, "the stored intent cannot be read")
			}
			cur, furthest = t, ""
		}
		if eventID == "" {
			continue
		}
		rank := progress[eventType]
		if rank == 4 && progress[furthest] == 4 {
			v.out.add("transfer_event", cur.ID, furthest, eventType, "event %s records a second final status", eventID)
		} else if rank > progress[furthest] {
			furthest = eventType
		}
		v.compareEvent(cur, eventID, payload, rank == 4)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	finish()
	return nil
}

func (v *verifier) compareEvent(t transferFacts, eventID, payload string, final bool) {
	var ev transferFacts
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		v.out.add("transfer_event", t.ID, "a transfer", "unreadable", "the payload of event %s cannot be read as a transfer", eventID)
		return
	}
	differ := func(field, want, got string) {
		if want != got {
			v.out.add("transfer_event", t.ID, want, got, "%s differs from what event %s recorded", field, eventID)
		}
	}
	differ("id", ev.ID, t.ID)
	differ("reference", ev.Reference, t.Reference)
	differ("kind", ev.Kind, t.Kind)
	differ("mode", ev.Mode, t.Mode)
	differ("reverses_id", ev.ReversesID, t.ReversesID)
	differ("initiated_by", ev.InitiatedBy, t.InitiatedBy)
	differ("intent_hash", ev.IntentHash, t.IntentHash)
	differ("intent", intentText(ev.Intent), intentText(t.Intent))
	differ("number of legs", strconv.Itoa(len(ev.Legs)), strconv.Itoa(len(t.Legs)))
	if len(ev.Legs) != len(t.Legs) {
		return
	}
	for i, want := range ev.Legs {
		got, leg := t.Legs[i], fmt.Sprintf("leg %d ", i)
		differ(leg+"source", want.Source, got.Source)
		differ(leg+"destination", want.Destination, got.Destination)
		differ(leg+"asset", want.Asset, got.Asset)
		differ(leg+"amount", want.Amount, got.Amount)
		if final { // earlier events saw smaller amounts
			differ(leg+"captured", want.Captured, got.Captured)
			differ(leg+"released", want.Released, got.Released)
		}
	}
}

func intentText(i *domain.Intent) string {
	if i.Empty() {
		return ""
	}
	b, _ := json.Marshal(i)
	return string(b)
}

type sealedHash struct {
	seq  int64
	hash proof.Hash
}

// chain recomputes every event hash, Merkle root and signature. Each comparison uses the
// stored value of its neighbour, so one change is reported where it happened and does not
// cascade through the rest of the chain.
func (v *verifier) chain() error {
	// A checkpoint whose last event is gone does not show up in the join below.
	orphans := map[int64]bool{}
	rows, err := v.tx.Query(v.ctx, `SELECT to_seq FROM lf.checkpoints c WHERE workspace_id = $1
		AND NOT EXISTS (SELECT 1 FROM lf.events e WHERE e.workspace_id = $1 AND e.seq = c.to_seq) ORDER BY to_seq`, v.ws)
	if err != nil {
		return err
	}
	var to int64
	if _, err := pgx.ForEachRow(rows, []any{&to}, func() error {
		orphans[to] = true
		v.out.add("checkpoint_event_missing", checkpointName(to), "event "+strconv.FormatInt(to, 10), "none", "the last event of the checkpoint is missing")
		return nil
	}); err != nil {
		return err
	}

	rows, err = v.tx.Query(v.ctx, `SELECT e.id, e.type, e.subject_type, e.subject_id, e.actor_id, e.payload::text, e.occurred_at, e.seq, e.prev_hash, e.hash,
			c.from_seq, c.merkle_root, c.head_hash, coalesce(c.key_id, ''), c.signature, c.created_at
		FROM lf.events e LEFT JOIN lf.checkpoints c ON c.workspace_id = $1 AND c.to_seq = e.seq
		WHERE e.workspace_id = $1 AND e.seq IS NOT NULL ORDER BY e.seq`, v.ws)
	if err != nil {
		return err
	}
	defer rows.Close()

	var (
		lastSeq   int64
		lastHash  = make([]byte, 32)
		covered   int64 // to_seq of the previous checkpoint
		batch     []sealedHash
		signed    bool
		strangers = map[string]bool{}
	)
	for rows.Next() {
		var ev domain.Event
		var seq int64
		var payload, keyID string
		var prevHash, hash, root, head, sig []byte
		var from *int64
		var createdAt *time.Time
		if err := rows.Scan(&ev.ID, &ev.Type, &ev.SubjectType, &ev.SubjectID, &ev.ActorID, &payload, &ev.OccurredAt, &seq, &prevHash, &hash,
			&from, &root, &head, &keyID, &sig, &createdAt); err != nil {
			return err
		}
		if seq != lastSeq+1 {
			missing := fmt.Sprintf("seq %d", lastSeq+1)
			if seq-1 > lastSeq+1 {
				missing = fmt.Sprintf("seq %d to %d", lastSeq+1, seq-1)
			}
			v.out.add("event_missing", missing, strconv.FormatInt(lastSeq+1, 10), strconv.FormatInt(seq, 10), "events are missing from the chain before event %s", ev.ID)
		} else if !bytes.Equal(prevHash, lastHash) {
			v.out.add("event_link", ev.ID, hex.EncodeToString(lastHash), hex.EncodeToString(prevHash), "prev_hash of event %d is not the hash of the event before it", seq)
		}
		var prev, stored proof.Hash
		copy(prev[:], prevHash)
		copy(stored[:], hash)
		if computed := proof.EventHash(v.ws, seq, prev, ev, []byte(payload)); !bytes.Equal(computed[:], hash) {
			v.out.add("event_hash", ev.ID, computed.String(), hex.EncodeToString(hash), "the content of event %d (%s) does not match its sealed hash", seq, ev.Type)
		}
		lastSeq, lastHash = seq, hash
		batch = append(batch, sealedHash{seq, stored})
		if from == nil {
			continue
		}

		cp := domain.Checkpoint{WorkspaceID: v.ws, FromSeq: *from, ToSeq: seq, KeyID: keyID, CreatedAt: *createdAt}
		fillCheckpoint(&cp, root, head, sig)
		name := checkpointName(seq)
		if *from != covered+1 && !orphans[*from-1] {
			v.out.add("checkpoint_gap", name, strconv.FormatInt(covered+1, 10), strconv.FormatInt(*from, 10), "the checkpoint does not start where the previous one ended")
		}
		var leaves []proof.Hash
		for _, h := range batch {
			if h.seq >= *from {
				leaves = append(leaves, h.hash)
			}
		}
		if computed := proof.MerkleRoot(leaves).String(); computed != cp.MerkleRoot {
			v.out.add("checkpoint_root", name, computed, cp.MerkleRoot, "merkle_root does not match the %d events from %d to %d", len(leaves), *from, seq)
		}
		if h := hex.EncodeToString(hash); h != cp.HeadHash {
			v.out.add("checkpoint_head", name, h, cp.HeadHash, "head_hash is not the hash of event %d", seq)
		}
		switch err := proof.VerifyCheckpoint(cp, v.svc.trusted); {
		case err == nil:
			signed = true
		case errors.Is(err, proof.ErrUnsigned):
			// Checkpoints from before a key was configured are fine; a gap in signing is not.
			if signed {
				v.out.add("checkpoint_unsigned", name, "a signature", "none", "the checkpoint is not signed although earlier ones are")
			}
		case errors.Is(err, proof.ErrUntrustedKey):
			signed = true
			if !strangers[keyID] {
				strangers[keyID] = true
				v.out.add("checkpoint_key", name, "a known signing key", keyID, "this and possibly later checkpoints are signed with a key this server does not know, so they cannot be checked")
			}
		default:
			signed = true
			v.out.add("checkpoint_signature", name, "a valid signature by key "+keyID, cp.Signature, "%v", err)
		}
		covered, batch = seq, batch[:0]
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(batch) > 0 && !orphans[lastSeq] {
		v.out.add("checkpoint_missing", fmt.Sprintf("seq %d to %d", batch[0].seq, lastSeq), "a checkpoint", "none", "sealed events are not covered by a checkpoint")
	}
	var headSeq int64
	var head []byte
	err = v.tx.QueryRow(v.ctx, `SELECT seq, hash FROM lf.chain_heads WHERE workspace_id = $1`, v.ws).Scan(&headSeq, &head)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if headSeq != lastSeq || (lastSeq > 0 && !bytes.Equal(head, lastHash)) {
		v.out.add("chain_head", v.ws, fmt.Sprintf("%d %x", lastSeq, lastHash), fmt.Sprintf("%d %x", headSeq, head), "the stored chain head is not the last sealed event")
	}
	return nil
}

func checkpointName(toSeq int64) string { return "checkpoint " + strconv.FormatInt(toSeq, 10) }

// anchor compares checkpoints that were exported earlier with the stored ones. This is what
// exposes a chain that was rewritten as a whole.
func (v *verifier) anchor(anchor []domain.Checkpoint) error {
	if len(anchor) == 0 {
		return nil
	}
	seqs := make([]int64, len(anchor))
	for i, cp := range anchor {
		seqs[i] = cp.ToSeq
	}
	rows, err := v.tx.Query(v.ctx, `SELECT `+checkpointColumns+` FROM lf.checkpoints WHERE workspace_id = $1 AND to_seq = ANY ($2)`, v.ws, seqs)
	if err != nil {
		return err
	}
	stored := map[int64]domain.Checkpoint{}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Checkpoint, error) { return scanCheckpoint(r) })
	if err != nil {
		return err
	}
	for _, cp := range list {
		stored[cp.ToSeq] = cp
	}
	for _, want := range anchor {
		name := checkpointName(want.ToSeq)
		if want.WorkspaceID != v.ws {
			v.out.add("anchor_workspace", name, want.WorkspaceID, v.ws, "the anchor belongs to another workspace")
			continue
		}
		got, ok := stored[want.ToSeq]
		if !ok {
			v.out.add("anchor_missing", name, want.MerkleRoot, "none", "a checkpoint in the anchor no longer exists")
			continue
		}
		for _, f := range []struct{ field, want, got string }{
			{"from_seq", strconv.FormatInt(want.FromSeq, 10), strconv.FormatInt(got.FromSeq, 10)},
			{"merkle_root", want.MerkleRoot, got.MerkleRoot},
			{"head_hash", want.HeadHash, got.HeadHash},
			{"key_id", want.KeyID, got.KeyID},
			{"signature", want.Signature, got.Signature},
			{"created_at", want.CreatedAt.UTC().Format(time.RFC3339Nano), got.CreatedAt.Format(time.RFC3339Nano)},
		} {
			if f.want != f.got {
				v.out.add("anchor_mismatch", name, f.want, f.got, "%s differs from the anchor", f.field)
			}
		}
	}
	return nil
}
