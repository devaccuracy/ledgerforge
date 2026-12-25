package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/proof"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

var ctx = context.Background()

// fixture writes ledger rows directly, the way the spec says the other packages do.
type fixture struct {
	t                     testing.TB
	db                    *store.DB
	svc                   *Service
	ws                    string
	agent, human, auditor domain.Actor
	src, dst              string
}

func signer(t testing.TB, fill byte) *proof.Signer {
	t.Helper()
	s, err := proof.NewSigner(bytes.Repeat([]byte{fill}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newFixture(t testing.TB, db *store.DB, s *proof.Signer) *fixture {
	ws := storetest.Workspace(t, db)
	f := &fixture{
		t: t, db: db, svc: New(db, s), ws: ws,
		agent:   storetest.Actor(t, db, ws, domain.PrincipalAgent, nil, domain.ScopeTransfersWrite),
		human:   storetest.Actor(t, db, ws, domain.PrincipalHuman, nil, domain.ScopeApprovalsDecide),
		auditor: storetest.Actor(t, db, ws, domain.PrincipalService, nil, domain.ScopeAuditRead),
		src:     storetest.Account(t, db, ws, "USD", ""), dst: storetest.Account(t, db, ws, "USD", "0"),
	}
	// storetest inserts rows only; the services would have journaled them.
	err := db.InWorkspace(ctx, ws, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT 'workspace.created', id, json_build_object('id', id, 'name', name, 'metadata', metadata, 'created_at', created_at)::text FROM lf.workspaces WHERE id = $1
			UNION ALL SELECT 'asset.created', code, json_build_object('code', code, 'scale', scale, 'created_at', created_at)::text FROM lf.assets WHERE workspace_id = $1
			UNION ALL SELECT 'ledger.created', id, json_build_object('id', id, 'name', name, 'created_at', created_at)::text FROM lf.ledgers WHERE workspace_id = $1
			UNION ALL SELECT 'agent.created', id, json_build_object('id', id, 'kind', kind, 'name', name, 'root_id', root_id, 'depth', depth,
				'scopes', scopes, 'status', status, 'metadata', metadata, 'created_at', created_at)::text FROM lf.principals WHERE workspace_id = $1
			UNION ALL SELECT 'account.created', id, json_build_object('id', id, 'ledger_id', ledger_id, 'asset', asset, 'name', name, 'kind', kind, 'status', status,
				'floor', floor::text, 'metadata', metadata, 'created_at', created_at)::text FROM lf.accounts WHERE workspace_id = $1`, ws)
		if err != nil {
			return err
		}
		type event struct{ typ, subject, payload string }
		events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (e event, err error) { return e, r.Scan(&e.typ, &e.subject, &e.payload) })
		for _, e := range events {
			if _, err := store.Append(ctx, tx, ws, e.typ, e.subject, "operator", json.RawMessage(e.payload)); err != nil {
				return err
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type spec struct {
	captured, released int64 // of an amount of 100
	held               bool  // funds were reserved first
	approval           domain.ApprovalStatus
	reverses           string
	events             []string
}

func (f *fixture) write(s spec) domain.Transfer {
	f.t.Helper()
	const amount = 100
	src, dst, start := f.src, f.dst, store.Now()
	tr := domain.Transfer{
		ID: store.NewID(store.PrefixTransfer), Kind: domain.TransferKindTransfer, Mode: domain.ModePost, ReversesID: s.reverses,
		InitiatedBy: f.agent.ID(), Intent: &domain.Intent{Rationale: "pay <invoice> & 漢字"}, IntentHash: "abc", Description: "invoice",
		EffectiveAt: start, CreatedAt: start, Metadata: domain.Metadata{"big": json.Number("12345678901234567890"), "tags": []any{"<a>", 1.5}},
	}
	tr.Reference = "ref-" + tr.ID
	if s.reverses != "" {
		tr.Kind, src, dst = domain.TransferKindReversal, dst, src
	}
	if s.held && s.approval == "" {
		tr.Mode = domain.ModeHold
	}
	n := domain.NewAmount
	tr.Legs = []domain.Leg{{Source: src, Destination: dst, Asset: "USD", Amount: n(amount)}}
	var admission *string
	if s.held || s.captured > 0 { // a transfer that never got past its schedule was not admitted
		tr.AdmissionID = store.NewID(store.PrefixAdmission)
		admission = &tr.AdmissionID
	}
	decision := domain.DecisionAllowed
	if s.approval != "" {
		decision, tr.ApprovalID = domain.DecisionApprovalRequired, store.NewID(store.PrefixApproval)
	}
	err := f.db.InWorkspace(ctx, f.ws, func(tx pgx.Tx) error {
		exec := func(sql string, args ...any) {
			if _, err := tx.Exec(ctx, sql, args...); err != nil {
				f.t.Fatalf("seed: %v\n%s", err, sql)
			}
		}
		if admission != nil {
			exec(`INSERT INTO lf.admissions (id, workspace_id, principal_id, transfer_id, reference, decision) VALUES ($1,$2,$3,$4,$5,$6)`,
				tr.AdmissionID, f.ws, tr.InitiatedBy, tr.ID, tr.Reference, decision)
		}
		exec(`INSERT INTO lf.transfers (id, workspace_id, reference, fingerprint, kind, mode, status, reverses_id, description, initiated_by, admission_id, intent, intent_hash, effective_at, metadata, created_at)
			VALUES ($1,$2,$3,'\x00',$4,$5,'scheduled',nullif($6,''),$7,$8,$9,$10,$11,$12,$13,$12)`,
			tr.ID, f.ws, tr.Reference, tr.Kind, tr.Mode, s.reverses, tr.Description, tr.InitiatedBy, admission, tr.Intent, tr.IntentHash, start, tr.Metadata)
		exec(`INSERT INTO lf.transfer_legs (workspace_id, transfer_id, leg_no, source_account_id, destination_account_id, asset, amount)
			VALUES ($1,$2,0,$3,$4,'USD',$5)`, f.ws, tr.ID, src, dst, amount)
		approval := domain.Approval{ID: tr.ApprovalID, TransferID: tr.ID, AdmissionID: tr.AdmissionID, RequestedBy: tr.InitiatedBy,
			Status: domain.ApprovalPending, Trigger: map[string]any{}, CreatedAt: start}
		if s.approval != "" {
			exec(`INSERT INTO lf.approvals (id, workspace_id, transfer_id, admission_id, requested_by, created_at) VALUES ($1,$2,$3,$4,$5,$6)`,
				tr.ApprovalID, f.ws, tr.ID, tr.AdmissionID, tr.InitiatedBy, start)
		}
		// Each event is one step: it sets the state, writes the entries and journals the result.
		isOpen := false
		for i, typ := range s.events {
			now := start.Add(time.Duration(i) * time.Microsecond)
			var move []func(happened time.Time) // entries, once the event's time is known
			if name, ok := strings.CutPrefix(typ, "approval."); ok {
				actor := f.agent.ID()
				if name != "requested" {
					approval.Status = domain.ApprovalStatus(name)
					if name == "approved" || name == "rejected" {
						actor = f.human.ID()
						approval.DecidedBy, approval.DecidedAt, approval.DecisionReason = actor, &now, "checked"
					}
					exec(`UPDATE lf.approvals SET status = $2, decided_by = nullif($3,''), decided_at = $4, decision_reason = nullif($5,'') WHERE id = $1`,
						approval.ID, approval.Status, approval.DecidedBy, approval.DecidedAt, approval.DecisionReason)
				}
				if _, err := store.Append(ctx, tx, f.ws, typ, approval.ID, actor, approval); err != nil {
					return err
				}
				continue
			}
			entry := func(bucket string, amount int64, at time.Time) {
				if amount == 0 {
					return
				}
				settling := i > 0 && (bucket == "posted" || amount < 0)
				move = append(move, func(happened time.Time) {
					if settling {
						at = happened
					}
					exec(`INSERT INTO lf.entries (workspace_id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at, created_at)
					VALUES ($1,$2,0,$3,$5,'debit',$6,$7,$8), ($1,$2,0,$4,$5,'credit',$6,$7,$8)`, f.ws, tr.ID, src, dst, bucket, amount, at, now)
					exec(`UPDATE lf.accounts SET `+bucket+`_debits = `+bucket+`_debits + $2 WHERE id = $1`, src, amount)
					exec(`UPDATE lf.accounts SET `+bucket+`_credits = `+bucket+`_credits + $2 WHERE id = $1`, dst, amount)
				})
			}
			tr.Status, tr.UpdatedAt = domain.TransferStatus(strings.TrimPrefix(typ, "transfer.")), now
			leg := &tr.Legs[0]
			switch typ {
			case "transfer.scheduled":
			case "transfer.awaiting_approval", "transfer.held":
				if !isOpen {
					entry("held", amount, start)
				}
				isOpen = true
			case "transfer.captured":
				tr.Status, leg.Captured = domain.StatusHeld, n(s.captured)
				entry("held", -s.captured, now)
				entry("posted", s.captured, now)
			default:
				tr.SettledAt = &now
				leg.Captured, leg.Released = n(s.captured), n(s.released)
				if isOpen {
					entry("held", -s.captured-s.released, now)
				}
				entry("posted", s.captured, now)
			}
			exec(`UPDATE lf.transfers SET status = $2, settled_at = $3, updated_at = $4 WHERE id = $1`, tr.ID, tr.Status, tr.SettledAt, now)
			exec(`UPDATE lf.transfer_legs SET captured = $2, released = $3 WHERE transfer_id = $1`, tr.ID, leg.Captured, leg.Released)
			ev, err := store.Append(ctx, tx, f.ws, typ, tr.ID, f.agent.ID(), tr)
			if err != nil {
				return err
			}
			for _, fn := range move {
				fn(ev.OccurredAt)
			}
		}
		if s.reverses != "" {
			exec(`UPDATE lf.transfer_legs SET reversed = reversed + $2 WHERE transfer_id = $1`, s.reverses, s.captured)
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return tr
}

func (f *fixture) post() domain.Transfer {
	return f.write(spec{captured: 100, events: []string{"transfer.posted"}})
}

// everyKind writes one transfer per lifecycle, keyed by a short name.
func (f *fixture) everyKind() map[string]domain.Transfer {
	out := map[string]domain.Transfer{"posted": f.post()}
	for name, s := range map[string]spec{
		"held":      {held: true, events: []string{"transfer.held"}},
		"partial":   {held: true, captured: 30, events: []string{"transfer.held", "transfer.captured"}},
		"captured":  {held: true, captured: 60, released: 40, events: []string{"transfer.held", "transfer.posted"}},
		"released":  {held: true, released: 100, events: []string{"transfer.held", "transfer.released"}},
		"canceled":  {events: []string{"transfer.scheduled", "transfer.released"}},
		"scheduled": {events: []string{"transfer.scheduled"}},
		"failed":    {events: []string{"transfer.scheduled", "transfer.failed"}},
		"waiting":   {held: true, approval: "pending", events: []string{"transfer.awaiting_approval", "approval.requested"}},
		"approved":  {held: true, captured: 100, approval: "approved", events: []string{"transfer.awaiting_approval", "approval.requested", "approval.approved", "transfer.posted"}},
		"rejected":  {held: true, released: 100, approval: "rejected", events: []string{"transfer.awaiting_approval", "approval.requested", "approval.rejected", "transfer.rejected"}},
		"expired":   {held: true, released: 100, approval: "expired", events: []string{"transfer.awaiting_approval", "approval.requested", "approval.expired", "transfer.expired"}},
		"reversal":  {captured: 100, reverses: out["posted"].ID, events: []string{"transfer.posted"}},
	} {
		out[name] = f.write(s)
	}
	return out
}

func (f *fixture) seal(batch int) int {
	f.t.Helper()
	n, err := f.svc.Seal(ctx, batch)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) verify(anchor ...domain.Checkpoint) domain.AuditReport {
	f.t.Helper()
	r, err := f.svc.Verify(ctx, f.auditor, anchor)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) clean(when string, anchor ...domain.Checkpoint) domain.AuditReport {
	f.t.Helper()
	r := f.verify(anchor...)
	if !r.OK || len(r.Findings) != 0 {
		f.t.Fatalf("%s: want no findings, got %+v", when, r.Findings)
	}
	return r
}

// tamper runs SQL as a superuser with triggers and foreign keys disabled.
func (f *fixture) tamper(sql string, args ...any) {
	f.t.Helper()
	err := pgx.BeginFunc(ctx, f.db.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, sql, args...)
		if err == nil && tag.RowsAffected() == 0 {
			f.t.Errorf("tampering changed nothing: %s", sql)
		}
		return err
	})
	if err != nil {
		f.t.Fatalf("%v\n%s", err, sql)
	}
}
