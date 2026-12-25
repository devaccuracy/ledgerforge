package audit

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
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
		if r.Pending != 0 || r.Checkpoints != (r.Events+3)/4 || r.Transfers != 13 || r.Accounts != 2 || r.Entries == 0 || r.Anchored {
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
		{"initiator", `UPDATE lf.transfers SET initiated_by = (SELECT decided_by FROM lf.approvals WHERE workspace_id = transfers.workspace_id AND decided_by IS NOT NULL LIMIT 1) WHERE id = $1`, "posted", []string{"transfer_event", "admission"}, ""},
		{"reversed amount", `UPDATE lf.transfer_legs SET reversed = 0 WHERE transfer_id = $1`, "posted", []string{"transfer_reversed"}, ""},
		{"approver", `UPDATE lf.approvals SET decided_by = 'operator' WHERE transfer_id = $1`, "approved", []string{"approval_event"}, "*"},
		{"approval status", `UPDATE lf.approvals SET status = 'approved' WHERE transfer_id = $1`, "waiting", []string{"approval", "approval_event"}, "*"},
		{"approval deleted", `DELETE FROM lf.approvals WHERE transfer_id = $1`, "approved", []string{"transfer_approval", "approval_event"}, ""},
		{"admission decision", `UPDATE lf.admissions SET decision = 'denied' WHERE transfer_id = $1`, "posted", []string{"admission"}, ""},
		{"transfer deleted", `DELETE FROM lf.transfers WHERE id = $1`, "failed", []string{"transfer_missing", "transfer_legs", "admission"}, ""},
		{"event payload", `UPDATE lf.events SET payload = replace(payload::text, '"100"', '"999"')::json WHERE subject_id = $1`, "posted", []string{"event_hash", "transfer_event"}, "event"},
		{"event payload whitespace", `UPDATE lf.events SET payload = (payload::text || ' ')::json WHERE subject_id = $1`, "posted", []string{"event_hash"}, "event"},
		{"event actor", `UPDATE lf.events SET actor_id = 'prn_somebody' WHERE subject_id = $1`, "posted", []string{"event_hash"}, "event"},
		{"event time", `UPDATE lf.events SET occurred_at = occurred_at - interval '1 microsecond' WHERE subject_id = $1`, "posted", []string{"event_hash"}, "event"},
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
			want := map[string]string{"": arg, "event": eventID, "ws": f.ws, "dst": f.dst}[c.subject]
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
	// With the signing key in the attacker's hands, or no key at all, only an anchor helps.
	for name, s := range map[string]*proof.Signer{"unsigned": nil, "stolen key": signer(t, 1)} {
		f := newFixture(t, db, s)
		f.everyKind()
		f.seal(4)
		// The anchor travels through JSON, as an exported file does.
		var anchor []domain.Checkpoint
		file, _ := json.Marshal(f.checkpoints())
		if err := json.Unmarshal(file, &anchor); err != nil {
			t.Fatal(err)
		}
		if r := f.clean("untouched, with an anchor", anchor...); !r.Anchored {
			t.Error("report does not say it was anchored")
		}
		f.post()
		f.seal(4)
		f.clean("grown since the anchor", anchor...)

		f.tamper(`DELETE FROM lf.checkpoints WHERE workspace_id = $1`, f.ws)
		f.tamper(`DELETE FROM lf.chain_heads WHERE workspace_id = $1`, f.ws)
		f.tamper(`UPDATE lf.events SET seq = NULL, hash = NULL, prev_hash = NULL,
			actor_id = CASE WHEN seq = 2 THEN 'prn_scapegoat' ELSE actor_id END WHERE workspace_id = $1`, f.ws)
		f.seal(4)

		f.clean(name + ": rewritten chain without an anchor")
		r := f.verify(anchor...)
		roots := 0
		for _, finding := range r.Findings {
			if finding.Kind == "anchor_mismatch" && strings.HasPrefix(finding.Message, "merkle_root") {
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
	f.clean("signing switched on")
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
	_, err := store.Append(ctx, tx, f.ws, store.EventLedgerCreated, fmt.Sprintf("led_%d", n), "operator", map[string]int{"n": n})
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
	if sealed.Load() != writers*each {
		t.Errorf("sealers report %d events, want %d", sealed.Load(), writers*each)
	}
	assertChain(t, a, writers*each*2/3)
	assertChain(t, b, writers*each/3)
}

func TestLateCommitIsSealedLater(t *testing.T) {
	f := newFixture(t, storetest.New(t), nil)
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
	assertChain(t, f, 2)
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
		{domain.EventFilter{ActorID: f.human.ID()}, 3},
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
	f.tamper(`INSERT INTO lf.accounts (id, workspace_id, ledger_id, asset, name, kind, floor, posted_debits, posted_credits)
		SELECT 'acc_b' || lpad(i::text, 25, '0'), $1, (SELECT ledger_id FROM lf.accounts WHERE id = $2), 'USD', 'x', 'liability', NULL, $3::int / 1000 * 100, $3::int / 1000 * 100
		FROM generate_series(0, 999) i`, f.ws, f.src, n)
	acc := func(e string) string { return `'acc_b' || lpad(((` + e + `) % 1000)::text, 25, '0')` }
	f.tamper(`INSERT INTO lf.transfers (id, workspace_id, reference, fingerprint, kind, mode, status, initiated_by, effective_at)
		SELECT 'trf_' || lpad(i::text, 26, '0'), $1, 'r' || i, '\x00', 'transfer', 'post', 'posted', $2, now() FROM generate_series(1, $3::int) i`, f.ws, f.human.ID(), n)
	f.tamper(`INSERT INTO lf.transfer_legs (workspace_id, transfer_id, leg_no, source_account_id, destination_account_id, asset, amount, captured)
		SELECT $1, 'trf_' || lpad(i::text, 26, '0'), 0, `+acc("i")+`, `+acc("i+1")+`, 'USD', 100, 100 FROM generate_series(1, $2::int) i`, f.ws, n)
	f.tamper(`INSERT INTO lf.entries (workspace_id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at)
		SELECT $1, transfer_id, 0, CASE s WHEN 'debit' THEN source_account_id ELSE destination_account_id END, 'posted', s, 100, now()
		FROM lf.transfer_legs, unnest(ARRAY['debit','credit']) s WHERE workspace_id = $1`, f.ws)
	f.tamper(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || substr(t.id, 5), $1, 'transfer.posted', 'transfer', t.id, t.initiated_by,
			json_build_object('id', t.id, 'reference', t.reference, 'kind', t.kind, 'mode', t.mode, 'status', t.status, 'description', 'monthly invoice', 'initiated_by', t.initiated_by,
				'legs', json_build_array(json_build_object('source', l.source_account_id, 'destination', l.destination_account_id, 'asset', 'USD', 'amount', '100', 'captured', '100', 'released', '0', 'reversed', '0'))), now()
		FROM lf.transfers t JOIN lf.transfer_legs l ON l.transfer_id = t.id WHERE t.workspace_id = $1`, f.ws)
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
