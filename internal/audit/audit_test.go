package audit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/proof"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

func TestVerifyIsCleanForEveryLifecycle(t *testing.T) {
	db := storetest.New(t)
	for _, s := range []*proof.Signer{nil, signer(t, 1)} {
		f := newFixture(t, db, s)
		f.clean("empty workspace")
		f.everyKind()
		if r := f.clean("before sealing"); r.Pending != r.Events || r.Events == 0 {
			t.Errorf("pending = %d of %d events", r.Pending, r.Events)
		}
		if n := f.seal(4); n == 0 {
			t.Error("nothing was sealed")
		}
		r := f.clean("after sealing")
		if r.Pending != 0 || r.Checkpoints != (r.Events+3)/4 || r.Signed+r.Unsigned != r.Checkpoints || (r.Signed > 0) != (s != nil) || r.Transfers != 13 || r.Accounts != 2 || r.Entries == 0 || r.Anchored {
			t.Errorf("unexpected report: %+v", r)
		}
	}
}

func TestTampering(t *testing.T) {
	t.Parallel()
	db := storetest.New(t)
	type tc struct {
		name, sql, arg string // arg names a transfer from everyKind, whose ID is $1; "" passes the workspace
		kinds          []string
		subject        string // expected subject of the first kind; "" means the transfer
	}
	cases := []tc{
		{"entry amount", `UPDATE lf.entries SET amount = 101 WHERE transfer_id = $1 AND bucket = 'posted' AND side = 'debit'`, "posted",
			[]string{"transfer_entries", "account_counter", "asset_unbalanced"}, ""},
		{"entry deleted", `DELETE FROM lf.entries WHERE transfer_id = $1`, "posted", []string{"transfer_entries", "account_counter"}, ""},
		{"entry moved to another account", `UPDATE lf.entries e SET account_id = (SELECT source_account_id FROM lf.transfer_legs WHERE transfer_id = $1) WHERE transfer_id = $1 AND side = 'credit'`, "posted",
			[]string{"entry", "account_counter"}, "*"},
		{"account counter", `UPDATE lf.accounts SET posted_credits = posted_credits + 1 WHERE workspace_id = $1 AND floor = 0`, "", []string{"account_counter"}, "dst"},
		{"status final to open", `UPDATE lf.transfers SET status = 'held' WHERE id = $1`, "captured", []string{"transfer_status"}, ""},
		{"status between final states", `UPDATE lf.transfers SET status = 'expired' WHERE id = $1`, "released", []string{"transfer_status"}, ""},
		{"status of a rejected transfer", `UPDATE lf.transfers SET status = 'posted' WHERE id = $1`, "rejected", []string{"transfer_status", "approval"}, ""},
		{"consistent change of an amount", `WITH l AS (UPDATE lf.transfer_legs SET amount = 900, captured = 900 WHERE transfer_id = $1),
			e AS (UPDATE lf.entries SET amount = 900 WHERE transfer_id = $1)
			UPDATE lf.accounts SET posted_debits = posted_debits + CASE WHEN floor IS NULL THEN 800 ELSE 0 END, posted_credits = posted_credits + CASE WHEN floor IS NULL THEN 0 ELSE 800 END
			WHERE workspace_id = (SELECT workspace_id FROM lf.transfers WHERE id = $1)`, "approved", []string{"transfer_event"}, ""},
		{"rationale", `UPDATE lf.transfers SET intent = '{"rationale":"innocent"}' WHERE id = $1`, "posted", []string{"transfer_event"}, ""},
		{"unknown field in the intent", `UPDATE lf.transfers SET intent = intent || '{"z":1}' WHERE id = $1`, "posted", []string{"transfer_event"}, ""},
		{"initiator", `UPDATE lf.transfers SET initiated_by = (SELECT decided_by FROM lf.approvals WHERE workspace_id = transfers.workspace_id AND decided_by IS NOT NULL LIMIT 1) WHERE id = $1`, "posted", []string{"transfer_event", "admission"}, ""},
		{"reversed amount", `UPDATE lf.transfer_legs SET reversed = 0 WHERE transfer_id = $1`, "posted", []string{"transfer_reversed"}, ""},
		{"approver", `UPDATE lf.approvals SET decided_by = 'operator' WHERE transfer_id = $1`, "approved", []string{"approval_event"}, "*"},
		{"approval status", `UPDATE lf.approvals SET status = 'approved' WHERE transfer_id = $1`, "waiting", []string{"approval", "approval_event"}, "*"},
		{"approval deleted", `DELETE FROM lf.approvals WHERE transfer_id = $1`, "approved", []string{"transfer_approval", "approval_event"}, ""},
		{"admission decision", `UPDATE lf.admissions SET decision = 'denied' WHERE transfer_id = $1`, "posted", []string{"admission"}, ""},
		{"admission invented", `INSERT INTO lf.admissions (id, workspace_id, principal_id, transfer_id, reference, decision)
			SELECT 'adm_' || id, workspace_id, principal_id, transfer_id, 'other', 'allowed' FROM lf.admissions WHERE transfer_id = $1`, "posted", []string{"admission"}, "*"},
		{"transfer deleted", `DELETE FROM lf.transfers WHERE id = $1`, "failed", []string{"transfer_missing", "transfer_legs"}, ""},
		{"event payload", `UPDATE lf.events SET payload = replace(payload::text, '"100"', '"999"')::json WHERE subject_id = $1`, "posted", []string{"event_hash", "transfer_event"}, "event"},
		{"event payload whitespace", `UPDATE lf.events SET payload = (payload::text || ' ')::json WHERE subject_id = $1`, "posted", []string{"event_hash"}, "event"},
		{"event actor", `UPDATE lf.events SET actor_id = 'prn_somebody' WHERE subject_id = $1`, "posted", []string{"event_hash"}, "event"},
		{"event time", `UPDATE lf.events SET occurred_at = occurred_at - interval '1 microsecond' WHERE subject_id = $1`, "posted", []string{"event_hash"}, "event"},
		{"approval reason", `UPDATE lf.approvals SET decision_reason = 'forged' WHERE transfer_id = $1`, "approved", []string{"approval_event"}, "*"},
		{"approval decision time", `UPDATE lf.approvals SET decided_at = decided_at - interval '1 year' WHERE transfer_id = $1`, "approved", []string{"approval_event"}, "*"},
		{"approval trigger", `UPDATE lf.approvals SET trigger = '{"limit":"1"}' WHERE transfer_id = $1`, "waiting", []string{"approval_event"}, "*"},
		{"approval deadline", `UPDATE lf.approvals SET expires_at = now() + interval '9 years' WHERE transfer_id = $1`, "waiting", []string{"approval_event"}, "*"},
		{"transfer description", `UPDATE lf.transfers SET description = 'x' WHERE id = $1`, "held", []string{"transfer_event"}, ""},
		{"transfer metadata", `UPDATE lf.transfers SET metadata = '{"a":1}' WHERE id = $1`, "held", []string{"transfer_event"}, ""},
		{"transfer failure code", `UPDATE lf.transfers SET failure_code = 'x' WHERE id = $1`, "failed", []string{"transfer_event"}, ""},
		{"transfer effective_at", `UPDATE lf.transfers SET effective_at = effective_at - interval '1 year' WHERE id = $1`, "posted", []string{"transfer_event", "entry_time"}, ""},
		{"transfer created_at", `UPDATE lf.transfers SET created_at = created_at - interval '1 second' WHERE id = $1`, "posted", []string{"transfer_event"}, ""},
		{"transfer execute_at", `UPDATE lf.transfers SET execute_at = now() WHERE id = $1`, "scheduled", []string{"transfer_event"}, ""},
		{"transfer expires_at", `UPDATE lf.transfers SET expires_at = now() + interval '9 years' WHERE id = $1`, "held", []string{"transfer_event"}, ""},
		{"transfer settled_at", `UPDATE lf.transfers SET settled_at = now() - interval '1 year' WHERE id = $1`, "posted", []string{"transfer_event"}, ""},
		{"entries of a posting backdated", `UPDATE lf.entries SET effective_at = effective_at - interval '1 year' WHERE transfer_id = $1`, "posted", []string{"entry_time"}, ""},
		{"entries of a capture backdated", `UPDATE lf.entries SET effective_at = effective_at - interval '1 year' WHERE transfer_id = $1 AND (bucket = 'posted' OR amount < 0)`, "partial", []string{"entry_time"}, ""},
		{"held entries backdated", `UPDATE lf.entries SET effective_at = effective_at - interval '1 year' WHERE transfer_id = $1`, "held", []string{"entry_time"}, ""},
		{"account floor", `UPDATE lf.accounts SET floor = NULL WHERE workspace_id = $1 AND floor = 0`, "", []string{"account_event"}, "dst"},
		{"account name", `UPDATE lf.accounts SET name = 'x' WHERE workspace_id = $1 AND floor = 0`, "", []string{"account_event"}, "dst"},
		{"account status", `UPDATE lf.accounts SET status = 'frozen' WHERE workspace_id = $1 AND floor = 0`, "", []string{"account_event"}, "dst"},
		{"account metadata", `UPDATE lf.accounts SET metadata = '{"a":"b"}' WHERE workspace_id = $1 AND floor = 0`, "", []string{"account_event"}, "dst"},
		{"account invented", `INSERT INTO lf.accounts (id, workspace_id, ledger_id, asset, name, kind) SELECT 'acc_ghost', workspace_id, ledger_id, asset, 'ghost', kind FROM lf.accounts WHERE workspace_id = $1 AND floor = 0`, "", []string{"account_event"}, "acc_ghost"},
		{"principal scopes", `UPDATE lf.principals SET scopes = '{*,agents:manage}' WHERE workspace_id = $1 AND kind = 'agent'`, "", []string{"principal_event"}, "agent"},
		{"principal status", `UPDATE lf.principals SET status = 'frozen' WHERE workspace_id = $1 AND kind = 'agent'`, "", []string{"principal_event"}, "agent"},
		{"policy invented", `INSERT INTO lf.policies (principal_id, workspace_id, version, document, updated_by) SELECT id, workspace_id, 1, '{"rules":[]}', 'x' FROM lf.principals WHERE workspace_id = $1 AND kind = 'agent'`, "", []string{"policy_event"}, "agent"},
		{"event deleted", `DELETE FROM lf.events WHERE workspace_id = $1 AND seq = 2`, "", []string{"event_missing", "checkpoint_root"}, "seq 2"},
		{"last event of a checkpoint deleted", `DELETE FROM lf.events WHERE workspace_id = $1 AND seq = 4`, "", []string{"checkpoint_event_missing", "event_missing"}, "checkpoint 4"},
		{"event hash", `UPDATE lf.events SET hash = sha256(hash) WHERE workspace_id = $1 AND seq = 2`, "", []string{"event_hash", "event_link", "checkpoint_root"}, "*"},
		{"tail cut off", `WITH c AS (DELETE FROM lf.checkpoints WHERE workspace_id = $1 AND to_seq > 4)
			DELETE FROM lf.events WHERE workspace_id = $1 AND seq > 4`, "", []string{"chain_head"}, "ws"},
		{"checkpoint root", `UPDATE lf.checkpoints SET merkle_root = sha256(merkle_root) WHERE workspace_id = $1 AND to_seq = 4`, "", []string{"checkpoint_root", "checkpoint_signature"}, "checkpoint 4"},
		{"signature", `UPDATE lf.checkpoints SET signature = set_byte(signature, 0, get_byte(signature, 0) # 1) WHERE workspace_id = $1 AND to_seq = 4`, "", []string{"checkpoint_signature"}, "checkpoint 4"},
		{"signature removed", `UPDATE lf.checkpoints SET signature = NULL, key_id = NULL WHERE workspace_id = $1 AND to_seq = 8`, "", []string{"checkpoint_unsigned"}, "checkpoint 8"},
		{"signing key", `UPDATE lf.checkpoints SET key_id = 'deadbeef' WHERE workspace_id = $1 AND to_seq = 8`, "", []string{"checkpoint_key"}, "checkpoint 8"},
		{"checkpoint deleted", `DELETE FROM lf.checkpoints WHERE workspace_id = $1 AND to_seq = 4`, "", []string{"checkpoint_gap"}, "checkpoint 8"},
		{"last checkpoint deleted", `DELETE FROM lf.checkpoints c WHERE workspace_id = $1 AND to_seq = (SELECT max(to_seq) FROM lf.checkpoints WHERE workspace_id = $1)`, "", []string{"checkpoint_missing"}, "*"},
		{"chain head", `UPDATE lf.chain_heads SET seq = seq + 1 WHERE workspace_id = $1`, "", []string{"chain_head"}, "ws"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, db, signer(t, 1))
			transfers := f.everyKind()
			f.seal(4)
			f.clean("before tampering")
			other := newFixture(t, db, signer(t, 1))
			other.post()

			arg := f.ws
			if c.arg != "" {
				arg = transfers[c.arg].ID
			}
			var eventID string
			if err := db.Pool.QueryRow(ctx, `SELECT coalesce(min(id), '') FROM lf.events WHERE subject_id = $1`, arg).Scan(&eventID); err != nil {
				t.Fatal(err)
			}
			f.tamper(c.sql, arg)

			r := f.verify()
			if r.OK {
				t.Fatal("the change was not noticed")
			}
			got := map[string]domain.Finding{}
			for _, finding := range r.Findings {
				if _, ok := got[finding.Kind]; !ok {
					got[finding.Kind] = finding
				}
				if finding.Subject == "" || finding.Message == "" || finding.Expected == finding.Actual {
					t.Errorf("vague finding: %+v", finding)
				}
			}
			for _, kind := range c.kinds {
				if _, ok := got[kind]; !ok {
					t.Errorf("no %s finding in %+v", kind, r.Findings)
				}
			}
			want := map[string]string{"": arg, "event": eventID, "ws": f.ws, "dst": f.dst, "agent": f.agent.ID()}[c.subject]
			if want == "" {
				want = c.subject
			}
			if first := got[c.kinds[0]]; c.subject != "*" && first.Subject != want {
				t.Errorf("%s names %q, want %q", first.Kind, first.Subject, want)
			}
			other.clean("another workspace")
		})
	}
}

func TestSmallChangeGivesOnlyItsOwnFinding(t *testing.T) {
	f := newFixture(t, storetest.New(t), signer(t, 1))
	f.everyKind()
	f.seal(4)
	f.tamper(`UPDATE lf.events SET actor_id = 'x' WHERE workspace_id = $1 AND seq = 2`, f.ws)
	if r := f.verify(); len(r.Findings) != 1 || r.Findings[0].Kind != "event_hash" {
		t.Errorf("want exactly one event_hash finding, got %+v", r.Findings)
	}
}

func (f *fixture) checkpoints() []domain.Checkpoint {
	f.t.Helper()
	page, err := f.svc.ListCheckpoints(ctx, f.auditor, domain.ListOptions{Limit: 200})
	if err != nil {
		f.t.Fatal(err)
	}
	return page.Data
}

func TestRewrittenChainNeedsAnAnchor(t *testing.T) {
	db := storetest.New(t)
	// Write access to the database is enough for this; no key has to be stolen. Once the seals
	// are removed, the server's own sealer signs whatever events it finds after a restart. Only
	// an anchor kept outside the database helps.
	for name, s := range map[string]*proof.Signer{"unsigned": nil, "signed": signer(t, 1)} {
		f := newFixture(t, db, s)
		f.everyKind()
		f.seal(4)
		// The anchor travels through JSON, as an exported file does.
		var anchor []domain.Checkpoint
		file, _ := json.Marshal(f.checkpoints())
		if err := json.Unmarshal(file, &anchor); err != nil {
			t.Fatal(err)
		}
		if r := f.clean("untouched, with an anchor", anchor...); !r.Anchored || r.AnchoredSeq != anchor[0].ToSeq {
			t.Error("report does not say how far it is anchored")
		}
		f.post()
		f.seal(4)
		f.clean("grown since the anchor", anchor...)

		f.tamper(`DELETE FROM lf.checkpoints WHERE workspace_id = $1`, f.ws)
		f.tamper(`DELETE FROM lf.chain_heads WHERE workspace_id = $1`, f.ws)
		f.tamper(`UPDATE lf.events SET seq = NULL, hash = NULL, prev_hash = NULL,
			actor_id = CASE WHEN seq = 2 THEN 'prn_scapegoat' ELSE actor_id END WHERE workspace_id = $1`, f.ws)

		// The running server remembers the chain and refuses to sign another one.
		if n := f.seal(4); n != 0 {
			t.Errorf("%s: sealed %d events over a rewritten chain", name, n)
		}
		if st, err := f.svc.Status(ctx, f.auditor); err != nil || !strings.Contains(st.SealingStopped, "went back") {
			t.Errorf("%s: status %+v, %v", name, st, err)
		}
		f.svc = New(db, s) // a restart forgets, and an operator accepted the change
		f.resume()
		f.seal(4)

		f.clean(name + ": rewritten chain without an anchor")
		r := f.verify(anchor...)
		roots := 0
		for _, finding := range r.Findings {
			// The last batch may now end at another event, so its checkpoint is gone.
			if finding.Kind == "anchor_mismatch" && strings.HasPrefix(finding.Message, "merkle_root") || finding.Kind == "anchor_missing" {
				roots++
			}
		}
		if r.OK || roots != len(anchor) {
			t.Errorf("%s: %d of %d rewritten roots found with an anchor: %+v", name, roots, len(anchor), r.Findings)
		}
		foreign := anchor[0]
		foreign.WorkspaceID, anchor[1].ToSeq = "wsp_other", 9999
		kinds := map[string]bool{}
		for _, finding := range f.verify(foreign, anchor[1]).Findings {
			kinds[finding.Kind] = true
		}
		if !kinds["anchor_workspace"] || !kinds["anchor_missing"] {
			t.Errorf("anchor findings: %v", kinds)
		}
	}
}

func TestKeyRotation(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	old, fresh := signer(t, 1), signer(t, 2)
	f.post()
	f.seal(0) // unsigned: no key was configured yet
	f.svc = New(f.db, old)
	f.post()
	f.seal(0)
	if r := f.clean("signing switched on"); r.Signed != 1 || r.Unsigned != 1 || r.SignedFromSeq != seeded+2 {
		t.Errorf("%+v", r)
	}
	f.svc = New(f.db, fresh)
	f.post()
	f.seal(0)
	if r := f.verify(); len(r.Findings) != 1 || r.Findings[0].Kind != "checkpoint_key" || r.Findings[0].Actual != old.KeyID() {
		t.Errorf("retired key: %+v", r.Findings)
	}
	f.svc.Trust(old.PublicKey())
	f.clean("retired key trusted")
}

func TestFindingsAreCapped(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || lpad(i::text, 26, '0'), $1, 'transfer.posted', 'transfer', 'trf_' || i, 'x', '{}', now() FROM generate_series(1, 1500) i`, f.ws)
	r := f.verify()
	last := r.Findings[len(r.Findings)-1]
	if r.OK || len(r.Findings) != 1000 || last.Kind != "findings_truncated" || last.Actual != "1500" {
		t.Errorf("%d findings, last %+v", len(r.Findings), last)
	}
}

// seeded is the number of events newFixture writes: the workspace, two assets, three
// principals, two ledgers and two accounts.
const seeded = 10

// assertChain checks the stored chain without going through Verify.
func assertChain(t *testing.T, f *fixture, want int64) {
	t.Helper()
	var n, distinct, low, high, unsealed, covered int64
	err := f.db.Pool.QueryRow(ctx, `SELECT count(seq), count(DISTINCT seq), coalesce(min(seq), 0), coalesce(max(seq), 0), count(*) FILTER (WHERE seq IS NULL),
		(SELECT coalesce(sum(to_seq - from_seq + 1), 0)::bigint FROM lf.checkpoints WHERE workspace_id = $1)
		FROM lf.events WHERE workspace_id = $1`, f.ws).Scan(&n, &distinct, &low, &high, &unsealed, &covered)
	if err != nil {
		t.Fatal(err)
	}
	if n != want || distinct != want || low != 1 || high != want || unsealed != 0 || covered != want {
		t.Errorf("sealed %d, distinct %d, seq %d..%d, unsealed %d, covered %d; want %d", n, distinct, low, high, unsealed, covered, want)
	}
	f.clean("sealed chain")
}

func (f *fixture) append(tx pgx.Tx, n int) error {
	_, err := store.Append(ctx, tx, f.ws, "test.event", fmt.Sprintf("led_%d", n), "operator", map[string]int{"n": n})
	return err
}

func TestConcurrentSealersAndWriters(t *testing.T) {
	db := storetest.New(t)
	a, b := newFixture(t, db, signer(t, 1)), newFixture(t, db, signer(t, 1))
	const writers, each = 6, 100
	var wg, sealers sync.WaitGroup
	var sealed atomic.Int64
	done := make(chan struct{})
	for range 4 {
		sealers.Go(func() {
			svc := New(db, signer(t, 1)) // each sealer stands for its own process
			for stop := false; !stop; {
				select {
				case <-done:
					stop = true
				default:
				}
				n, err := svc.Seal(ctx, 7)
				if err != nil {
					t.Error(err)
					return
				}
				sealed.Add(int64(n))
			}
		})
	}
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				f := a
				if (w+i)%3 == 0 {
					f = b
				}
				err := db.InWorkspace(ctx, f.ws, func(tx pgx.Tx) error {
					if err := f.append(tx, i); err != nil {
						return err
					}
					if i%10 == 0 { // hold the transaction open so newer ids commit first
						time.Sleep(3 * time.Millisecond)
					}
					return nil
				})
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	close(done)
	sealers.Wait()
	sealed.Add(int64(a.seal(7)))
	if sealed.Load() != 2*seeded+writers*each {
		t.Errorf("sealers report %d events, want %d", sealed.Load(), 2*seeded+writers*each)
	}
	assertChain(t, a, seeded+writers*each*2/3)
	assertChain(t, b, seeded+writers*each/3)
}

func TestLateCommitIsSealedLater(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	f.seal(0)
	late, err := f.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer late.Rollback(ctx) //nolint:errcheck
	if err := f.append(late, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.db.InWorkspace(ctx, f.ws, func(tx pgx.Tx) error { return f.append(tx, 2) }); err != nil {
		t.Fatal(err)
	}
	if n := f.seal(0); n != 1 {
		t.Fatalf("sealed %d, want only the committed event", n)
	}
	if err := late.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.seal(0); n != 1 {
		t.Fatalf("sealed %d, want the late event", n)
	}
	assertChain(t, f, seeded+2)
}

func TestSealContinuesPastABrokenWorkspace(t *testing.T) {
	db := storetest.New(t)
	bad, good := newFixture(t, db, nil), newFixture(t, db, nil)
	bad.post()
	good.post()
	good.seal(0) // seals every workspace
	bad.post()
	good.post()
	bad.tamper(`UPDATE lf.chain_heads SET hash = '\x00' WHERE workspace_id = $1`, bad.ws)
	n, err := good.svc.Seal(ctx, 0)
	if n != 1 || err == nil || !strings.Contains(err.Error(), bad.ws) {
		t.Errorf("sealed %d, err %v", n, err)
	}
}

func TestTransferReceipts(t *testing.T) {
	db := storetest.New(t)
	key := signer(t, 1)
	f := newFixture(t, db, key)
	tr := f.everyKind()["approved"]
	_, err := f.svc.TransferReceipts(ctx, f.auditor, tr.ID)
	var e *domain.Error
	if !errors.As(err, &e) || e.Code != domain.CodeInvalidState || e.Details["pending"] != 4 {
		t.Fatalf("unsealed: %v", err)
	}
	f.seal(3) // spreads the events over several checkpoints
	receipts, err := f.svc.TransferReceipts(ctx, f.auditor, tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, r := range receipts {
		types = append(types, r.Event.Type)
		file, _ := json.MarshalIndent(r, "", "  ")
		back, err := proof.ParseReceipt(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := proof.VerifyReceipt(back, []ed25519.PublicKey{key.PublicKey()}); err != nil {
			t.Errorf("%s: %v", r.Event.Type, err)
		}
	}
	if got := strings.Join(types, " "); got != "transfer.awaiting_approval approval.requested approval.approved transfer.posted" {
		t.Errorf("receipts for %s", got)
	}

	other := newFixture(t, db, key)
	if _, err := other.svc.TransferReceipts(ctx, other.auditor, tr.ID); !domain.IsCode(err, domain.CodeNotFound) {
		t.Errorf("another workspace: %v", err)
	}
	f.tamper(`UPDATE lf.events SET actor_id = 'x' WHERE id = $1`, receipts[1].Event.ID)
	if _, err := f.svc.TransferReceipts(ctx, f.auditor, tr.ID); !domain.IsCode(err, domain.CodeInvalidState) {
		t.Errorf("a damaged event got a receipt: %v", err)
	}
}

// Payloads that did not come from json.Marshal must survive too.
func TestReceiptForUnusualPayloads(t *testing.T) {
	key := signer(t, 1)
	f := newFixture(t, storetest.New(t), key)
	tr := f.post()
	for i, p := range []string{
		`{ "html" : "<a href='x'>&</a>",  "n": 12345678901234567890123.4500 }`,
		"{\"line\":\"\u2028\u2029\", \"emoji\":\"🚀\",\n\t\"esc\":\"\\u003C\\u00e9\\/\"}",
		`{"id":"x","b":1,"a":2,"a":3,"e":1E+2}`,
	} {
		f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
			VALUES ($1, $2, 'transfer.note', 'transfer', $3, 'x', $4::text::json, now())`, fmt.Sprintf("evt_%026d", i), f.ws, tr.ID, p)
	}
	f.seal(0)
	receipts, err := f.svc.TransferReceipts(ctx, f.auditor, tr.ID)
	if err != nil || len(receipts) != 4 {
		t.Fatalf("%d receipts, %v", len(receipts), err)
	}
	for _, r := range receipts {
		var wire bytes.Buffer
		if err := json.NewEncoder(&wire).Encode(r); err != nil {
			t.Fatal(err)
		}
		back, err := proof.ParseReceipt(wire.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if err := proof.VerifyReceipt(back, []ed25519.PublicKey{key.PublicKey()}); err != nil {
			t.Errorf("%s: %v", r.EventPayload, err)
		}
	}
}

func TestListsStatusAndScopes(t *testing.T) {
	key := signer(t, 1)
	db := storetest.New(t)
	f, other := newFixture(t, db, key), newFixture(t, db, key)
	transfers := f.everyKind()
	other.post()
	st, err := f.svc.Status(ctx, f.auditor)
	if err != nil || st.SealedSeq != 0 || st.Unsealed == 0 || st.OldestUnsealed == nil || st.LastCheckpoint != nil {
		t.Fatalf("before sealing: %+v, %v", st, err)
	}
	total := st.Unsealed
	f.seal(5)
	st, err = f.svc.Status(ctx, f.auditor)
	if err != nil || st.SealedSeq != total || st.Unsealed != 0 || st.LastCheckpoint == nil || st.LastCheckpoint.HeadHash != st.HeadHash ||
		st.SigningKeyID != key.KeyID() || st.PublicKey != proof.EncodePublicKey(key.PublicKey()) {
		t.Fatalf("after sealing: %+v, %v", st, err)
	}

	list := func(filter domain.EventFilter) (events []domain.Event) {
		t.Helper()
		for {
			page, err := f.svc.ListEvents(ctx, f.auditor, filter)
			if err != nil {
				t.Fatal(err)
			}
			events = append(events, page.Data...)
			if filter.Cursor = page.NextCursor; filter.Cursor == "" {
				return events
			}
		}
	}
	all := list(domain.EventFilter{ListOptions: domain.ListOptions{Limit: 3}})
	for i, ev := range all {
		if i > 0 && ev.ID >= all[i-1].ID {
			t.Error("events are not newest first")
		}
	}
	if int64(len(all)) != total {
		t.Errorf("paging returned %d of %d events", len(all), total)
	}
	for _, c := range []struct {
		filter domain.EventFilter
		want   int
	}{
		{domain.EventFilter{Type: "transfer.posted"}, 4},
		{domain.EventFilter{Type: "approval.*"}, 7},
		{domain.EventFilter{Type: "transfer"}, 0},
		{domain.EventFilter{SubjectID: transfers["captured"].ID}, 2},
		{domain.EventFilter{ActorID: f.human.ID()}, 2},
	} {
		if got := list(c.filter); len(got) != c.want {
			t.Errorf("%+v matched %d, want %d", c.filter, len(got), c.want)
		}
	}
	cps, err := f.svc.ListCheckpoints(ctx, f.auditor, domain.ListOptions{Limit: 2})
	if err != nil || len(cps.Data) != 2 || cps.NextCursor == "" {
		t.Fatalf("checkpoints: %+v, %v", cps, err)
	}
	next, err := f.svc.ListCheckpoints(ctx, f.auditor, domain.ListOptions{Limit: 2, Cursor: cps.NextCursor})
	if err != nil || len(next.Data) == 0 || next.Data[0].ToSeq != cps.Data[1].FromSeq-1 {
		t.Errorf("second page: %+v, %v", next, err)
	}
	if _, err := f.svc.ListCheckpoints(ctx, f.auditor, domain.ListOptions{Cursor: "x"}); !domain.IsCode(err, domain.CodeInvalidRequest) {
		t.Errorf("bad cursor: %v", err)
	}

	for name, call := range map[string]func() error{
		"events":      func() error { _, err := f.svc.ListEvents(ctx, f.agent, domain.EventFilter{}); return err },
		"status":      func() error { _, err := f.svc.Status(ctx, f.agent); return err },
		"verify":      func() error { _, err := f.svc.Verify(ctx, f.agent, nil); return err },
		"checkpoints": func() error { _, err := f.svc.ListCheckpoints(ctx, f.agent, domain.ListOptions{}); return err },
		"receipts":    func() error { _, err := f.svc.TransferReceipts(ctx, f.agent, "x"); return err },
	} {
		if err := call(); !domain.IsCode(err, domain.CodeForbidden) {
			t.Errorf("%s without audit:read: %v", name, err)
		}
	}
}

// BenchmarkVerify100k verifies 50,000 posted transfers: 100,000 entries and 50,000 events.
func BenchmarkVerify100k(b *testing.B) {
	f := newFixture(b, storetest.New(b), signer(b, 1))
	const n = 50_000
	const at = `timestamptz '2026-01-01T00:00:00Z'`
	f.tamper(`INSERT INTO lf.accounts (id, workspace_id, ledger_id, asset, name, kind, floor, posted_debits, posted_credits, created_at)
		SELECT 'acc_b' || lpad(i::text, 25, '0'), $1, (SELECT ledger_id FROM lf.accounts WHERE id = $2), 'USD', 'x', 'liability', NULL, $3::int / 1000 * 100, $3::int / 1000 * 100, `+at+`
		FROM generate_series(0, 999) i`, f.ws, f.src, n)
	acc := func(e string) string { return `'acc_b' || lpad(((` + e + `) % 1000)::text, 25, '0')` }
	f.tamper(`INSERT INTO lf.transfers (id, workspace_id, reference, fingerprint, kind, mode, status, initiated_by, effective_at, created_at, settled_at)
		SELECT 'trf_' || lpad(i::text, 26, '0'), $1, 'r' || i, '\x00', 'transfer', 'post', 'posted', $2, `+at+`, `+at+`, `+at+` FROM generate_series(1, $3::int) i`, f.ws, f.human.ID(), n)
	f.tamper(`INSERT INTO lf.transfer_legs (workspace_id, transfer_id, leg_no, source_account_id, destination_account_id, asset, amount, captured)
		SELECT $1, 'trf_' || lpad(i::text, 26, '0'), 0, `+acc("i")+`, `+acc("i+1")+`, 'USD', 100, 100 FROM generate_series(1, $2::int) i`, f.ws, n)
	f.tamper(`INSERT INTO lf.entries (workspace_id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at)
		SELECT $1, transfer_id, 0, CASE s WHEN 'debit' THEN source_account_id ELSE destination_account_id END, 'posted', s, 100, `+at+`
		FROM lf.transfer_legs, unnest(ARRAY['debit','credit']) s WHERE workspace_id = $1`, f.ws)
	f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || substr(t.id, 5), $1, 'transfer.posted', 'transfer', t.id, t.initiated_by,
			json_build_object('id', t.id, 'reference', t.reference, 'kind', t.kind, 'mode', t.mode, 'status', t.status, 'description', t.description, 'effective_at', t.effective_at, 'created_at', t.created_at, 'settled_at', t.settled_at, 'initiated_by', t.initiated_by,
				'legs', json_build_array(json_build_object('source', l.source_account_id, 'destination', l.destination_account_id, 'asset', 'USD', 'amount', '100', 'captured', '100', 'released', '0', 'reversed', '0'))), `+at+`
		FROM lf.transfers t JOIN lf.transfer_legs l ON l.transfer_id = t.id WHERE t.workspace_id = $1`, f.ws)
	f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || substr(id, 5), $1, 'account.created', 'account', id, 'x', json_build_object('id', id, 'ledger_id', ledger_id, 'asset', asset,
			'name', name, 'kind', kind, 'status', status, 'floor', floor::text, 'created_at', created_at), `+at+`
		FROM lf.accounts WHERE workspace_id = $1 AND id LIKE 'acc_b%'`, f.ws)
	start := time.Now()
	sealed := f.seal(1000)
	b.Logf("sealed %d events in %v", sealed, time.Since(start))
	run := func(b *testing.B) {
		for b.Loop() {
			if r := f.clean("benchmark"); r.Entries != 2*n {
				b.Fatalf("%+v", r)
			}
		}
		b.ReportMetric(2*n*float64(b.N)/b.Elapsed().Seconds(), "entries/s")
	}
	// Statistics are missing right after an import, and the query plans must survive that.
	b.Run("without statistics", run)
	if _, err := f.db.Pool.Exec(ctx, `ANALYZE`); err != nil {
		b.Fatal(err)
	}
	b.Run("with statistics", run)
}

// move posts or unholds money on a transfer the way an insider would: the leg, the entries and
// the account counters all agree, and only the event is missing.
func (f *fixture) move(id string, posted, held int64) {
	f.t.Helper()
	f.tamper(`INSERT INTO lf.entries (workspace_id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at)
		SELECT workspace_id, transfer_id, 0, CASE s WHEN 'debit' THEN source_account_id ELSE destination_account_id END, b.k, s, b.v, now()
		FROM lf.transfer_legs, unnest(ARRAY['debit','credit']) s, (VALUES ('posted', $2::numeric), ('held', $3::numeric)) b(k, v)
		WHERE transfer_id = $1 AND b.v <> 0`, id, posted, held)
	f.tamper(`UPDATE lf.transfer_legs SET captured = captured + $2::numeric, released = released - $3::numeric - $2::numeric WHERE transfer_id = $1`, id, posted, held)
	f.tamper(`UPDATE lf.accounts SET posted_debits = posted_debits + $2::numeric, held_debits = held_debits + $3::numeric WHERE id = (SELECT source_account_id FROM lf.transfer_legs WHERE transfer_id = $1)`, id, posted, held)
	f.tamper(`UPDATE lf.accounts SET posted_credits = posted_credits + $2::numeric, held_credits = held_credits + $3::numeric WHERE id = (SELECT destination_account_id FROM lf.transfer_legs WHERE transfer_id = $1)`, id, posted, held)
}

func TestMoneyMovedOnOpenHoldsIsFound(t *testing.T) {
	db := storetest.New(t)
	for _, c := range []struct {
		name, transfer string
		posted, held   int64
		field          string
	}{
		{"second capture without an event", "partial", 60, -60, "captured"},
		{"capture of an untouched hold", "held", 100, -100, "captured"},
		{"hold released", "held", 0, -100, "released"},
		{"waiting transfer released", "waiting", 0, -100, "released"},
	} {
		f := newFixture(t, db, signer(t, 1))
		id := f.everyKind()[c.transfer].ID
		f.seal(4)
		f.clean(c.name)
		f.move(id, c.posted, c.held)
		found := false
		for _, x := range f.verify().Findings {
			found = found || x.Kind == "transfer_event" && x.Subject == id && strings.Contains(x.Message, c.field)
		}
		if !found {
			t.Errorf("%s was not found: %+v", c.name, f.verify().Findings)
		}
	}
}

func TestStrippedSignaturesAreFound(t *testing.T) {
	db := storetest.New(t)
	for name, where := range map[string]string{"all": "true", "the newest": "to_seq = (SELECT seq FROM lf.chain_heads WHERE workspace_id = $1)", "the first": "from_seq = 1"} {
		f := newFixture(t, db, signer(t, 1))
		f.everyKind()
		f.seal(4)
		f.clean(name)
		f.tamper(`UPDATE lf.checkpoints SET signature = NULL, key_id = NULL WHERE workspace_id = $1 AND `+where, f.ws)
		if r := f.verify(); r.OK || r.Findings[0].Kind != "checkpoint_unsigned" {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

// Backdating does not help: only the position in the chain counts.
func TestSigningStartsInTheChain(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	f.seal(0)
	f.svc = New(f.db, signer(t, 1))
	if r := f.verify(); len(r.Findings) != 1 || r.Findings[0].Kind != "checkpoint_unsigned" {
		t.Errorf("a server with a key whose sealer has not run: %+v", r)
	}
	// Nothing happens in the workspace, and still the first run signs its chain.
	if n := f.seal(0); n != 1 {
		t.Errorf("sealed %d events", n)
	}
	if n := f.seal(0); n != 0 {
		t.Errorf("sealed %d events more", n)
	}
	page, err := f.svc.ListEvents(ctx, f.auditor, domain.EventFilter{Type: "audit.signing_started"})
	if err != nil || len(page.Data) != 1 || page.Data[0].SubjectID != f.ws {
		t.Fatalf("%+v, %v", page.Data, err)
	}
	if r := f.clean("signing started"); r.SignedFromSeq != seeded+1 {
		t.Errorf("%+v", r)
	}
	f.post()
	if n := f.seal(0); n != 1 {
		t.Errorf("sealed %d events, want no second announcement", n)
	}
}

func TestStatusIsQuietWhileSealing(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	f.seal(0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if st, err := f.svc.Status(ctx, f.auditor); err != nil || st.SealingStopped != "" {
					t.Errorf("status of an intact chain: %q, %v", st.SealingStopped, err)
					return
				}
			}
		})
	}
	for range 150 {
		f.post()
		f.seal(0)
	}
	close(stop)
	wg.Wait()
}

func TestOneVerificationPerWorkspace(t *testing.T) {
	db := storetest.New(t)
	a, b, c := newFixture(t, db, nil), newFixture(t, db, nil), newFixture(t, db, nil)
	// Holding a lock on a table that Verify reads keeps the first two running.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE lf.entries IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	b.svc, c.svc = a.svc, a.svc
	var wg sync.WaitGroup
	refused := func(f *fixture) bool {
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		_, err := a.svc.Verify(short, f.auditor, nil)
		return domain.IsCode(err, domain.CodeRateLimited)
	}
	for _, f := range []*fixture{a, b} {
		wg.Go(func() {
			if _, err := a.svc.Verify(ctx, f.auditor, nil); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(100 * time.Millisecond)
	if !refused(a) || !refused(c) {
		t.Error("a second verification of a workspace, or a third in the process, was accepted")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	a.clean("afterwards")
	c.clean("afterwards")
}

func TestOrderDoesNotDependOnClocks(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	for _, name := range []string{"first", "second"} {
		err := f.db.InWorkspace(ctx, f.ws, func(tx pgx.Tx) error {
			var payload string
			if err := tx.QueryRow(ctx, `UPDATE lf.accounts SET name = $2 WHERE id = $1 RETURNING json_build_object('id', id, 'ledger_id', ledger_id, 'asset', asset,
				'name', name, 'kind', kind, 'status', status, 'floor', floor::text, 'created_at', created_at)::text`, f.dst, name).Scan(&payload); err != nil {
				return err
			}
			_, err := store.Append(ctx, tx, f.ws, store.EventAccountUpdated, f.dst, "x", json.RawMessage(payload))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The second change came from a server whose clock is behind.
	f.tamper(`UPDATE lf.events SET id = 'evt_00000000000000000000000001' WHERE payload->>'name' = 'second' AND workspace_id = $1`, f.ws)
	f.clean("not sealed")
	f.seal(0)
	f.clean("sealed")
}

func TestStoppedStateIsShared(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db, signer(t, 1))
	f.seal(0)
	// This sealer started after the last event and has never sealed this workspace itself.
	quiet, apiOnly := New(db, signer(t, 1)), New(db, signer(t, 1))
	if _, err := quiet.Seal(ctx, 0); err != nil {
		t.Fatal(err)
	}
	f.tamper(`DELETE FROM lf.checkpoints WHERE workspace_id = $1`, f.ws)
	f.tamper(`DELETE FROM lf.chain_heads WHERE workspace_id = $1`, f.ws)
	f.tamper(`UPDATE lf.events SET seq = NULL, hash = NULL, prev_hash = NULL WHERE workspace_id = $1`, f.ws)
	if n, err := quiet.Seal(ctx, 0); n != 0 || err != nil {
		t.Errorf("sealed %d events over a rewritten chain, %v", n, err)
	}
	stopped := func() string {
		st, err := apiOnly.Status(ctx, f.auditor)
		if err != nil {
			t.Fatal(err)
		}
		return st.SealingStopped
	}
	if !strings.Contains(stopped(), "went back") {
		t.Errorf("a server without workers says %q", stopped())
	}
	for range 2 { // neither starting nor adding a server clears the alarm
		if n, err := New(db, signer(t, 1)).Seal(ctx, 0); n != 0 || err != nil {
			t.Errorf("a new sealer sealed %d, %v", n, err)
		}
	}
	if stopped() == "" {
		t.Error("starting a sealer cleared the alarm")
	}

	if _, err := apiOnly.ResumeSealing(ctx, f.auditor); !domain.IsCode(err, domain.CodeForbidden) {
		t.Errorf("a tenant resumed sealing: %v", err)
	}
	if r := f.verify(); r.OK || r.Findings[len(r.Findings)-1].Kind != "sealing_stopped" {
		t.Errorf("Verify does not mention the stop: %+v", r.Findings)
	}
	r := f.resume()
	if r.RememberedSeq != seeded || len(r.RememberedHash) != 64 || r.CurrentSeq != 0 || !strings.Contains(r.Problem, "went back") {
		t.Errorf("%+v", r)
	}
	if stopped() != "" {
		t.Errorf("after resuming: %q", stopped())
	}
	// The sealers that were running accept it too, each with its own memory.
	if n, err := quiet.Seal(ctx, 0); n != seeded+1 || err != nil {
		t.Errorf("sealed %d, %v", n, err)
	}
	f.post()
	f.seal(0)
	f.clean("resumed")
	if stopped() != "" {
		t.Errorf("stopped again: %q", stopped())
	}
	page, err := f.svc.ListEvents(ctx, f.auditor, domain.EventFilter{Type: "audit.resumed"})
	if err != nil || len(page.Data) != 1 || page.Data[0].ActorID != "operator" || !strings.Contains(string(page.Data[0].Payload), r.RememberedHash) {
		t.Errorf("%+v, %v", page.Data, err)
	}
	// Accepting one change does not accept the next.
	f.tamper(`DELETE FROM lf.checkpoints WHERE workspace_id = $1`, f.ws)
	f.tamper(`DELETE FROM lf.chain_heads WHERE workspace_id = $1`, f.ws)
	f.tamper(`UPDATE lf.events SET seq = NULL, hash = NULL, prev_hash = NULL WHERE workspace_id = $1`, f.ws)
	if n := f.seal(0); n != 0 || stopped() == "" {
		t.Errorf("a second rewrite: sealed %d, stopped %q", n, stopped())
	}
}

// rewind takes the whole chain away, as a rewrite or a restored backup would.
func (f *fixture) rewind() {
	f.t.Helper()
	f.tamper(`DELETE FROM lf.checkpoints WHERE workspace_id = $1`, f.ws)
	f.tamper(`DELETE FROM lf.chain_heads WHERE workspace_id = $1`, f.ws)
	f.tamper(`UPDATE lf.events SET seq = NULL, hash = NULL, prev_hash = NULL WHERE workspace_id = $1`, f.ws)
}

func (f *fixture) stopped() string {
	f.t.Helper()
	st, err := f.svc.Status(ctx, f.auditor)
	if err != nil {
		f.t.Fatal(err)
	}
	return st.SealingStopped
}

func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestResumeAcceptsOnlyTheHeadItNames(t *testing.T) {
	log := captureLog(t)
	f := newFixture(t, storetest.New(t), signer(t, 1))
	f.seal(0)
	f.resume()
	// Changed again before the running sealer saw the resume.
	f.rewind()
	if n := f.seal(0); n != 0 || !strings.Contains(f.stopped(), fmt.Sprintf("from event %d to 0", seeded)) {
		t.Errorf("sealed %d, stopped %q", n, f.stopped())
	}
	if strings.Contains(log.String(), "audit resume accepted") {
		t.Errorf("logged as accepted: %s", log)
	}
	r := f.resume()
	if n := f.seal(0); n == 0 || f.stopped() != "" {
		t.Errorf("sealed %d, stopped %q", n, f.stopped())
	}
	f.post()
	f.seal(0)
	if n := strings.Count(log.String(), "audit resume accepted"); n != 1 || r.CurrentSeq != 0 {
		t.Errorf("logged %d times, %+v: %s", n, r, log)
	}
	f.clean("resumed")
}

func TestUnreadableResumeIsAStop(t *testing.T) {
	for _, payload := range []string{`{}`, `[]`, `{"current_seq":3,"current_hash":"zz"}`, `{"current_seq":-1,"current_hash":"` + strings.Repeat("0", 64) + `"}`,
		`{"current_hash":"` + strings.Repeat("a", 64) + `"}`} {
		f := newFixture(t, storetest.New(t), nil)
		f.seal(0)
		f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
			VALUES ('evt_zz', $1, 'audit.resumed', 'audit', $1, 'system', $2::text::json, now())`, f.ws, payload)
		if n := f.seal(0); n != 0 || !strings.Contains(f.stopped(), "cannot be read") {
			t.Errorf("%s: sealed %d, stopped %q", payload, n, f.stopped())
		}
	}
}

func TestResumeRightAfterARestore(t *testing.T) {
	f := newFixture(t, storetest.New(t), signer(t, 1))
	f.seal(0)
	restore := func() { // to the state after the first seal
		f.tamper(`DELETE FROM lf.checkpoints WHERE workspace_id = $1 AND to_seq > $2`, f.ws, seeded)
		f.tamper(`DELETE FROM lf.events WHERE workspace_id = $1 AND (seq > $2 OR seq IS NULL)`, f.ws, seeded)
		f.tamper(`UPDATE lf.chain_heads SET seq = $2, hash = (SELECT hash FROM lf.events WHERE workspace_id = $1 AND seq = $2) WHERE workspace_id = $1`, f.ws, seeded)
	}
	add := func() {
		if err := f.db.InSystem(ctx, func(tx pgx.Tx) error {
			_, err := store.Append(ctx, tx, f.ws, "test.event", "x", "x", nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	add()
	f.seal(0)
	for i := range 3 { // each restore also loses the resume before it
		restore()
		if i > 0 { // the position of the next event goes back too
			f.tamper(`SELECT setval(pg_get_serial_sequence('lf.events', 'pos'), (SELECT max(pos) FROM lf.events)) WHERE $1 <> ''`, f.ws)
		}
		r := f.resume()
		if r.Problem != "" || r.StoppedAt != nil || r.CurrentSeq != seeded {
			t.Errorf("%+v", r)
		}
		add()
		if n := f.seal(0); n != 2 || f.stopped() != "" {
			t.Errorf("restore %d: sealed %d, stopped %q", i, n, f.stopped())
		}
	}
	if _, err := f.svc.ResumeSealing(ctx, domain.Actor{Operator: true, WorkspaceID: "wsp_none"}); !domain.IsCode(err, domain.CodeNotFound) {
		t.Errorf("an unknown workspace: %v", err)
	}
}

func TestResumeDoesNotDependOnClocks(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	f.seal(0)
	f.rewind()
	f.seal(0)
	f.resume()
	// As if that command had run on a machine whose clock was far ahead.
	f.tamper(`UPDATE lf.events SET id = 'evt_7' || substr(id, 6) WHERE workspace_id = $1 AND type = 'audit.resumed'`, f.ws)
	f.seal(0)
	f.rewind()
	f.seal(0)
	f.resume()
	if n := f.seal(0); n == 0 || f.stopped() != "" {
		t.Errorf("sealed %d, stopped %q", n, f.stopped())
	}
	f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at, pos) OVERRIDING SYSTEM VALUE
		VALUES ('evt_far', $1, 'audit.resumed', 'audit', $1, 'x', '{}', now(), 1000000000)`, f.ws)
	if _, err := f.svc.ResumeSealing(ctx, domain.Actor{Operator: true, WorkspaceID: f.ws}); !domain.IsCode(err, domain.CodeInvalidState) {
		t.Errorf("a resume that no sealer would follow: %v", err)
	}
}

func (f *fixture) resume() domain.SealingResume {
	f.t.Helper()
	r, err := f.svc.ResumeSealing(ctx, domain.Actor{Operator: true, WorkspaceID: f.ws})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func TestOnlyAServerWithTheKeyContinuesASignedChain(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db, signer(t, 1))
	f.seal(0)
	keyless := New(db, nil)
	f.post()
	f.tamper(`UPDATE lf.events SET occurred_at = occurred_at - interval '1 hour' WHERE workspace_id = $1 AND seq IS NULL`, f.ws)
	if n, err := keyless.Seal(ctx, 0); n != 0 || err != nil {
		t.Errorf("a sealer without a key sealed %d, %v", n, err)
	}
	if st, err := keyless.Status(ctx, f.auditor); err != nil || !strings.Contains(st.SealingWaits, "LF_SIGNING_KEY") || st.SealingStopped != "" {
		t.Errorf("%+v, %v", st, err)
	}
	if n := f.seal(0); n != 1 {
		t.Errorf("sealed %d", n)
	}
	if st, err := keyless.Status(ctx, f.auditor); err != nil || st.SealingWaits != "" {
		t.Errorf("%+v, %v", st, err)
	}
	other := newFixture(t, db, nil)
	if n, err := keyless.Seal(ctx, 0); n != seeded || err != nil {
		t.Errorf("sealed %d events of a chain without signatures, %v", n, err)
	}
	other.clean("no key anywhere")
}

func TestSigningIsAnnouncedUntilItWorks(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db, nil)
	f.seal(0)
	keyed := New(db, signer(t, 1))
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('lf_seal:' || $1, 0))`, f.ws); err != nil {
		t.Fatal(err)
	}
	if n, err := keyed.Seal(ctx, 0); n != 0 || err != nil {
		t.Errorf("sealed %d under another sealer's lock, %v", n, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := keyed.Seal(ctx, 0); n != 1 || err != nil {
		t.Errorf("sealed %d, %v", n, err)
	}
	f.svc = keyed
	f.clean("signing started")
}

func TestSignaturesRemovedAfterTheAnnouncement(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	f.seal(0)
	f.svc = New(f.db, signer(t, 1))
	for range 3 {
		f.seal(0)
		f.post()
	}
	f.seal(0)
	f.clean("signed")
	f.tamper(`UPDATE lf.checkpoints SET signature = NULL, key_id = NULL WHERE workspace_id = $1 AND from_seq IN ($2::bigint, $2::bigint + 1)`, f.ws, seeded+1)
	if r := f.verify(); r.OK || r.Findings[0].Kind != "checkpoint_unsigned" {
		t.Errorf("%+v", r)
	}
}

// The time must grow with the number of captures, not with its square.
func TestManyCapturesOfOneHold(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	hold := f.write(spec{held: true, events: []string{"transfer.held"}})
	const n = 8000
	f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || lpad(i::text, 26, '0'), $1, 'transfer.captured', 'transfer', $2, 'x',
			(SELECT payload FROM lf.events WHERE subject_id = $2 LIMIT 1), now() + i * interval '1 microsecond' FROM generate_series(1, $3::int) i`, f.ws, hold.ID, n)
	f.tamper(`INSERT INTO lf.entries (workspace_id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at)
		SELECT $1, $2, 0, $3, 'held', s, a, now() + i * interval '1 microsecond' FROM generate_series(1, $4::int) i, unnest(ARRAY['debit','credit']) s, unnest(ARRAY[1,-1]) a`, f.ws, hold.ID, f.src, n)
	start := time.Now()
	f.verify()
	if took := time.Since(start); took > 6*time.Second { // quadratic code took 12 s; a busy machine takes over 3 s
		t.Errorf("verifying a hold with %d captures took %v", n, took)
	}
}

func TestTenantRoleCannotSeal(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	for _, sql := range []string{
		`UPDATE lf.events SET seq = 1, prev_hash = '\x00', hash = '\x01' WHERE workspace_id = $1 AND seq IS NULL`,
		`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at, seq, prev_hash, hash)
			VALUES ('evt_x', $1, 'x.y', 'x', 'x', 'x', '{}', now(), 1, '\x00', '\x01')`,
	} {
		err := f.db.InWorkspace(ctx, f.ws, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, sql, f.ws); return err })
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("tenant role: %v", err)
		}
	}
}

func TestBacklogDoesNotDelayOthers(t *testing.T) {
	db := storetest.New(t)
	a, b := newFixture(t, db, nil), newFixture(t, db, nil)
	b.seal(0)
	a.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || lpad(i::text, 26, '0'), $1, 'ledger.created', 'ledger', 'l' || i, 'x', '{}', now() FROM generate_series(1, 20000) i`, a.ws)
	done := make(chan struct{})
	go func() { defer close(done); a.svc.Seal(ctx, 100) }() //nolint:errcheck
	waitFor := func(ws string, n int) bool {
		for {
			var got int
			if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM lf.events WHERE workspace_id = $1 AND seq IS NOT NULL`, ws).Scan(&got); err != nil {
				t.Error(err)
				return false
			}
			if got >= n {
				return true
			}
			select {
			case <-done:
				return false
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	waitFor(a.ws, 1)
	b.post()
	if !waitFor(b.ws, 6) {
		t.Error("the call that was busy with a backlog ignored another workspace's new event")
	}
	<-done
}

func TestReceiptsAreLimited(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	many, large := f.post(), f.post()
	insert := func(first, last, size int, id string) {
		f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
			SELECT 'evt_' || lpad(i::text, 26, '0'), $1, 'transfer.captured', 'transfer', $2, 'x', json_build_object('m', repeat('x', $5::int)), now()
			FROM generate_series($3::int, $4::int) i`, f.ws, id, first, last, size)
	}
	insert(1, 1000, 1, many.ID)
	insert(2001, 2010, 1<<20, large.ID)
	f.seal(0)
	for _, id := range []string{many.ID, large.ID} {
		if _, err := f.svc.TransferReceipts(ctx, f.auditor, id); !domain.IsCode(err, domain.CodePayloadTooLarge) || !strings.Contains(err.Error(), "audit export") {
			t.Errorf("err = %v", err)
		}
	}
}

func TestSealerNoticesAChangedHash(t *testing.T) {
	f := newFixture(t, storetest.New(t), signer(t, 1))
	f.post()
	f.seal(0)
	// Another process seals on top of a chain whose last known event was replaced.
	f.tamper(`UPDATE lf.events SET hash = sha256(hash) WHERE workspace_id = $1 AND seq = (SELECT seq FROM lf.chain_heads WHERE workspace_id = $1)`, f.ws)
	f.post()
	if _, err := New(f.db, signer(t, 1)).Seal(ctx, 0); err != nil {
		t.Fatal(err)
	}
	f.post()
	if n := f.seal(0); n != 0 {
		t.Errorf("sealed %d events", n)
	}
	if st, err := f.svc.Status(ctx, f.auditor); err != nil || !strings.Contains(st.SealingStopped, "has changed") {
		t.Errorf("%+v, %v", st, err)
	}
}

func TestDenialsNeedTheirAdmission(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
	adm := domain.Admission{ID: store.NewID(store.PrefixAdmission), PrincipalID: f.agent.ID(), Reference: "r", Decision: domain.DecisionDenied,
		Code: domain.CodePolicyDenied, Details: map[string]any{"limit": "5"}, CreatedAt: store.Now()}
	err := f.db.InWorkspace(ctx, f.ws, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO lf.admissions (id, workspace_id, principal_id, reference, decision, code, details, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
			adm.ID, f.ws, adm.PrincipalID, adm.Reference, adm.Decision, adm.Code, adm.Details, adm.CreatedAt); err != nil {
			return err
		}
		if _, err := store.Append(ctx, tx, f.ws, store.EventPolicyDenied, adm.PrincipalID, adm.PrincipalID, adm); err != nil {
			return err
		}
		operator := domain.Admission{ID: "adm_operator", Decision: domain.DecisionDenied} // has no row
		_, err := store.Append(ctx, tx, f.ws, store.EventPolicyDenied, "operator", "operator", operator)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.clean("one refusal")
	for _, sql := range []string{
		`UPDATE lf.admissions SET details = '{"limit":"9"}' WHERE id = $1`,
		`UPDATE lf.admissions SET details = '{"limit":"5"}', id = 'adm_other' WHERE id = $1`,
		`DELETE FROM lf.admissions WHERE $1 <> '' AND decision = 'denied'`,
	} {
		f.tamper(sql, adm.ID)
		if r := f.verify(); r.OK || r.Findings[0].Kind != "admission_event" || r.Findings[0].Subject != adm.ID {
			t.Errorf("%s: %+v", sql, r.Findings)
		}
	}
}

func TestSwitchingSigningOnDoesNotDelayNewEvents(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db, nil)
	f.tamper(`INSERT INTO lf.workspaces (id, name) SELECT 'wsp_' || i, 'x' FROM generate_series(1, 500) i`)
	f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_x' || i, 'wsp_' || i, 'test.event', 'test', 'x', 'x', '{}', now() FROM generate_series(1, 500) i`)
	f.seal(0)
	keyed := New(db, signer(t, 1))
	done := make(chan error, 1)
	go func() { _, err := keyed.Seal(ctx, 0); done <- err }()
	count := func(where string) (n int) {
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM lf.checkpoints WHERE signature IS NOT NULL AND workspace_id `+where, f.ws).Scan(&n); err != nil {
			t.Error(err)
		}
		return n
	}
	for count("<> $1") == 0 {
		time.Sleep(time.Millisecond)
	}
	f.post()
	for count("= $1") == 0 {
		time.Sleep(time.Millisecond)
	}
	if n := count("<> $1"); n > 400 {
		t.Errorf("%d other workspaces were signed first", n)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := count("<> $1"); n != 500 {
		t.Errorf("%d of 500 quiet workspaces were signed", n)
	}
}

func TestContentionIsUnavailable(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db, nil)
	for _, sql := range []string{
		`CREATE FUNCTION public.busy() RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'busy' USING ERRCODE = '40001'; END $$`,
		`CREATE POLICY busy ON lf.events AS RESTRICTIVE USING (public.busy())`,
	} {
		if _, err := db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	_, err := f.svc.ListEvents(ctx, f.auditor, domain.EventFilter{})
	if e := domain.AsError(err); e.Code != domain.CodeUnavailable || e.Status != 503 {
		t.Errorf("got %d %v", e.Status, err)
	}
}
