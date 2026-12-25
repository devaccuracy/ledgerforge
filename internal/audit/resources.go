package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// resources are the tables whose current rows must equal their latest event. The keys of state
// are those of the event payload. Balances, versions of accounts and last_used_at change
// without an event and are left out.
//
// The latest event is the last one sealed: rows are locked while they change, so an earlier
// change is never sealed after a later one. Within a batch and among unsealed events the order
// comes from event IDs, that is, from the servers' clocks. Final states come first regardless.
var resources = []struct {
	kind, table, id, subject string
	events                   string // narrows the events of the subject type
	first                    string // true for final events, which sort first; type is never null
	state                    string
	optional                 bool // rows without any event are fine if state is empty
}{
	{
		kind: "account_event", table: "lf.accounts", id: "id", subject: "account", events: "true", first: "type IS NULL",
		state: `'id', id, 'ledger_id', ledger_id, 'asset', asset, 'name', name, 'code', code, 'kind', kind, 'status', status,
			'floor', floor::text, 'metadata', metadata, 'created_at', created_at`,
	},
	{
		kind: "principal_event", table: "lf.principals", id: "id", subject: "agent", events: "true", first: "type = 'agent.revoked'",
		state: `'id', id, 'kind', kind, 'name', name, 'external_id', external_id, 'parent_id', parent_id, 'root_id', root_id, 'depth', depth,
			'scopes', scopes, 'status', status, 'frozen_by', frozen_by, 'frozen_reason', frozen_reason, 'frozen_at', frozen_at, 'metadata', metadata, 'created_at', created_at`,
	},
	{
		kind: "key_event", table: "lf.api_keys", id: "id", subject: "key", events: "true", first: "type = 'key.revoked'",
		state: `'id', id, 'principal_id', principal_id, 'name', name, 'hint', hint, 'expires_at', expires_at, 'revoked_at', revoked_at, 'created_at', created_at`,
	},
	{
		// policy.denied shares the subject type but describes an admission; see denials.
		kind: "policy_event", table: "lf.policies", id: "principal_id", subject: "policy", events: "type <> 'policy.denied'", first: "type IS NULL",
		state: `'principal_id', principal_id, 'version', version, 'document', document, 'updated_by', updated_by, 'updated_at', updated_at`,
	},
	{
		kind: "approval_event", table: "lf.approvals", id: "id", subject: "approval", events: "true", first: "type <> 'approval.requested'",
		state: `'id', id, 'transfer_id', transfer_id, 'admission_id', admission_id, 'requested_by', requested_by, 'status', status, 'trigger', trigger,
			'expires_at', expires_at, 'decided_by', decided_by, 'decided_at', decided_at, 'decision_reason', decision_reason, 'created_at', created_at`,
	},
	{
		kind: "workspace_event", table: "lf.workspaces", id: "id", subject: "workspace", events: "true", first: "type IS NULL", optional: true,
		state: `'halted_at', halted_at, 'halted_by', halted_by, 'halt_reason', halt_reason`,
	},
}

func (v *verifier) resources() error {
	for _, r := range resources {
		column := "workspace_id"
		if r.table == "lf.workspaces" {
			column = "id"
		}
		rows, err := v.tx.Query(v.ctx, fmt.Sprintf(`WITH latest AS (
				SELECT DISTINCT ON (subject_id) subject_id, id FROM lf.events
				WHERE workspace_id = $1 AND subject_type = '%s' AND %s
				ORDER BY subject_id, (%s) DESC, seq DESC NULLS FIRST, id DESC)
			SELECT coalesce(r.id, l.subject_id), coalesce(r.state, ''), coalesce(e.id, ''), coalesce(e.type, ''), coalesce(e.payload::text, '')
			FROM (SELECT %s AS id, json_build_object(%s)::text AS state FROM %s WHERE %s = $1) r
			FULL JOIN latest l ON l.subject_id = r.id
			LEFT JOIN lf.events e ON e.id = l.id ORDER BY 1`, r.subject, r.events, r.first, r.id, r.state, r.table, column), v.ws)
		if err != nil {
			return fmt.Errorf("check %s: %w", r.kind, err)
		}
		var id, state, eventID, eventType, payload string
		_, err = pgx.ForEachRow(rows, []any{&id, &state, &eventID, &eventType, &payload}, func() error {
			switch {
			case eventType == store.EventPolicyDeleted:
				if state != "" {
					v.out.add(r.kind, id, "no policy", state, "the policy exists although event %s deleted it", eventID)
				}
			case state == "":
				v.out.add(r.kind, id, "a row in "+r.table, "none", "event %s (%s) describes something that no longer exists", eventID, eventType)
			case eventID == "" && !r.optional:
				v.out.add(r.kind, id, "an event", "none", "no event records this row of %s", r.table)
			default:
				if eventID == "" {
					payload, eventID = "{}", "(none)"
				}
				v.compareRow(r.kind, id, eventID, state, payload)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("check %s: %w", r.kind, err)
		}
	}
	return nil
}

// compareRow compares every field of state with the event's payload.
func (v *verifier) compareRow(kind, id, eventID, state, payload string) {
	var row, event map[string]json.RawMessage
	if json.Unmarshal([]byte(state), &row) != nil || json.Unmarshal([]byte(payload), &event) != nil {
		v.out.add(kind, id, "a readable payload", "unreadable", "event %s cannot be compared with the current row", eventID)
		return
	}
	for _, field := range slices.Sorted(func(yield func(string) bool) {
		for k := range row {
			if !yield(k) {
				return
			}
		}
	}) {
		if !sameJSON(field, event[field], row[field]) {
			v.out.add(kind, id, shown(event[field]), shown(row[field]), "%s differs from what event %s recorded", field, eventID)
		}
	}
}

func shown(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "none"
	}
	return string(raw)
}

// sameJSON compares an event's value with the stored one. Absent, null and empty are the same,
// because payloads omit empty fields. Numbers inside metadata are compared as float64: the
// services read them back that way, so later events carry no more precision than that.
func sameJSON(field string, event, row json.RawMessage) bool {
	if bytes.Equal(event, row) {
		return true
	}
	decode := func(raw json.RawMessage) any {
		var x any
		if len(raw) > 0 && json.Unmarshal(raw, &x) != nil {
			return string(raw)
		}
		if s, ok := x.(string); ok && strings.HasSuffix(field, "_at") {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return t.UnixMicro()
			}
		}
		if x == nil || x == "" {
			return nil
		}
		if v := reflect.ValueOf(x); (v.Kind() == reflect.Map || v.Kind() == reflect.Slice) && v.Len() == 0 {
			return nil
		}
		return x
	}
	return reflect.DeepEqual(decode(event), decode(row))
}

const denialPage = 1000

// denials matches policy.denied events with denied admissions. The payload of the event is the
// admission; one without a principal comes from an operator and has no row.
func (v *verifier) denials() error {
	type denial struct{ eventID, payload string }
	matched, last := map[string]bool{}, ""
	for {
		rows, err := v.tx.Query(v.ctx, `SELECT id, payload::text FROM lf.events
			WHERE workspace_id = $1 AND type = 'policy.denied' AND id > $2 ORDER BY id LIMIT $3`, v.ws, last, denialPage)
		if err != nil {
			return err
		}
		page, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (d denial, err error) { return d, r.Scan(&d.eventID, &d.payload) })
		if err != nil {
			return err
		}
		ids, facts := make([]string, len(page)), make([]domain.Admission, len(page))
		for i, d := range page {
			if err := json.Unmarshal([]byte(d.payload), &facts[i]); err != nil || facts[i].ID == "" {
				v.out.add("admission_event", d.eventID, "an admission", "unreadable", "the payload of the refusal cannot be read as an admission")
			}
			ids[i], last = facts[i].ID, d.eventID
		}
		rows, err = v.tx.Query(v.ctx, `SELECT id, json_build_object('id', id, 'principal_id', principal_id, 'transfer_id', transfer_id, 'reference', reference,
				'decision', decision, 'code', code, 'details', details, 'policy_version', policy_version, 'created_at', created_at)::text
			FROM lf.admissions WHERE workspace_id = $1 AND id = ANY ($2)`, v.ws, ids)
		if err != nil {
			return err
		}
		states := map[string]string{}
		var id, state string
		if _, err := pgx.ForEachRow(rows, []any{&id, &state}, func() error { states[id] = state; return nil }); err != nil {
			return err
		}
		for i, d := range page {
			if facts[i].ID == "" || facts[i].PrincipalID == "" {
				continue
			}
			state, ok := states[facts[i].ID]
			if !ok {
				v.out.add("admission_event", facts[i].ID, "a denied admission", "none", "event %s records a refusal that is no longer among the admissions", d.eventID)
				continue
			}
			matched[facts[i].ID] = true
			v.compareRow("admission_event", facts[i].ID, d.eventID, state, d.payload)
		}
		if len(page) < denialPage {
			break
		}
	}
	rows, err := v.tx.Query(v.ctx, `SELECT id FROM lf.admissions WHERE workspace_id = $1 AND decision = 'denied' ORDER BY id`, v.ws)
	if err != nil {
		return err
	}
	var id string
	_, err = pgx.ForEachRow(rows, []any{&id}, func() error {
		if !matched[id] {
			v.out.add("admission_event", id, "a policy.denied event", "none", "no event records this refusal")
		}
		return nil
	})
	return err
}
