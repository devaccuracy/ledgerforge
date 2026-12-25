package ledger

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const (
	posted = "posted"
	held   = "held"
	debit  = "debit"
	credit = "credit"
)

// position is the part of an account that decides whether money may move.
type position struct {
	id      string
	asset   string
	scale   int
	status  domain.AccountStatus
	floor   *domain.Amount
	counter domain.Balances
}

type entry struct {
	transferID string
	legNo      int
	account    string
	bucket     string
	side       string
	amount     domain.Amount
	at         time.Time
}

// book is a working copy of some accounts. Counters change only through record, which also
// keeps the entry, so stored counters and entries cannot drift apart.
type book struct {
	accounts map[string]*position
	entries  []entry
}

// loadBook reads accounts. With lock it takes their row locks in ID order, which is the last
// step of the lock order, and the values stay true until commit.
func loadBook(ctx context.Context, tx pgx.Tx, workspaceID string, ids []string, lock bool) (*book, error) {
	sql := `SELECT id, asset, (SELECT scale FROM lf.assets s WHERE s.workspace_id = $1 AND s.code = asset), status, floor, posted_debits, posted_credits, held_debits, held_credits
		FROM lf.accounts WHERE workspace_id = $1 AND id = ANY($2) ORDER BY id`
	if lock {
		sql += ` FOR NO KEY UPDATE`
	}
	rows, err := tx.Query(ctx, sql, workspaceID, ids)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*position, error) {
		var p position
		c := &p.counter
		err := row.Scan(&p.id, &p.asset, &p.scale, &p.status, &p.floor, &c.PostedDebits, &c.PostedCredits, &c.HeldDebits, &c.HeldCredits)
		c.Derive()
		return &p, err
	})
	if err != nil {
		return nil, err
	}
	b := &book{accounts: make(map[string]*position, len(list))}
	for _, p := range list {
		b.accounts[p.id] = p
	}
	for _, id := range ids {
		if b.accounts[id] == nil {
			return nil, domain.NotFound("account", id)
		}
	}
	return b, nil
}

func (b *book) record(e entry) {
	b.entries = append(b.entries, e)
	c := &b.accounts[e.account].counter
	var target *domain.Amount
	switch {
	case e.bucket == posted && e.side == debit:
		target = &c.PostedDebits
	case e.bucket == posted:
		target = &c.PostedCredits
	case e.side == debit:
		target = &c.HeldDebits
	default:
		target = &c.HeldCredits
	}
	*target = target.Add(e.amount)
	c.Derive()
}

// move records both sides of one leg in one bucket, which is what keeps debits equal to credits.
func (b *book) move(transferID string, legNo int, l domain.Leg, bucket string, amount domain.Amount, at time.Time) {
	e := entry{transferID: transferID, legNo: legNo, bucket: bucket, amount: amount, at: at}
	e.account, e.side = l.Source, debit
	b.record(e)
	e.account, e.side = l.Destination, credit
	b.record(e)
}

// debitLegs moves every leg of a new transfer into bucket and enforces floors on the net result.
func (b *book) debitLegs(t *domain.Transfer, legNos []int, bucket string, at time.Time) error {
	for _, l := range t.Legs {
		if err := b.requireOpen(l); err != nil {
			return err
		}
	}
	before := make(map[string]domain.Amount, len(t.Legs))
	for _, l := range t.Legs {
		before[l.Source] = b.accounts[l.Source].counter.Available
	}
	for i, l := range t.Legs {
		b.move(t.ID, legNos[i], l, bucket, l.Amount, at)
	}
	for _, l := range t.Legs {
		p := b.accounts[l.Source]
		if p.floor != nil && p.counter.Available.Cmp(*p.floor) < 0 {
			available := before[p.id]
			return domain.E(http.StatusUnprocessableEntity, domain.CodeInsufficientFunds,
				"account %s has %s available, and this transfer takes %s, which would leave less than its floor of %s", p.id,
				formatAmount(available, p.scale, p.asset), formatAmount(available.Sub(p.counter.Available), p.scale, p.asset),
				formatAmount(*p.floor, p.scale, p.asset)).
				With("account_id", p.id).
				With("available", available.String()).
				With("requested", available.Sub(p.counter.Available).String()).
				With("floor", p.floor.String())
		}
	}
	return nil
}

func (b *book) requireOpen(l domain.Leg) error {
	for _, id := range []string{l.Source, l.Destination} {
		if p := b.accounts[id]; p.status != domain.AccountOpen {
			return accountNotOpen(id, p.status)
		}
	}
	return nil
}

func accountNotOpen(id string, status domain.AccountStatus) error {
	return domain.E(http.StatusConflict, domain.CodeAccountNotOpen, "account %s is %s", id, status).
		With("account_id", id).With("status", status)
}

func accountIDs(transfers ...domain.Transfer) []string {
	var ids []string
	for _, t := range transfers {
		for _, l := range t.Legs {
			ids = append(ids, l.Source, l.Destination)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// queueBook writes the entries and the counters they produced.
func (q *queue) queueBook(workspaceID string, b *book, now time.Time) {
	if len(b.entries) == 0 {
		return
	}
	n := len(b.entries)
	transfers, legs, accounts := make([]string, n), make([]int, n), make([]string, n)
	buckets, sides, amounts, times := make([]string, n), make([]string, n), make([]string, n), make([]time.Time, n)
	changed := map[string]bool{}
	for i, e := range b.entries {
		transfers[i], legs[i], accounts[i] = e.transferID, e.legNo, e.account
		buckets[i], sides[i], amounts[i], times[i] = e.bucket, e.side, e.amount.String(), e.at
		changed[e.account] = true
	}
	q.add(`INSERT INTO lf.entries (workspace_id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at, created_at)
		SELECT $1, u.transfer_id, u.leg_no, u.account_id, u.bucket, u.side, u.amount, u.effective_at, $9
		FROM unnest($2::text[], $3::int[], $4::text[], $5::text[], $6::text[], $7::text[]::numeric[], $8::timestamptz[])
			WITH ORDINALITY AS u(transfer_id, leg_no, account_id, bucket, side, amount, effective_at, n)
		ORDER BY u.n`,
		workspaceID, transfers, legs, accounts, buckets, sides, amounts, times, now)

	var ids, pd, pc, hd, hc []string
	for id := range changed {
		c := b.accounts[id].counter
		ids = append(ids, id)
		pd, pc = append(pd, c.PostedDebits.String()), append(pc, c.PostedCredits.String())
		hd, hc = append(hd, c.HeldDebits.String()), append(hc, c.HeldCredits.String())
	}
	q.add(`UPDATE lf.accounts a SET posted_debits = u.pd, posted_credits = u.pc, held_debits = u.hd, held_credits = u.hc,
			version = a.version + 1, updated_at = $7
		FROM unnest($2::text[], $3::text[]::numeric[], $4::text[]::numeric[], $5::text[]::numeric[], $6::text[]::numeric[])
			AS u(id, pd, pc, hd, hc)
		WHERE a.workspace_id = $1 AND a.id = u.id`,
		workspaceID, ids, pd, pc, hd, hc, now)
}
