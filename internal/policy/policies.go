package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// policyRow scans the columns version, document, updated_by, updated_at of an outer join.
type policyRow struct {
	version   *int64
	document  []byte
	updatedBy string
	updatedAt *time.Time
}

func (r *policyRow) fields() []any { return []any{&r.version, &r.document, &r.updatedBy, &r.updatedAt} }

// policy returns the policy together with an error if only its document cannot be read.
func (r *policyRow) policy(principalID string) (*domain.Policy, error) {
	if r.version == nil {
		return nil, nil
	}
	p := domain.Policy{PrincipalID: principalID, Version: *r.version, UpdatedBy: r.updatedBy, UpdatedAt: *r.updatedAt}
	if err := json.Unmarshal(r.document, &p.Document); err != nil {
		p.Document = domain.PolicyDocument{}
		return &p, fmt.Errorf("policy of %s is unreadable: %w", principalID, err)
	}
	return &p, nil
}

func (s *Service) GetPolicy(ctx context.Context, a domain.Actor, principalID string) (domain.Policy, error) {
	var out domain.Policy
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		path, err := loadReadable(ctx, tx, a, principalID)
		if err != nil {
			return err
		}
		if err := readable(path[len(path)-1:]); err != nil {
			return err
		}
		p := path[len(path)-1].Policy
		if p == nil {
			return domain.NotFound("policy of", principalID)
		}
		out = *p
		return nil
	})
	return out, err
}

// loadPolicyTarget takes the target's exclusive gate, so a policy change waits for transfers
// admitted under the old policy, and checks that the caller may change it.
func loadPolicyTarget(ctx context.Context, tx pgx.Tx, a domain.Actor, principalID string) ([]node, error) {
	if err := gateLasting(ctx, tx, a, principalID); err != nil {
		return nil, err
	}
	a, caller, path, err := loadManaged(ctx, tx, a, principalID)
	if err != nil {
		return nil, err
	}
	if containsPrincipal(caller, principalID) {
		return nil, domain.Forbidden("you cannot change your own policy or that of your ancestors")
	}
	return path, requireOwnTree(a, caller, path)
}

// checkVersion refuses a change by someone who was looking at another version of the policy. The
// caller holds the target's exclusive gate and read path behind it, so the answer stays true.
func checkVersion(path []node, expected *int64) error {
	if expected == nil {
		return nil
	}
	if *expected < 0 {
		return domain.Invalid("expected_version must be 0 or more").With("field", "expected_version")
	}
	var current int64
	if p := path[len(path)-1].Policy; p != nil {
		current = p.Version
	}
	if current == *expected {
		return nil
	}
	return domain.E(http.StatusConflict, domain.CodeVersionConflict,
		"the policy changed since version %d; read it again before you change it", *expected).With("current_version", current)
}

func (s *Service) PutPolicy(ctx context.Context, a domain.Actor, principalID string, doc domain.PolicyDocument, expectedVersion *int64) (domain.Policy, error) {
	var out domain.Policy
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		path, err := loadPolicyTarget(ctx, tx, a, principalID)
		if err != nil {
			return err
		}
		if err := checkVersion(path, expectedVersion); err != nil {
			return err
		}
		last := len(path) - 1
		if path[last].Principal.Status == domain.PrincipalRevoked {
			return revokedState(principalID)
		}
		out, err = savePolicy(ctx, tx, a, path[last], path[:last], doc)
		return err
	})
	return out, err
}

func savePolicy(ctx context.Context, tx pgx.Tx, a domain.Actor, target node, ancestors []node, doc domain.PolicyDocument) (domain.Policy, error) {
	var out domain.Policy
	if err := checkDocument(doc); err != nil {
		return out, err
	}
	doc, ledgers, amounts, err := resolveNames(ctx, tx, a.WorkspaceID, doc)
	if err != nil {
		return out, err
	}
	if err := checkNarrows(doc, ancestors, ledgers, amounts); err != nil {
		return out, err
	}
	out = domain.Policy{PrincipalID: target.Principal.ID, Version: 1, Document: doc, UpdatedBy: actorID(a), UpdatedAt: store.Now()}
	body, err := toJSON(doc)
	if err != nil {
		return out, err
	}
	if target.Policy == nil {
		// Go on after a deleted policy, so that a version never stands for two policies.
		if err := tx.QueryRow(ctx, `SELECT 1 + COALESCE(max((payload->>'version')::bigint), 0) FROM lf.events
			WHERE workspace_id = $1 AND subject_type = 'policy' AND subject_id = $2 AND type = $3`,
			a.WorkspaceID, out.PrincipalID, store.EventPolicyDeleted).Scan(&out.Version); err != nil {
			return out, err
		}
	}
	err = tx.QueryRow(ctx, `INSERT INTO lf.policies (principal_id, workspace_id, version, document, updated_by, updated_at)
		VALUES ($1, $2, $6, $3::text::jsonb, $4, $5)
		ON CONFLICT (principal_id) DO UPDATE SET version = lf.policies.version + 1, document = EXCLUDED.document,
			updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at
		RETURNING version`, out.PrincipalID, a.WorkspaceID, body, out.UpdatedBy, out.UpdatedAt, out.Version).Scan(&out.Version)
	if err != nil {
		return out, err
	}
	if err := retryScheduled(ctx, tx, a.WorkspaceID); err != nil {
		return out, err
	}
	_, err = store.Append(ctx, tx, a.WorkspaceID, store.EventPolicyUpdated, out.PrincipalID, actorID(a), out)
	return out, err
}

// resolveNames checks that everything a document names exists in the workspace, and replaces
// "@code" with the account ID. It also returns the ledger of every
// listed account and the scale of every asset.
func resolveNames(ctx context.Context, q domain.Querier, ws string, doc domain.PolicyDocument) (domain.PolicyDocument, map[string]string, scales, error) {
	doc.Rules = append([]domain.Rule{}, doc.Rules...)
	assets := make([]string, len(doc.Rules))
	for i, r := range doc.Rules {
		assets[i] = r.Asset
	}
	amounts, err := loadScales(ctx, q, ws, assets)
	if err != nil {
		return doc, nil, nil, err
	}
	for _, asset := range assets {
		if _, ok := amounts[asset]; !ok {
			return doc, nil, nil, domain.Invalid("asset %q does not exist in this workspace", asset).With("field", "rules")
		}
	}

	names := slices.Concat(doc.SourceAccounts, doc.DestinationAccounts)
	ids, ledgers := map[string]string{}, map[string]string{}
	if len(names) > 0 {
		rows, err := q.Query(ctx, `SELECT id, COALESCE('@' || code, ''), ledger_id FROM lf.accounts
			WHERE workspace_id = $1 AND (id = ANY($2) OR code IN (SELECT substr(n, 2) FROM unnest($2::text[]) n WHERE n LIKE '@%'))`, ws, names)
		if err != nil {
			return doc, nil, nil, err
		}
		var id, code, ledger string
		if _, err := pgx.ForEachRow(rows, []any{&id, &code, &ledger}, func() error {
			ids[id], ids[code], ledgers[id] = id, id, ledger
			return nil
		}); err != nil {
			return doc, nil, nil, err
		}
	}
	ledgerNames := slices.Concat(doc.SourceLedgers, doc.DestinationLedgers)
	found, err := collectSet(ctx, q, `SELECT id FROM lf.ledgers WHERE workspace_id = $1 AND id = ANY($2)`, ws, ledgerNames)
	if err != nil {
		return doc, nil, nil, err
	}
	for _, l := range lists(&doc) {
		var resolved []string
		for _, name := range *l.items {
			id, kind := name, "ledger"
			if l.name == "source_accounts" || l.name == "destination_accounts" {
				id, kind = ids[name], "account"
			} else if !found[name] {
				id = ""
			}
			if id == "" {
				return doc, nil, nil, domain.Invalid("%s %q does not exist in this workspace", kind, name).With("field", l.name)
			}
			if !slices.Contains(resolved, id) {
				resolved = append(resolved, id)
			}
		}
		*l.items = resolved
	}
	return doc, ledgers, amounts, nil
}

func collectSet(ctx context.Context, q domain.Querier, sql, ws string, names []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(names) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, sql, ws, names)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, name := range list {
		out[name] = true
	}
	return out, err
}

func (s *Service) DeletePolicy(ctx context.Context, a domain.Actor, principalID string, expectedVersion *int64) error {
	return s.write(ctx, a, func(tx pgx.Tx) error {
		path, err := loadPolicyTarget(ctx, tx, a, principalID)
		if err != nil {
			return err
		}
		if err := checkVersion(path, expectedVersion); err != nil {
			return err
		}
		var version int64
		err = tx.QueryRow(ctx, `DELETE FROM lf.policies WHERE workspace_id = $1 AND principal_id = $2 RETURNING version`,
			a.WorkspaceID, principalID).Scan(&version)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NotFound("policy of", principalID)
		}
		if err != nil {
			return err
		}
		if err := retryScheduled(ctx, tx, a.WorkspaceID); err != nil {
			return err
		}
		_, err = store.Append(ctx, tx, a.WorkspaceID, store.EventPolicyDeleted, principalID, actorID(a),
			map[string]any{"principal_id": principalID, "version": version})
		return err
	})
}

// retryScheduled makes scheduled transfers that were put off after a failure due again, because
// a new policy may have removed the cause. It passes over a transfer that is executing now, so
// it never waits for a transaction that waits for this one.
func retryScheduled(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx, `UPDATE lf.transfers SET next_attempt_at = NULL WHERE id IN (
		SELECT id FROM lf.transfers WHERE workspace_id = $1 AND status = 'scheduled' AND next_attempt_at IS NOT NULL
		ORDER BY id FOR UPDATE SKIP LOCKED)`, workspaceID)
	return err
}

func (s *Service) EffectivePolicy(ctx context.Context, a domain.Actor, principalID string) (domain.EffectivePolicy, error) {
	var out domain.EffectivePolicy
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		path, err := loadReadable(ctx, tx, a, principalID)
		if err != nil {
			return err
		}
		if err := readable(path); err != nil {
			return err
		}
		var accounts []string
		out = domain.EffectivePolicy{PrincipalID: principalID, InheritedFrom: []string{}}
		revoked := false
		for i, n := range path {
			if n.Policy != nil {
				accounts = slices.Concat(accounts, n.Policy.Document.SourceAccounts, n.Policy.Document.DestinationAccounts)
				if i < len(path)-1 {
					out.InheritedFrom = append(out.InheritedFrom, n.Principal.ID)
				}
			}
			if n.Principal.Status == domain.PrincipalFrozen && !out.Frozen {
				out.Frozen, out.FrozenAt = true, n.Principal.ID
			}
			revoked = revoked || n.Principal.Status == domain.PrincipalRevoked
		}
		ledgers, err := accountLedgers(ctx, tx, a.WorkspaceID, accounts)
		if err != nil {
			return err
		}
		out.Document = intersect(path, ledgers)
		uncovered := uncoveredAgent(path) != nil
		out.Document.DenyAll = out.Document.DenyAll || uncovered || revoked
		out.Unrestricted = !hasPolicy(path) && !uncovered && !revoked

		now := store.Now()
		var keys []usageKey
		for _, n := range path {
			if n.Policy != nil {
				for _, r := range n.Policy.Document.Rules {
					keys = append(keys, windowKeys(n.Principal.ID, r.Asset)...)
				}
			}
		}
		usage, err := loadUsage(ctx, tx, a.WorkspaceID, keys, now, false)
		out.Budgets = budgets(path, usage, now)
		return err
	})
	return out, err
}

func accountLedgers(ctx context.Context, q domain.Querier, ws string, accounts []string) (map[string]string, error) {
	out := map[string]string{}
	if len(accounts) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT id, ledger_id FROM lf.accounts WHERE workspace_id = $1 AND id = ANY($2)`, ws, accounts)
	if err != nil {
		return nil, err
	}
	var id, ledger string
	_, err = pgx.ForEachRow(rows, []any{&id, &ledger}, func() error {
		out[id] = ledger
		return nil
	})
	return out, err
}
