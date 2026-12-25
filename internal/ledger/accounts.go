package ledger

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const accountColumns = `id, ledger_id, asset, name, COALESCE(code, ''), kind, status, floor,
	posted_debits, posted_credits, held_debits, held_credits, version, metadata, created_at, updated_at`

func scanAccount(row pgx.CollectableRow) (domain.Account, error) {
	var a domain.Account
	b := &a.Balances
	err := row.Scan(&a.ID, &a.LedgerID, &a.Asset, &a.Name, &a.Code, &a.Kind, &a.Status, &a.Floor,
		&b.PostedDebits, &b.PostedCredits, &b.HeldDebits, &b.HeldCredits, &a.Version, &a.Metadata, &a.CreatedAt, &a.UpdatedAt)
	b.Derive()
	a.CreatedAt, a.UpdatedAt = a.CreatedAt.UTC(), a.UpdatedAt.UTC()
	return a, err
}

// findAccount loads one account by ID or "@code". suffix may add a locking clause.
func findAccount(ctx context.Context, tx pgx.Tx, workspaceID, idOrCode, suffix string) (domain.Account, error) {
	column, value := "id", idOrCode
	if code, ok := strings.CutPrefix(idOrCode, "@"); ok {
		column, value = "code", code
	}
	rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM lf.accounts WHERE workspace_id = $1 AND `+column+` = $2 `+suffix, workspaceID, value)
	if err != nil {
		return domain.Account{}, err
	}
	a, err := pgx.CollectExactlyOneRow(rows, scanAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, domain.NotFound("account", idOrCode)
	}
	return a, err
}

func (s *Service) CreateAccount(ctx context.Context, a domain.Actor, in domain.CreateAccount) (domain.Account, error) {
	acc, err := newAccount(a, in)
	if err != nil {
		return domain.Account{}, err
	}
	err = s.write(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		q := &queue{Tx: tx}
		q.add(`INSERT INTO lf.accounts (id, workspace_id, ledger_id, asset, name, code, kind, floor, metadata, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8, $9, $10, $10)`,
			acc.ID, a.WorkspaceID, acc.LedgerID, acc.Asset, acc.Name, acc.Code, acc.Kind, acc.Floor, acc.Metadata, acc.CreatedAt)
		if _, err := store.Append(ctx, q, a.WorkspaceID, store.EventAccountCreated, acc.ID, a.ID(), acc); err != nil {
			return err
		}
		return q.flush(ctx)
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.ConstraintName {
		case "accounts_workspace_id_code_key":
			err = domain.E(http.StatusConflict, domain.CodeConflict, "an account with code %s already exists", acc.Code).With("code", acc.Code)
		case "accounts_workspace_id_ledger_id_fkey":
			err = domain.NotFound("ledger", acc.LedgerID)
		case "accounts_workspace_id_asset_fkey":
			err = domain.NotFound("asset", acc.Asset)
		}
	}
	if err != nil {
		return domain.Account{}, err
	}
	return acc, nil
}

func newAccount(a domain.Actor, in domain.CreateAccount) (domain.Account, error) {
	fail := func(err error) (domain.Account, error) { return domain.Account{}, err }
	if err := a.Require(domain.ScopeLedgerWrite); err != nil {
		return fail(err)
	}
	if in.LedgerID == "" {
		return fail(domain.Invalid("ledger_id is required"))
	}
	if err := checkAsset(in.Asset); err != nil {
		return fail(err)
	}
	if err := checkText("name", in.Name, 1, maxName); err != nil {
		return fail(err)
	}
	if err := checkAccountCode(in.Code); err != nil {
		return fail(err)
	}
	switch in.Kind {
	case "":
		in.Kind = domain.KindLiability
	case domain.KindAsset, domain.KindLiability, domain.KindEquity, domain.KindRevenue, domain.KindExpense:
	default:
		return fail(domain.Invalid("kind %q must be asset, liability, equity, revenue or expense", in.Kind))
	}
	switch {
	case in.Unbounded && in.Floor != nil:
		return fail(domain.Invalid("set either floor or unbounded, not both"))
	case in.Floor != nil:
		if err := checkDigits("floor", *in.Floor); err != nil {
			return fail(err)
		}
	case !in.Unbounded:
		in.Floor = new(domain.NewAmount(0))
	}
	metadata, err := checkMetadata(in.Metadata)
	if err != nil {
		return fail(err)
	}
	now := store.Now()
	return domain.Account{
		ID: store.NewID(store.PrefixAccount), LedgerID: in.LedgerID, Asset: in.Asset, Name: in.Name, Code: in.Code,
		Kind: in.Kind, Status: domain.AccountOpen, Floor: in.Floor, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
	}, nil
}

func (s *Service) GetAccount(ctx context.Context, a domain.Actor, idOrCode string) (acc domain.Account, err error) {
	if err := a.Require(domain.ScopeLedgerRead); err != nil {
		return acc, err
	}
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) (err error) {
		acc, err = findAccount(ctx, tx, a.WorkspaceID, idOrCode, "")
		return err
	})
	return acc, err
}

func (s *Service) ListAccounts(ctx context.Context, a domain.Actor, f domain.AccountFilter) (page domain.Page[domain.Account], err error) {
	if err := a.Require(domain.ScopeLedgerRead); err != nil {
		return page, err
	}
	w := newFilter("workspace_id = ?", a.WorkspaceID)
	w.addIf("ledger_id = ?", f.LedgerID)
	w.addIf("asset = ?", f.Asset)
	w.addIf("code = ?", strings.TrimPrefix(f.Code, "@"))
	w.addIf("strpos(lower(name || ' ' || COALESCE(code, '') || ' ' || id), lower(?)) > 0", f.Search)
	w.addIf("id < ?", f.Cursor)
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) (err error) {
		page, err = queryPage(ctx, tx, `SELECT `+accountColumns+` FROM lf.accounts`, w, "id", f.Size(),
			scanAccount, func(a domain.Account) string { return a.ID })
		return err
	})
	return page, err
}

func (s *Service) UpdateAccount(ctx context.Context, a domain.Actor, id string, in domain.UpdateAccount) (acc domain.Account, err error) {
	if err := a.Require(domain.ScopeLedgerWrite); err != nil {
		return acc, err
	}
	if in.Name != nil {
		if err := checkText("name", *in.Name, 1, maxName); err != nil {
			return acc, err
		}
	}
	if in.Floor != nil {
		if in.Unbounded != nil && *in.Unbounded {
			return acc, domain.Invalid("set either floor or unbounded, not both")
		}
		if err := checkDigits("floor", *in.Floor); err != nil {
			return acc, err
		}
	}
	if in.Name == nil && in.Status == nil && in.Floor == nil && in.Unbounded == nil && len(in.Metadata) == 0 {
		return acc, domain.Invalid("nothing to change")
	}
	err = s.write(ctx, a.WorkspaceID, func(tx pgx.Tx) (err error) {
		acc, err = findAccount(ctx, tx, a.WorkspaceID, id, "FOR NO KEY UPDATE")
		if err != nil {
			return err
		}
		if err := applyUpdate(&acc, in); err != nil {
			return err
		}
		acc.UpdatedAt = store.Now()
		q := &queue{Tx: tx}
		q.add(`UPDATE lf.accounts SET name = $3, status = $4, floor = $5, metadata = $6, updated_at = $7
			WHERE workspace_id = $1 AND id = $2`,
			a.WorkspaceID, acc.ID, acc.Name, acc.Status, acc.Floor, acc.Metadata, acc.UpdatedAt)
		if _, err := store.Append(ctx, q, a.WorkspaceID, store.EventAccountUpdated, acc.ID, a.ID(), acc); err != nil {
			return err
		}
		return q.flush(ctx)
	})
	if err != nil {
		return domain.Account{}, err
	}
	return acc, nil
}

func applyUpdate(acc *domain.Account, in domain.UpdateAccount) error {
	if in.Name != nil {
		acc.Name = *in.Name
	}
	switch {
	case in.Floor != nil:
		acc.Floor = in.Floor
	case in.Unbounded != nil && *in.Unbounded:
		acc.Floor = nil
	case in.Unbounded != nil && acc.Floor == nil:
		acc.Floor = new(domain.NewAmount(0))
	}
	for k, v := range in.Metadata {
		if v == nil {
			delete(acc.Metadata, k)
		} else {
			acc.Metadata[k] = v
		}
	}
	if _, err := checkMetadata(acc.Metadata); err != nil {
		return err
	}
	if in.Status == nil || *in.Status == acc.Status {
		return nil
	}
	if acc.Status == domain.AccountClosed {
		return domain.E(http.StatusConflict, domain.CodeInvalidState, "account %s is closed and cannot be reopened", acc.ID)
	}
	switch b := acc.Balances; *in.Status {
	case domain.AccountOpen, domain.AccountFrozen:
	case domain.AccountClosed:
		if !b.Balance.IsZero() || !b.HeldDebits.IsZero() || !b.HeldCredits.IsZero() {
			return domain.E(http.StatusConflict, domain.CodeInvalidState, "account %s still has a balance or held funds", acc.ID).
				With("balance", b.Balance.String()).
				With("held_debits", b.HeldDebits.String()).
				With("held_credits", b.HeldCredits.String())
		}
	default:
		return domain.Invalid("status %q must be open, frozen or closed", *in.Status)
	}
	acc.Status = *in.Status
	return nil
}

func (s *Service) BalancesAt(ctx context.Context, a domain.Actor, id string, at time.Time) (b domain.Balances, err error) {
	if err := a.Require(domain.ScopeLedgerRead); err != nil {
		return b, err
	}
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		acc, err := findAccount(ctx, tx, a.WorkspaceID, id, "")
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT COALESCE(sum(amount) FILTER (WHERE side = 'debit'), 0),
				COALESCE(sum(amount) FILTER (WHERE side = 'credit'), 0)
			FROM lf.entries WHERE workspace_id = $1 AND account_id = $2 AND bucket = 'posted' AND effective_at <= $3`,
			a.WorkspaceID, acc.ID, at).Scan(&b.PostedDebits, &b.PostedCredits)
	})
	b.Derive()
	return b, err
}

func (s *Service) ListEntries(ctx context.Context, a domain.Actor, accountID string, o domain.ListOptions) (page domain.Page[domain.Entry], err error) {
	if err := a.Require(domain.ScopeLedgerRead); err != nil {
		return page, err
	}
	var before int64
	if o.Cursor != "" {
		if before, err = strconv.ParseInt(o.Cursor, 10, 64); err != nil {
			return page, domain.Invalid("cursor is not valid")
		}
	}
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		acc, err := findAccount(ctx, tx, a.WorkspaceID, accountID, "")
		if err != nil {
			return err
		}
		w := newFilter("workspace_id = ?", a.WorkspaceID)
		w.add("account_id = ?", acc.ID)
		if o.Cursor != "" {
			w.add("id < ?", before)
		}
		page, err = queryPage(ctx, tx,
			`SELECT id, transfer_id, leg_no, account_id, bucket, side, amount, effective_at, created_at FROM lf.entries`,
			w, "id", o.Size(), scanEntry, func(e domain.Entry) string { return strconv.FormatInt(e.ID, 10) })
		return err
	})
	return page, err
}

func scanEntry(row pgx.CollectableRow) (domain.Entry, error) {
	var e domain.Entry
	err := row.Scan(&e.ID, &e.TransferID, &e.LegNo, &e.AccountID, &e.Bucket, &e.Side, &e.Amount, &e.EffectiveAt, &e.CreatedAt)
	e.EffectiveAt, e.CreatedAt = e.EffectiveAt.UTC(), e.CreatedAt.UTC()
	return e, err
}
