package ledger

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

const eventAssetCreated = "asset.created"

func scanAsset(row pgx.CollectableRow) (domain.Asset, error) {
	var a domain.Asset
	err := row.Scan(&a.Code, &a.Scale, &a.CreatedAt)
	a.CreatedAt = a.CreatedAt.UTC()
	return a, err
}

func (s *Service) PutAsset(ctx context.Context, a domain.Actor, code string, scale int) (asset domain.Asset, err error) {
	if err := a.Require(domain.ScopeLedgerWrite); err != nil {
		return asset, err
	}
	if err := checkAsset(code); err != nil {
		return asset, err
	}
	if scale < 0 || scale > maxScale {
		return asset, domain.Invalid("scale must be between 0 and %d", maxScale)
	}
	err = s.write(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		asset = domain.Asset{Code: code, Scale: scale, CreatedAt: store.Now()}
		tag, err := tx.Exec(ctx, `INSERT INTO lf.assets (workspace_id, code, scale, created_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (workspace_id, code) DO NOTHING`, a.WorkspaceID, code, scale, asset.CreatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			_, err := store.Append(ctx, tx, a.WorkspaceID, eventAssetCreated, code, a.ID(), asset)
			return err
		}
		rows, err := tx.Query(ctx, `SELECT code, scale, created_at FROM lf.assets WHERE workspace_id = $1 AND code = $2`, a.WorkspaceID, code)
		if err != nil {
			return err
		}
		if asset, err = pgx.CollectExactlyOneRow(rows, scanAsset); err != nil {
			return err
		}
		if asset.Scale != scale {
			return domain.E(http.StatusConflict, domain.CodeConflict, "asset %s already has scale %d, which cannot change", code, asset.Scale).
				With("scale", asset.Scale)
		}
		return nil
	})
	if err != nil {
		return domain.Asset{}, err
	}
	return asset, nil
}

func (s *Service) ListAssets(ctx context.Context, a domain.Actor) (assets []domain.Asset, err error) {
	if err := a.Require(domain.ScopeLedgerRead); err != nil {
		return nil, err
	}
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT code, scale, created_at FROM lf.assets WHERE workspace_id = $1 ORDER BY code`, a.WorkspaceID)
		if err != nil {
			return err
		}
		assets, err = pgx.CollectRows(rows, scanAsset)
		return err
	})
	return assets, err
}

const ledgerColumns = `id, name, description, metadata, created_at`

func scanLedger(row pgx.CollectableRow) (domain.Ledger, error) {
	var l domain.Ledger
	err := row.Scan(&l.ID, &l.Name, &l.Description, &l.Metadata, &l.CreatedAt)
	l.CreatedAt = l.CreatedAt.UTC()
	return l, err
}

func (s *Service) CreateLedger(ctx context.Context, a domain.Actor, in domain.CreateLedger) (domain.Ledger, error) {
	if err := a.Require(domain.ScopeLedgerWrite); err != nil {
		return domain.Ledger{}, err
	}
	if err := checkText("name", in.Name, 1, maxName); err != nil {
		return domain.Ledger{}, err
	}
	if err := checkText("description", in.Description, 0, maxDescription); err != nil {
		return domain.Ledger{}, err
	}
	metadata, err := checkMetadata(in.Metadata)
	if err != nil {
		return domain.Ledger{}, err
	}
	l := domain.Ledger{ID: store.NewID(store.PrefixLedger), Name: in.Name, Description: in.Description, Metadata: metadata, CreatedAt: store.Now()}
	err = s.write(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		q := &queue{Tx: tx}
		q.add(`INSERT INTO lf.ledgers (id, workspace_id, name, description, metadata, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			l.ID, a.WorkspaceID, l.Name, l.Description, l.Metadata, l.CreatedAt)
		if _, err := store.Append(ctx, q, a.WorkspaceID, store.EventLedgerCreated, l.ID, a.ID(), l); err != nil {
			return err
		}
		return q.flush(ctx)
	})
	if err != nil {
		return domain.Ledger{}, err
	}
	return l, nil
}

func (s *Service) GetLedger(ctx context.Context, a domain.Actor, id string) (l domain.Ledger, err error) {
	if err := a.Require(domain.ScopeLedgerRead); err != nil {
		return l, err
	}
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+ledgerColumns+` FROM lf.ledgers WHERE workspace_id = $1 AND id = $2`, a.WorkspaceID, id)
		if err != nil {
			return err
		}
		l, err = pgx.CollectExactlyOneRow(rows, scanLedger)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NotFound("ledger", id)
		}
		return err
	})
	return l, err
}

func (s *Service) ListLedgers(ctx context.Context, a domain.Actor, o domain.ListOptions) (page domain.Page[domain.Ledger], err error) {
	if err := a.Require(domain.ScopeLedgerRead); err != nil {
		return page, err
	}
	w := newFilter("workspace_id = ?", a.WorkspaceID)
	w.addIf("id < ?", o.Cursor)
	err = s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) (err error) {
		page, err = queryPage(ctx, tx, `SELECT `+ledgerColumns+` FROM lf.ledgers`, w, "id", o.Size(),
			scanLedger, func(l domain.Ledger) string { return l.ID })
		return err
	})
	return page, err
}
