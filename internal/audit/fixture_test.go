package audit

import (
	"bytes"
	"context"
	"testing"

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
	return &fixture{
		t: t, db: db, svc: New(db, s), ws: ws,
		agent:   storetest.Actor(t, db, ws, domain.PrincipalAgent, nil, domain.ScopeTransfersWrite),
		human:   storetest.Actor(t, db, ws, domain.PrincipalHuman, nil, domain.ScopeApprovalsDecide),
		auditor: storetest.Actor(t, db, ws, domain.PrincipalService, nil, domain.ScopeAuditRead),
		src:     storetest.Account(t, db, ws, "USD", ""), dst: storetest.Account(t, db, ws, "USD", "0"),
	}
}

type spec struct {
	status             domain.TransferStatus
	captured, released int64 // of an amount of 100
	held               bool  // funds were reserved first
	approval           domain.ApprovalStatus
	reverses           string
	events             []string
}

func (f *fixture) write(s spec) domain.Transfer {
	f.t.Helper()
	const amount = 100
	src, dst := f.src, f.dst
	tr := domain.Transfer{
		ID: store.NewID(store.PrefixTransfer), Kind: domain.TransferKindTransfer, Mode: domain.ModePost, Status: s.status, ReversesID: s.reverses,
		InitiatedBy: f.agent.ID(), AdmissionID: store.NewID(store.PrefixAdmission), Intent: &domain.Intent{Rationale: "pay <invoice> & 漢字"}, IntentHash: "abc",
		EffectiveAt: store.Now(), CreatedAt: store.Now(), Metadata: domain.Metadata{},
	}
	tr.Reference = "ref-" + tr.ID
	if s.reverses != "" {
		tr.Kind, src, dst = domain.TransferKindReversal, dst, src
	}
	if s.held && s.approval == "" {
		tr.Mode = domain.ModeHold
	}
	n := domain.NewAmount
	tr.Legs = []domain.Leg{{Source: src, Destination: dst, Asset: "USD", Amount: n(amount), Captured: n(s.captured), Released: n(s.released)}}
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
		exec(`INSERT INTO lf.admissions (id, workspace_id, principal_id, transfer_id, reference, decision) VALUES ($1,$2,$3,$4,$5,$6)`,
			tr.AdmissionID, f.ws, tr.InitiatedBy, tr.ID, tr.Reference, decision)
		exec(`INSERT INTO lf.transfers (id, workspace_id, reference, fingerprint, kind, mode, status, reverses_id, initiated_by, admission_id, intent, intent_hash, effective_at)
			VALUES ($1,$2,$3,'\x00',$4,$5,$6,nullif($7,''),$8,$9,$10,$11,$12)`,
			tr.ID, f.ws, tr.Reference, tr.Kind, tr.Mode, tr.Status, s.reverses, tr.InitiatedBy, tr.AdmissionID, tr.Intent, tr.IntentHash, tr.EffectiveAt)
		exec(`INSERT INTO lf.transfer_legs (workspace_id, transfer_id, leg_no, source_account_id, destination_account_id, asset, amount, captured, released)
			VALUES ($1,$2,0,$3,$4,'USD',$5,$6,$7)`, f.ws, tr.ID, src, dst, amount, s.captured, s.released)
		entry := func(bucket string, amount int64) {
			if amount == 0 {
				return
			}
			exec(`INSERT INTO lf.entries (workspace_id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at)
				VALUES ($1,$2,0,$3,$5,'debit',$6,$7), ($1,$2,0,$4,$5,'credit',$6,$7)`, f.ws, tr.ID, src, dst, bucket, amount, tr.EffectiveAt)
			exec(`UPDATE lf.accounts SET `+bucket+`_debits = `+bucket+`_debits + $2 WHERE id = $1`, src, amount)
			exec(`UPDATE lf.accounts SET `+bucket+`_credits = `+bucket+`_credits + $2 WHERE id = $1`, dst, amount)
		}
		if s.held {
			entry("held", amount)
			entry("held", -(s.captured + s.released))
		}
		entry("posted", s.captured)
		if s.reverses != "" {
			exec(`UPDATE lf.transfer_legs SET reversed = reversed + $2 WHERE transfer_id = $1`, s.reverses, s.captured)
		}
		if s.approval != "" {
			var by *string
			if s.approval == domain.ApprovalApproved || s.approval == domain.ApprovalRejected {
				id := f.human.ID()
				by = &id
			}
			exec(`INSERT INTO lf.approvals (id, workspace_id, transfer_id, admission_id, requested_by, status, decided_by, decided_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,CASE WHEN $7::text IS NULL THEN NULL ELSE now() END)`,
				tr.ApprovalID, f.ws, tr.ID, tr.AdmissionID, tr.InitiatedBy, s.approval, by)
		}
		for _, typ := range s.events {
			subject, actor := tr.ID, f.agent.ID()
			if typ[:4] == "appr" {
				subject = tr.ApprovalID
				if typ != store.EventApprovalRequested {
					actor = f.human.ID()
				}
			}
			if _, err := store.Append(ctx, tx, f.ws, typ, subject, actor, tr); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return tr
}

func (f *fixture) post() domain.Transfer {
	return f.write(spec{status: "posted", captured: 100, events: []string{"transfer.posted"}})
}

// everyKind writes one transfer per lifecycle, keyed by a short name.
func (f *fixture) everyKind() map[string]domain.Transfer {
	out := map[string]domain.Transfer{"posted": f.post()}
	for name, s := range map[string]spec{
		"held":      {status: "held", held: true, events: []string{"transfer.held"}},
		"partial":   {status: "held", held: true, captured: 30, events: []string{"transfer.held", "transfer.captured"}},
		"captured":  {status: "posted", held: true, captured: 60, released: 40, events: []string{"transfer.held", "transfer.posted"}},
		"released":  {status: "released", held: true, released: 100, events: []string{"transfer.held", "transfer.released"}},
		"canceled":  {status: "released", events: []string{"transfer.scheduled", "transfer.released"}},
		"scheduled": {status: "scheduled", events: []string{"transfer.scheduled"}},
		"failed":    {status: "failed", events: []string{"transfer.scheduled", "transfer.failed"}},
		"waiting":   {status: "awaiting_approval", held: true, approval: "pending", events: []string{"transfer.awaiting_approval", "approval.requested"}},
		"approved":  {status: "posted", held: true, captured: 100, approval: "approved", events: []string{"transfer.awaiting_approval", "approval.requested", "approval.approved", "transfer.posted"}},
		"rejected":  {status: "rejected", held: true, released: 100, approval: "rejected", events: []string{"transfer.awaiting_approval", "approval.requested", "approval.rejected", "transfer.rejected"}},
		"expired":   {status: "expired", held: true, released: 100, approval: "expired", events: []string{"transfer.awaiting_approval", "approval.requested", "approval.expired", "transfer.expired"}},
		"reversal":  {status: "posted", captured: 100, reverses: out["posted"].ID, events: []string{"transfer.posted"}},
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
