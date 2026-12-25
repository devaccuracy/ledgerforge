package audit

import (
	"bytes"
	"cmp"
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
			(SELECT count(*) FROM lf.events WHERE workspace_id = $1 AND seq IS NULL),
			(SELECT count(*) FROM lf.checkpoints WHERE workspace_id = $1 AND signature IS NOT NULL)`, a.WorkspaceID).
			Scan(&report.Accounts, &report.Entries, &report.Transfers, &report.Events, &report.Checkpoints, &report.Pending, &report.Signed)
		if err != nil {
			return err
		}
		for _, step := range []func() error{v.money, v.transfers, v.resources, v.denials, v.chain, func() error { return v.anchor(anchor) }} {
			if err := step(); err != nil {
				return err
			}
		}
		report.Unsigned, report.AnchoredSeq = report.Checkpoints-report.Signed, v.anchored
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
	// anchored is the newest seq covered by an anchor checkpoint that matched.
	anchored int64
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
	// A reversal's legs keep the numbers of the legs they reverse, with the accounts swapped.
	{"transfer_reversed", `
		WITH rev AS (SELECT t.reverses_id AS id, l.leg_no, sum(l.captured) AS done
			FROM lf.transfers t JOIN lf.transfer_legs l ON l.transfer_id = t.id
			WHERE t.workspace_id = $1 AND t.kind = 'reversal' GROUP BY 1, 2)
		SELECT coalesce(o.transfer_id, rev.id), coalesce(rev.done, 0)::text, coalesce(o.reversed::text, 'no such leg'), 'leg ' || coalesce(o.leg_no, rev.leg_no) || ': the reversed amount differs from what its reversal transfers moved'
		FROM (SELECT * FROM lf.transfer_legs WHERE workspace_id = $1) o FULL JOIN rev ON rev.id = o.transfer_id AND rev.leg_no = o.leg_no
		WHERE coalesce(o.reversed, 0) <> coalesce(rev.done, 0) OR (o.transfer_id IS NULL)
		UNION ALL
		SELECT t.id, o.destination_account_id || ' to ' || o.source_account_id, l.source_account_id || ' to ' || l.destination_account_id, 'leg ' || l.leg_no || ' does not go back the way the reversed leg came'
		FROM lf.transfers t JOIN lf.transfer_legs l ON l.transfer_id = t.id JOIN lf.transfer_legs o ON o.transfer_id = t.reverses_id AND o.leg_no = l.leg_no
		WHERE t.workspace_id = $1 AND t.kind = 'reversal'
		  AND (l.source_account_id, l.destination_account_id, l.asset) IS DISTINCT FROM (o.destination_account_id, o.source_account_id, o.asset)`},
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
			('the reason for the approval differs from the admission', ad.details::text, ap.trigger::text, ad.details = ap.trigger),
			('the approval has the wrong decision record', CASE WHEN ap.status IN ('approved','rejected') THEN 'a decider and a time' ELSE 'no decider' END,
				coalesce(ap.decided_by, 'no decider') || CASE WHEN ap.decided_at IS NULL THEN ' without a time' ELSE '' END,
				CASE ap.status WHEN 'pending' THEN ap.decided_by IS NULL WHEN 'approved' THEN ap.decided_by IS NOT NULL AND ap.decided_at IS NOT NULL
					WHEN 'rejected' THEN ap.decided_by IS NOT NULL AND ap.decided_at IS NOT NULL ELSE true END),
			('the approval was decided inside the requester''s own delegation tree', 'another tree than ' || rq.root_id, de.id, de.root_id IS DISTINCT FROM rq.root_id)
		) AS x(what, want, got, ok)
		WHERE ap.workspace_id = $1 AND x.ok IS NOT TRUE ORDER BY ap.id`},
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

// transferFacts is a transfer as an event recorded it, or as the tables hold it now.
type transferFacts struct {
	ID          string          `json:"id"`
	Status      string          `json:"status"`
	Reference   string          `json:"reference"`
	Kind        string          `json:"kind"`
	Mode        string          `json:"mode"`
	ReversesID  string          `json:"reverses_id"`
	Description string          `json:"description"`
	InitiatedBy string          `json:"initiated_by"`
	AdmissionID string          `json:"admission_id"`
	IntentHash  string          `json:"intent_hash"`
	Intent      *domain.Intent  `json:"intent"`
	FailureCode string          `json:"failure_code"`
	EffectiveAt time.Time       `json:"effective_at"`
	ExecuteAt   *time.Time      `json:"execute_at"`
	ExpiresAt   *time.Time      `json:"expires_at"`
	SettledAt   *time.Time      `json:"settled_at"`
	Metadata    json.RawMessage `json:"metadata"`
	CreatedAt   time.Time       `json:"created_at"`
	Legs        []domain.Leg    `json:"legs"`
}

type transferEvent struct {
	id, typ    string
	occurredAt time.Time
	facts      transferFacts
}

// Statuses only move forward, so the furthest event decides the status, and between captures
// of one hold the one with the most captured. This does not depend on the order of event IDs,
// which come from the clocks of different processes.
var progress = map[string]int{
	store.EventTransferScheduled: 1, store.EventTransferAwaiting: 2, store.EventTransferHeld: 3, store.EventTransferCaptured: 3,
	store.EventTransferPosted: 4, store.EventTransferReleased: 4, store.EventTransferRejected: 4,
	store.EventTransferExpired: 4, store.EventTransferFailed: 4,
}

func (t transferFacts) captured() (sum domain.Amount) {
	for _, l := range t.Legs {
		sum = sum.Add(l.Captured)
	}
	return sum
}

// entryGroup sums the entries of one transfer that share a bucket, side and effective time.
type entryGroup struct {
	Bucket string `json:"b"`
	Side   string `json:"s"`
	At     int64  `json:"t"` // microseconds
	Total  string `json:"n"`
}

// transfers compares every transfer with its journaled events. The replay above cannot see a
// change made consistently to a transfer, its entries and its accounts; the events can.
func (v *verifier) transfers() error {
	rows, err := v.tx.Query(v.ctx, `SELECT t.id, t.status, t.reference, t.kind, t.mode, coalesce(t.reverses_id, ''), t.description, t.initiated_by,
			coalesce(t.admission_id, ''), coalesce(t.intent_hash, ''), coalesce(t.intent::text, 'null'), coalesce(t.failure_code, ''),
			t.effective_at, t.execute_at, t.expires_at, t.settled_at, t.metadata::text, t.created_at,
			coalesce(l.legs, '[]'), coalesce(n.entries, '[]'), coalesce(e.id, ''), coalesce(e.type, ''), e.occurred_at, coalesce(e.payload::text, '')
		FROM lf.transfers t
		LEFT JOIN (SELECT transfer_id, json_agg(json_build_object('source', source_account_id, 'destination', destination_account_id, 'asset', asset,
				'amount', amount::text, 'captured', captured::text, 'released', released::text) ORDER BY leg_no)::text AS legs
			FROM lf.transfer_legs WHERE workspace_id = $1 GROUP BY transfer_id) l ON l.transfer_id = t.id
		LEFT JOIN (SELECT transfer_id, json_agg(json_build_object('b', bucket, 's', side, 't', (extract(epoch FROM effective_at) * 1000000)::bigint, 'n', total::text))::text AS entries
			FROM (SELECT transfer_id, bucket, side, effective_at, sum(amount) AS total FROM lf.entries WHERE workspace_id = $1 GROUP BY 1, 2, 3, 4) g
			GROUP BY transfer_id) n ON n.transfer_id = t.id
		LEFT JOIN lf.events e ON e.workspace_id = $1 AND e.subject_type = 'transfer' AND e.subject_id = t.id
		WHERE t.workspace_id = $1 ORDER BY t.id`, v.ws)
	if err != nil {
		return err
	}
	defer rows.Close()

	var cur transferFacts
	var entries []entryGroup
	var events []transferEvent
	for rows.Next() {
		var t transferFacts
		var intent, metadata, legs, groups, payload string
		var ev transferEvent
		var occurredAt *time.Time
		if err := rows.Scan(&t.ID, &t.Status, &t.Reference, &t.Kind, &t.Mode, &t.ReversesID, &t.Description, &t.InitiatedBy,
			&t.AdmissionID, &t.IntentHash, &intent, &t.FailureCode, &t.EffectiveAt, &t.ExecuteAt, &t.ExpiresAt, &t.SettledAt, &metadata, &t.CreatedAt,
			&legs, &groups, &ev.id, &ev.typ, &occurredAt, &payload); err != nil {
			return err
		}
		if t.ID != cur.ID {
			v.compareTransfer(cur, entries, events)
			t.Metadata = json.RawMessage(metadata)
			if err := json.Unmarshal([]byte(legs), &t.Legs); err != nil {
				v.out.add("transfer_legs", t.ID, "amounts of at most 36 digits", "unreadable", "the legs cannot be read: %v", err)
			}
			if err := json.Unmarshal([]byte(intent), &t.Intent); err != nil {
				v.out.add("transfer_event", t.ID, "a readable intent", intent, "the stored intent cannot be read")
			}
			entries, events = nil, nil
			if err := json.Unmarshal([]byte(groups), &entries); err != nil {
				return err
			}
			cur = t
		}
		if ev.id == "" {
			continue
		}
		ev.occurredAt = *occurredAt
		if err := json.Unmarshal([]byte(payload), &ev.facts); err != nil {
			v.out.add("transfer_event", t.ID, "a transfer", "unreadable", "the payload of event %s cannot be read as a transfer", ev.id)
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	v.compareTransfer(cur, entries, events)
	return nil
}

func (v *verifier) compareTransfer(t transferFacts, entries []entryGroup, events []transferEvent) {
	if t.ID == "" {
		return
	}
	if len(events) == 0 {
		v.out.add("transfer_event_missing", t.ID, "an event for status "+t.Status, "none", "no event records this transfer")
		return
	}
	slices.SortStableFunc(events, func(a, b transferEvent) int {
		return cmp.Or(cmp.Compare(progress[a.typ], progress[b.typ]), a.facts.captured().Cmp(b.facts.captured()))
	})
	last := len(events) - 1
	for i, ev := range events {
		differ := func(field, want, got string) {
			if want != got {
				v.out.add("transfer_event", t.ID, want, got, "%s differs from what event %s recorded", field, ev.id)
			}
		}
		if i > 0 && progress[ev.typ] == 4 && progress[events[i-1].typ] == 4 {
			v.out.add("transfer_event", t.ID, events[i-1].typ, ev.typ, "event %s records a second final status", ev.id)
		}
		e := ev.facts
		differ("id", e.ID, t.ID)
		differ("reference", e.Reference, t.Reference)
		differ("kind", e.Kind, t.Kind)
		differ("mode", e.Mode, t.Mode)
		differ("reverses_id", e.ReversesID, t.ReversesID)
		differ("description", e.Description, t.Description)
		differ("initiated_by", e.InitiatedBy, t.InitiatedBy)
		differ("intent_hash", e.IntentHash, t.IntentHash)
		differ("intent", intentText(e.Intent), intentText(t.Intent))
		differ("effective_at", timeText(&e.EffectiveAt), timeText(&t.EffectiveAt))
		differ("execute_at", timeText(e.ExecuteAt), timeText(t.ExecuteAt))
		differ("expires_at", timeText(e.ExpiresAt), timeText(t.ExpiresAt))
		differ("created_at", timeText(&e.CreatedAt), timeText(&t.CreatedAt))
		if !sameJSON("metadata", e.Metadata, t.Metadata) {
			differ("metadata", string(e.Metadata), string(t.Metadata))
		}
		differ("number of legs", strconv.Itoa(len(e.Legs)), strconv.Itoa(len(t.Legs)))
		same := len(e.Legs) == len(t.Legs)
		for n := 0; same && n < len(t.Legs); n++ {
			want, got, leg := e.Legs[n], t.Legs[n], fmt.Sprintf("leg %d ", n)
			differ(leg+"source", want.Source, got.Source)
			differ(leg+"destination", want.Destination, got.Destination)
			differ(leg+"asset", want.Asset, got.Asset)
			differ(leg+"amount", want.Amount.String(), got.Amount.String())
			if i == last {
				differ(leg+"captured", want.Captured.String(), got.Captured.String())
				differ(leg+"released", want.Released.String(), got.Released.String())
			}
		}
		if i == last {
			differ("admission_id", e.AdmissionID, t.AdmissionID)
			differ("failure_code", e.FailureCode, t.FailureCode)
			differ("settled_at", timeText(e.SettledAt), timeText(t.SettledAt))
		}
	}
	status := strings.TrimPrefix(events[last].typ, "transfer.")
	if events[last].typ == store.EventTransferCaptured {
		status = string(domain.StatusHeld)
	}
	if status != t.Status {
		v.out.add("transfer_status", t.ID, status, t.Status, "the transfer's status differs from its events")
	}
	v.compareEntryTimes(t, entries, events)
}

// compareEntryTimes checks when each change of held and posted funds took effect, which
// decides historical balances. Funds held or posted at once take the transfer's effective_at,
// captures the occurred_at of their event, and releases and approvals either of the two.
func (v *verifier) compareEntryTimes(t transferFacts, entries []entryGroup, events []transferEvent) {
	type slot struct {
		at           int64
		bucket, side string
	}
	actual, expected := map[slot]domain.Amount{}, map[slot]domain.Amount{}
	for _, g := range entries {
		var n domain.Amount
		if err := n.Scan(g.Total); err != nil {
			v.out.add("entry_time", t.ID, "at most 36 digits", g.Total, "the entries of this transfer cannot be added up")
			return
		}
		at := slot{g.At, g.Bucket, g.Side}
		actual[at], expected[at] = n, domain.Amount{}
	}
	var posted, held domain.Amount
	before := 0
	for _, ev := range events {
		nowPosted, nowHeld := ev.facts.captured(), domain.Amount{}
		if stage := progress[ev.typ]; stage == 2 || stage == 3 {
			for _, l := range ev.facts.Legs {
				nowHeld = nowHeld.Add(l.Amount).Sub(l.Captured).Sub(l.Released)
			}
		}
		moved := map[string]domain.Amount{"posted": nowPosted.Sub(posted), "held": nowHeld.Sub(held)}
		capture := before == 3 && !moved["posted"].IsZero()
		for bucket, amount := range moved {
			if amount.IsZero() {
				continue
			}
			for _, side := range []string{"debit", "credit"} {
				at := slot{t.EffectiveAt.UnixMicro(), bucket, side}
				happened := slot{ev.occurredAt.UnixMicro(), bucket, side}
				if _, found := actual[happened]; capture || before >= 2 && found {
					at = happened
				}
				expected[at] = expected[at].Add(amount)
			}
		}
		posted, held, before = nowPosted, nowHeld, progress[ev.typ]
	}
	for _, at := range slices.SortedFunc(maps.Keys(expected), func(a, b slot) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.bucket, b.bucket), cmp.Compare(b.side, a.side))
	}) {
		if want, got := expected[at], actual[at]; want.Cmp(got) != 0 {
			when := time.UnixMicro(at.at)
			v.out.add("entry_time", t.ID, want.String(), got.String(), "%s %s entries effective at %s differ from what the transfer's events moved then", at.bucket, at.side, timeText(&when))
		}
	}
}

func timeText(t *time.Time) string {
	if t == nil {
		return "none"
	}
	return proof.FormatTime(*t)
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
		lastEvent time.Time // newest occurred_at in batch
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
		if ev.OccurredAt.After(lastEvent) {
			lastEvent = ev.OccurredAt
		}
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
			// Its creation time is unsigned too, so the hashed times of its events count as well.
			newest := cp.CreatedAt
			if lastEvent.After(newest) {
				newest = lastEvent
			}
			if signed {
				v.out.add("checkpoint_unsigned", name, "a signature", "none", "the checkpoint is not signed although earlier ones are")
			} else if len(v.svc.trusted) > 0 && !newest.Before(v.svc.unsignedBefore) {
				v.out.add("checkpoint_unsigned", name, "a signature", "none", "the checkpoint is not signed although this server has a key; "+
					"if it is from before signing was switched on, set LF_UNSIGNED_BEFORE to that time")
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
		covered, batch, lastEvent = seq, batch[:0], time.Time{}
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
		matched := true
		for _, f := range []struct{ field, want, got string }{
			{"from_seq", strconv.FormatInt(want.FromSeq, 10), strconv.FormatInt(got.FromSeq, 10)},
			{"merkle_root", want.MerkleRoot, got.MerkleRoot},
			{"head_hash", want.HeadHash, got.HeadHash},
			{"key_id", want.KeyID, got.KeyID},
			{"signature", want.Signature, got.Signature},
			{"created_at", want.CreatedAt.UTC().Format(time.RFC3339Nano), got.CreatedAt.Format(time.RFC3339Nano)},
		} {
			if f.want != f.got {
				matched = false
				v.out.add("anchor_mismatch", name, f.want, f.got, "%s differs from the anchor", f.field)
			}
		}
		if matched {
			v.anchored = max(v.anchored, want.ToSeq)
		}
	}
	return nil
}
