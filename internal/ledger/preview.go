package ledger

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// PreviewTransfer returns malformed requests and unknown accounts as errors, exactly like
// CreateTransfer. Refusals that depend on state or policy are reported inside the preview.
func (s *Service) PreviewTransfer(ctx context.Context, a domain.Actor, in domain.CreateTransfer) (domain.Preview, error) {
	if err := requireMover(a); err != nil {
		return domain.Preview{}, err
	}
	in, err := normalize(in)
	if err != nil {
		return domain.Preview{}, err
	}
	return s.previewWith(ctx, a, func(tx pgx.Tx, now time.Time) (*draft, *storedTransfer, error) {
		found, err := lookup(ctx, tx, a.WorkspaceID, []domain.CreateTransfer{in})
		if err != nil {
			return nil, nil, err
		}
		d, err := found.draft(a, in, now)
		if err != nil {
			return nil, nil, err
		}
		if prior, ok := found.transfers[in.Reference]; ok {
			return d, &prior, nil
		}
		return d, nil, checkClock(in, now)
	})
}

func (s *Service) PreviewReversal(ctx context.Context, a domain.Actor, id string, in domain.ReverseTransfer) (domain.Preview, error) {
	if err := requireMover(a); err != nil {
		return domain.Preview{}, err
	}
	in, err := normalizeReversal(in)
	if err != nil {
		return domain.Preview{}, err
	}
	// CheckRelease takes locks, which the read-only preview cannot. Its answer still holds
	// there, because the initiator of a transfer never changes.
	err = s.write(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		original, err := readTransfer(ctx, tx, a.WorkspaceID, id)
		if err != nil {
			return err
		}
		return refuse(settleRequest(original, a, store.Now()), s.admitter.CheckRelease(ctx, tx, original, a))
	})
	if r, ok := errors.AsType[*refusal](err); ok {
		e := r.denial
		return domain.Preview{Error: e, Effects: []domain.AccountEffect{},
			Policy: domain.PolicyOutcome{Decision: domain.DecisionDenied, Code: e.Code, Message: e.Message, Details: e.Details}}, nil
	}
	if err != nil {
		return domain.Preview{}, err
	}
	return s.previewWith(ctx, a, func(tx pgx.Tx, now time.Time) (*draft, *storedTransfer, error) {
		original, err := readTransfer(ctx, tx, a.WorkspaceID, id)
		if err != nil {
			return nil, nil, err
		}
		d := reversalDraft(a, original, in, now)
		prior, exists, err := findReference(ctx, tx, a.WorkspaceID, in.Reference)
		if err != nil {
			return nil, nil, err
		}
		if exists {
			return d, &prior, nil
		}
		return d, nil, fillReversal(ctx, tx, a.WorkspaceID, d, original, in)
	})
}

func readTransfer(ctx context.Context, tx pgx.Tx, workspaceID, id string) (domain.Transfer, error) {
	rows, err := tx.Query(ctx, selectTransfer+` WHERE t.workspace_id = $1 AND t.id = $2`, workspaceID, id)
	if err != nil {
		return domain.Transfer{}, err
	}
	t, err := pgx.CollectExactlyOneRow(rows, scanTransfer)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Transfer{}, domain.NotFound("transfer", id)
	}
	return t, err
}

// previewWith runs the same decisions as a creation in a read-only snapshot. prepare returns
// the draft and, when the reference exists already, the transfer a creation would replay.
func (s *Service) previewWith(ctx context.Context, a domain.Actor,
	prepare func(tx pgx.Tx, now time.Time) (*draft, *storedTransfer, error),
) (domain.Preview, error) {
	var p domain.Preview
	err := s.read(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		p = domain.Preview{Policy: domain.PolicyOutcome{Decision: domain.DecisionNotEvaluated}, Effects: []domain.AccountEffect{}}
		now := store.Now()
		d, prior, err := prepare(tx, now)
		if err != nil {
			return err
		}
		if prior != nil {
			t, err := prior.replay(d.fingerprint)
			if err != nil {
				return err
			}
			p.Status = t.Status
			p.Policy = domain.PolicyOutcome{Decision: domain.DecisionAllowed, Message: "this reference exists; the original transfer would be returned"}
			return nil
		}
		return s.preview(ctx, tx, a, d, now, &p)
	})
	if e, ok := errors.AsType[*domain.Error](err); ok && e.Status != http.StatusBadRequest && e.Status != http.StatusNotFound && isClientError(e) {
		p.Error = e
	} else if err != nil {
		return domain.Preview{}, err
	}
	p.WouldSucceed = p.Error == nil
	if !p.WouldSucceed {
		p.Status = ""
	}
	return p, nil
}

func (s *Service) preview(ctx context.Context, tx pgx.Tx, a domain.Actor, d *draft, now time.Time, p *domain.Preview) error {
	var err error
	if p.Policy, err = s.admitter.Preview(ctx, tx, d.request(a, now)); err != nil {
		return err
	}
	if d.scheduled() {
		p.Status = domain.StatusScheduled
		if p.Policy.Code == domain.CodePolicyWorkspaceHalted || p.Policy.Code == domain.CodePolicyFrozen {
			return outcomeError(p.Policy)
		}
		return nil
	}

	// Policy decides before balances do, so its refusal is the one a creation would report.
	if p.Policy.Decision == domain.DecisionDenied {
		return outcomeError(p.Policy)
	}

	ids := accountIDs(d.t)
	b, err := loadBook(ctx, tx, a.WorkspaceID, ids, false)
	if err != nil {
		return err
	}
	mayRead := a.Can(domain.ScopeLedgerRead)
	if mayRead {
		for _, id := range ids {
			acc := b.accounts[id]
			p.Effects = append(p.Effects, domain.AccountEffect{AccountID: id, Asset: acc.asset, Before: acc.counter})
		}
	}
	err = d.apply(b, p.Policy.Decision, now)
	for i := range p.Effects {
		p.Effects[i].After = b.accounts[p.Effects[i].AccountID].counter
	}
	p.Status = d.t.Status
	if e, ok := errors.AsType[*domain.Error](err); ok && e.Code == domain.CodeInsufficientFunds && !mayRead {
		return domain.E(e.Status, e.Code, "account %s does not have the funds for this transfer", e.Details["account_id"]).
			With("account_id", e.Details["account_id"]).With("requested", e.Details["requested"])
	}
	return err
}
