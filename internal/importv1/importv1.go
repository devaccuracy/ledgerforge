// Package importv1 copies a LedgerForge v1 database into a v2 workspace.
//
// It reads v1 in one read-only snapshot and writes through the normal v2 ledger service, so
// imported history obeys every v2 rule and is journaled and sealed like any other. It then
// compares every account with v1 and fails if a single counter differs.
//
// Imported: ledgers, balances (as accounts), applied transactions (as posted transfers) and
// the open remainder of inflight transactions (as holds). Not imported, and reported: rejected
// and voided attempts, which moved nothing; API keys, whose secrets cannot be recovered; and
// identities, which v2 leaves to the application (their IDs are kept in account metadata).
//
// Running it again after an interruption continues where it stopped.
package importv1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const batchSize = 200

// Report is what the import did, for the operator to keep.
type Report struct {
	Ledgers         int            `json:"ledgers"`
	Accounts        int            `json:"accounts"`
	Posted          int            `json:"posted_transfers"`
	Holds           int            `json:"open_holds"`
	Skipped         map[string]int `json:"skipped_rows"`
	Unbounded       []string       `json:"unbounded_accounts"`
	KeysNotImported int            `json:"api_keys_not_imported"`
	Verified        int            `json:"accounts_matching_v1"`
}

type balance struct {
	id, ledger, currency, indicator, identity string
	credit, debit, heldCredit, heldDebit      string
	metadata                                  domain.Metadata
}

type row struct {
	id, parent, source, destination, reference, description, currency, status string
	amount, precision                                                         *string
	effective, created                                                        time.Time
	metadata                                                                  domain.Metadata
}

type importer struct {
	src    pgx.Tx
	dst    domain.LedgerService
	actor  domain.Actor
	log    func(format string, args ...any)
	report Report

	balances []balance
	rows     []row
	byID     map[string]*row
	scale    map[string]int
	account  map[string]string // v1 balance ID -> v2 account ID
	bounded  map[string]bool   // v1 balance ID -> its account already has a floor
}

// Run imports src into the actor's workspace. The actor needs a principal, which becomes the
// initiator of the imported transfers, with ledger and transfer read and write scopes.
func Run(ctx context.Context, src *pgx.Conn, dst domain.LedgerService, actor domain.Actor, log func(string, ...any)) (Report, error) {
	if actor.Principal.ID == "" || actor.WorkspaceID == "" {
		return Report{}, errors.New("importing needs a principal and a workspace")
	}
	tx, err := src.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Report{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	im := &importer{
		src: tx, dst: dst, actor: actor, log: log,
		report: Report{Skipped: map[string]int{}, Unbounded: []string{}},
		byID:   map[string]*row{}, scale: map[string]int{}, account: map[string]string{}, bounded: map[string]bool{},
	}
	for _, step := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"read v1", im.read},
		{"check v1 is drained", im.checkDrained},
		{"work out asset scales", im.assets},
		{"create ledgers and accounts", im.accounts},
		{"replay history", im.replay},
		{"compare every account with v1", im.verify},
		{"set account floors", im.floors},
	} {
		log("%s", step.name)
		if err := step.run(ctx); err != nil {
			return im.report, fmt.Errorf("%s: %w", step.name, err)
		}
	}
	return im.report, nil
}

func (im *importer) read(ctx context.Context) error {
	rows, err := im.src.Query(ctx, `SELECT balance_id, ledger_id, currency, coalesce(indicator, ''), coalesce(identity_id, ''),
		coalesce(credit_balance, 0)::text, coalesce(debit_balance, 0)::text,
		coalesce(inflight_credit_balance, 0)::text, coalesce(inflight_debit_balance, 0)::text, coalesce(meta_data, '{}')
		FROM ledgerforge.balances ORDER BY id`)
	if err != nil {
		return err
	}
	im.balances, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (b balance, err error) {
		err = r.Scan(&b.id, &b.ledger, &b.currency, &b.indicator, &b.identity, &b.credit, &b.debit, &b.heldCredit, &b.heldDebit, &b.metadata)
		return b, err
	})
	if err != nil {
		return err
	}
	rows, err = im.src.Query(ctx, `SELECT transaction_id, coalesce(parent_transaction, ''), coalesce(source, ''), coalesce(destination, ''),
		reference, coalesce(description, ''), coalesce(currency, ''), status, precise_amount::text, precision::text,
		coalesce(effective_date, created_at), created_at, coalesce(meta_data, '{}')
		FROM ledgerforge.transactions ORDER BY id`)
	if err != nil {
		return err
	}
	im.rows, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (t row, err error) {
		err = r.Scan(&t.id, &t.parent, &t.source, &t.destination, &t.reference, &t.description, &t.currency, &t.status,
			&t.amount, &t.precision, &t.effective, &t.created, &t.metadata)
		return t, err
	})
	if err != nil {
		return err
	}
	for i := range im.rows {
		im.byID[im.rows[i].id] = &im.rows[i]
	}
	return im.src.QueryRow(ctx, `SELECT count(*) FROM ledgerforge.api_keys WHERE NOT is_revoked`).Scan(&im.report.KeysNotImported)
}

// checkDrained refuses accepted work that v1 has not finished: importing it either way would
// be a guess about money.
func (im *importer) checkDrained(context.Context) error {
	finished := map[string]bool{}
	for _, t := range im.rows {
		if t.parent != "" {
			finished[t.parent] = true
		}
	}
	var open []string
	for _, t := range im.rows {
		if (t.status == "QUEUED" || t.status == "SCHEDULED") && !finished[t.id] {
			open = append(open, t.id+" ("+t.status+")")
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("%d transactions are still queued or scheduled, starting with %s: stop new traffic, let the v1 workers finish or cancel them, then import again",
			len(open), strings.Join(open[:min(5, len(open))], ", "))
	}
	return nil
}

// assets turns v1's precision multipliers (100) into v2 scales (2). V1 allowed a different
// precision per transaction; v2 has one per asset, so mixed precisions cannot be merged.
func (im *importer) assets(ctx context.Context) error {
	seen := map[string]string{}
	for _, t := range im.rows {
		if t.status != "APPLIED" && t.status != "INFLIGHT" {
			continue
		}
		if t.amount == nil || t.precision == nil {
			return fmt.Errorf("transaction %s has no exact amount or precision; run `ledgerforge verify` in v1 first", t.id)
		}
		if p, ok := seen[t.currency]; ok && p != *t.precision {
			return fmt.Errorf("%s is used with precisions %s and %s (transaction %s), so its balances mix units", t.currency, p, *t.precision, t.id)
		}
		seen[t.currency] = *t.precision
	}
	for _, b := range im.balances {
		if _, ok := seen[b.currency]; !ok {
			seen[b.currency] = "100" // no transactions, so nothing depends on it
		}
	}
	for code, p := range seen {
		zeros := len(p) - 1
		if p != "1"+strings.Repeat("0", zeros) {
			return fmt.Errorf("%s uses precision %s, which is not a power of ten", code, p)
		}
		if _, err := im.dst.PutAsset(ctx, im.actor, code, zeros); err != nil {
			return fmt.Errorf("asset %s: %w", code, err)
		}
		im.scale[code] = zeros
	}
	return nil
}

func (im *importer) accounts(ctx context.Context) error {
	ledgers := map[string]string{}
	for cursor := ""; ; {
		page, err := im.dst.ListLedgers(ctx, im.actor, domain.ListOptions{Limit: 200, Cursor: cursor})
		if err != nil {
			return err
		}
		for _, l := range page.Data {
			if id, ok := l.Metadata["v1_ledger_id"].(string); ok {
				ledgers[id] = l.ID
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	rows, err := im.src.Query(ctx, `SELECT ledger_id, name, coalesce(meta_data, '{}') FROM ledgerforge.ledgers ORDER BY id`)
	if err != nil {
		return err
	}
	type v1Ledger struct {
		ID, Name string
		Metadata domain.Metadata
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[v1Ledger])
	if err != nil {
		return err
	}
	for _, l := range list {
		im.report.Ledgers++
		if ledgers[l.ID] != "" {
			continue
		}
		created, err := im.dst.CreateLedger(ctx, im.actor, domain.CreateLedger{Name: l.Name, Metadata: with(l.Metadata, "v1_ledger_id", l.ID)})
		if err != nil {
			return fmt.Errorf("ledger %s: %w", l.ID, err)
		}
		ledgers[l.ID] = created.ID
	}
	for _, b := range im.balances {
		im.report.Accounts++
		// The code makes a second run find the account the first run created.
		code := "v1:" + b.id
		acc, err := im.dst.GetAccount(ctx, im.actor, "@"+code)
		if domain.IsCode(err, domain.CodeNotFound) {
			name := b.indicator
			if name == "" {
				name = b.id
			}
			md := with(b.metadata, "v1_balance_id", b.id)
			if b.identity != "" {
				md["v1_identity_id"] = b.identity
			}
			acc, err = im.dst.CreateAccount(ctx, im.actor, domain.CreateAccount{
				LedgerID: ledgers[b.ledger], Asset: b.currency, Name: name, Code: code, Unbounded: true, Metadata: md,
			})
		}
		if err != nil {
			return fmt.Errorf("balance %s: %w", b.id, err)
		}
		im.account[b.id] = acc.ID
	}
	return nil
}

func (im *importer) replay(ctx context.Context) error {
	finished := map[string]*big.Int{} // hold ID -> captured plus voided
	var posted, holds []domain.CreateTransfer
	for i := range im.rows {
		t := &im.rows[i]
		parent := im.byID[t.parent]
		if parent != nil && parent.status == "INFLIGHT" && (t.status == "APPLIED" || t.status == "VOID") {
			n, ok := integer(t.amount)
			if !ok {
				return fmt.Errorf("transaction %s has no exact amount", t.id)
			}
			if finished[parent.id] == nil {
				finished[parent.id] = new(big.Int)
			}
			finished[parent.id].Add(finished[parent.id], n)
		}
		if t.status != "APPLIED" {
			if t.status != "INFLIGHT" {
				im.report.Skipped[strings.ToLower(t.status)]++
			}
			continue
		}
		in, err := im.transfer(t, *t.amount)
		if err != nil {
			return err
		}
		posted = append(posted, in)
	}
	for i := range im.rows {
		t := &im.rows[i]
		if t.status != "INFLIGHT" {
			continue
		}
		left, ok := integer(t.amount)
		if !ok {
			return fmt.Errorf("transaction %s has no exact amount", t.id)
		}
		if done := finished[t.id]; done != nil {
			left.Sub(left, done)
		}
		switch left.Sign() {
		case -1:
			return fmt.Errorf("hold %s was captured or voided for more than its amount", t.id)
		case 0:
			im.report.Skipped["finished hold"]++
			continue
		}
		in, err := im.transfer(t, left.String())
		if err != nil {
			return err
		}
		in.Mode = domain.ModeHold
		holds = append(holds, in)
	}
	im.report.Posted, im.report.Holds = len(posted), len(holds)
	for part := range slices.Chunk(append(posted, holds...), batchSize) {
		if err := im.write(ctx, part); err != nil {
			return err
		}
	}
	return nil
}

// write sends a batch. When part of it exists from an earlier run, it falls back to single
// transfers, which are idempotent by reference.
func (im *importer) write(ctx context.Context, part []domain.CreateTransfer) error {
	if _, err := im.dst.GetTransfer(ctx, im.actor, "ref:"+part[0].Reference); domain.IsCode(err, domain.CodeNotFound) {
		if _, err := im.dst.CreateBatch(ctx, im.actor, part); err != nil {
			return fmt.Errorf("batch starting at reference %q: %w", part[0].Reference, err)
		}
		return nil
	} else if err != nil {
		return err
	}
	for _, in := range part {
		if _, _, err := im.dst.CreateTransfer(ctx, im.actor, in); err != nil {
			return fmt.Errorf("reference %q: %w", in.Reference, err)
		}
	}
	return nil
}

func (im *importer) transfer(t *row, amount string) (domain.CreateTransfer, error) {
	n, err := domain.ParseAmount(amount)
	if err != nil {
		return domain.CreateTransfer{}, fmt.Errorf("transaction %s: %w", t.id, err)
	}
	source, destination := im.account[t.source], im.account[t.destination]
	if source == "" || destination == "" {
		return domain.CreateTransfer{}, fmt.Errorf("transaction %s refers to a balance that does not exist", t.id)
	}
	reference, origin := t.reference, map[string]any{"transaction_id": t.id, "created_at": t.created.UTC().Format(time.RFC3339Nano)}
	if parent := im.byID[t.parent]; parent != nil {
		origin["parent_transaction"] = parent.id
		if parent.status == "QUEUED" || parent.status == "SCHEDULED" {
			// The caller's own reference is on the queued row; keep it, so an old reference
			// can never be used to pay twice in v2.
			reference = parent.reference
		}
	}
	effective := t.effective.UTC()
	return domain.CreateTransfer{
		Reference: reference, Description: t.description, Mode: domain.ModePost,
		Legs:        []domain.LegInput{{Source: source, Destination: destination, Asset: t.currency, Amount: n}},
		EffectiveAt: &effective, Metadata: with(customerMetadata(t.metadata), "v1", origin),
	}, nil
}

func (im *importer) verify(ctx context.Context) error {
	var wrong []string
	for _, b := range im.balances {
		acc, err := im.dst.GetAccount(ctx, im.actor, im.account[b.id])
		if err != nil {
			return err
		}
		im.bounded[b.id] = acc.Floor != nil
		got := acc.Balances
		for _, c := range []struct{ name, v1, v2 string }{
			{"credits", b.credit, got.PostedCredits.String()}, {"debits", b.debit, got.PostedDebits.String()},
			{"held credits", b.heldCredit, got.HeldCredits.String()}, {"held debits", b.heldDebit, got.HeldDebits.String()},
		} {
			if want, ok := integer(&c.v1); !ok || want.String() != c.v2 {
				wrong = append(wrong, fmt.Sprintf("%s %s: v1 has %s, v2 has %s", b.id, c.name, c.v1, c.v2))
			}
		}
		im.report.Verified++
	}
	if len(wrong) > 0 {
		im.report.Verified = 0
		return fmt.Errorf("%d counters differ, so do not use this workspace: %s", len(wrong), strings.Join(wrong[:min(10, len(wrong))], "; "))
	}
	return nil
}

// floors gives an account v2's default floor of zero, unless v1 let it go below zero or it is
// one of v1's external "@" balances. V1 had no per-account limit to copy.
func (im *importer) floors(ctx context.Context) error {
	running, dipped := map[string]*big.Int{}, map[string]bool{}
	at := func(id string) *big.Int {
		if running[id] == nil {
			running[id] = new(big.Int)
		}
		return running[id]
	}
	for _, t := range im.rows {
		if t.status != "APPLIED" {
			continue
		}
		n, _ := integer(t.amount)
		at(t.source).Sub(at(t.source), n)
		at(t.destination).Add(at(t.destination), n)
		if at(t.source).Sign() < 0 {
			dipped[t.source] = true
		}
	}
	zero := domain.NewAmount(0)
	for _, b := range im.balances {
		held, _ := integer(&b.heldDebit)
		if dipped[b.id] || strings.HasPrefix(b.indicator, "@") || new(big.Int).Sub(at(b.id), held).Sign() < 0 {
			im.report.Unbounded = append(im.report.Unbounded, im.account[b.id])
			continue
		}
		if im.bounded[b.id] {
			continue // set by an earlier run, and perhaps changed by a person since
		}
		if _, err := im.dst.UpdateAccount(ctx, im.actor, im.account[b.id], domain.UpdateAccount{Floor: &zero}); err != nil {
			return fmt.Errorf("balance %s: %w", b.id, err)
		}
	}
	return nil
}

func integer(s *string) (*big.Int, bool) {
	if s == nil {
		return nil, false
	}
	whole, fraction, _ := strings.Cut(*s, ".")
	if strings.Trim(fraction, "0") != "" {
		return nil, false
	}
	return new(big.Int).SetString(whole, 10)
}

func with(md domain.Metadata, key string, value any) domain.Metadata {
	out := domain.Metadata{}
	for k, v := range md {
		out[k] = v
	}
	out[key] = value
	return out
}

// customerMetadata drops the keys v1's engine wrote for itself.
func customerMetadata(md domain.Metadata) domain.Metadata {
	out := domain.Metadata{}
	for k, v := range md {
		switch {
		case k == "inflight", k == "queue_lane", k == "queue_pair_key", k == "QUEUED_PARENT_TRANSACTION",
			strings.HasPrefix(k, "policy_"), strings.HasPrefix(k, "recovery_"):
		default:
			out[k] = v
		}
	}
	return out
}

// String renders the report for a terminal.
func (r Report) String() string {
	b, _ := json.MarshalIndent(r, "", "  ")
	return string(b)
}
