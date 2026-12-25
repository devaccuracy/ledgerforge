package policy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// A credential is lfk_<26 character key ID>_<43 character secret>. Only the secret is hashed.
// The secret is base64url and may itself contain "_", so fields are found by position.
const (
	credentialPrefix = "lfk_"
	keyIDLength      = 26
	secretLength     = 43
)

var secretEncoding = base64.RawURLEncoding.Strict()

func newSecret() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return secretEncoding.EncodeToString(b[:])
}

func parseCredential(credential string) (keyID, secret string, ok bool) {
	const split = len(credentialPrefix) + keyIDLength
	if len(credential) != split+1+secretLength || !strings.HasPrefix(credential, credentialPrefix) || credential[split] != '_' {
		return "", "", false
	}
	id, secret := credential[len(credentialPrefix):split], credential[split+1:]
	for _, c := range id {
		if !strings.ContainsRune("0123456789abcdefghjkmnpqrstvwxyz", c) {
			return "", "", false
		}
	}
	// The decoder skips line breaks, so a secret containing one decodes to fewer bytes.
	if raw, err := secretEncoding.DecodeString(secret); err != nil || len(raw) != sha256.Size {
		return "", "", false
	}
	return store.PrefixKey + "_" + id, secret, true
}

func unauthenticated() error {
	return domain.E(http.StatusUnauthorized, domain.CodeUnauthenticated, "the credential is missing, invalid, expired or revoked")
}

func (s *Service) Authenticate(ctx context.Context, credential string) (domain.Actor, error) {
	keyID, secret, ok := parseCredential(credential)
	if !ok {
		return domain.Actor{}, unauthenticated()
	}
	given := sha256.Sum256([]byte(secret))
	var actor domain.Actor
	err := s.db.InSystem(ctx, func(tx pgx.Tx) error {
		// An unknown ID runs the same query and the same comparison, against a hash that
		// cannot match, so timing does not reveal which IDs exist.
		stored := make([]byte, sha256.Size)
		var workspace string
		var expires, revoked, used *time.Time
		var path []node
		rows, err := tx.Query(ctx, `WITH RECURSIVE k AS (SELECT * FROM lf.api_keys WHERE id = $1),
			path AS (
				SELECT p.* FROM lf.principals p JOIN k ON p.workspace_id = k.workspace_id AND p.id = k.principal_id
				UNION ALL
				SELECT p.* FROM lf.principals p JOIN path c ON p.workspace_id = c.workspace_id AND p.id = c.parent_id
			)
			SELECT k.workspace_id, k.secret_hash, k.expires_at, k.revoked_at, k.last_used_at, `+principalColumns+`
			FROM k CROSS JOIN path p ORDER BY p.depth`, keyID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n node
			if err := rows.Scan(append([]any{&workspace, &stored, &expires, &revoked, &used}, principalFields(&n.Principal)...)...); err != nil {
				return err
			}
			path = append(path, n)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		now := store.Now()
		match := subtle.ConstantTimeCompare(stored, given[:]) == 1
		if !match || len(path) == 0 || revoked != nil || expires != nil && !now.Before(*expires) ||
			slices.ContainsFunc(path, func(n node) bool { return n.Principal.Status == domain.PrincipalRevoked }) {
			return unauthenticated()
		}
		if used == nil || now.Sub(*used) >= time.Minute {
			// Skip a row another request is already updating instead of waiting for it.
			if _, err := tx.Exec(ctx, `UPDATE lf.api_keys SET last_used_at = $2 WHERE id = (
				SELECT id FROM lf.api_keys WHERE id = $1 AND (last_used_at IS NULL OR last_used_at <= $3)
				FOR NO KEY UPDATE SKIP LOCKED)`, keyID, now, now.Add(-time.Minute)); err != nil {
				return err
			}
		}
		p := path[len(path)-1].Principal
		p.Scopes = effectiveScopes(path)
		actor = domain.Actor{WorkspaceID: workspace, Principal: p, KeyID: keyID}
		return nil
	})
	if err != nil {
		return domain.Actor{}, err
	}
	return actor, nil
}

// ActAsHuman runs on every Cloud request. When nothing changed it is one indexed read. The scopes
// belong to this request alone: another one of the same person may run with different ones.
func (s *Service) ActAsHuman(ctx context.Context, operator domain.Actor, externalID, name string, scopes []string) (domain.Actor, error) {
	var actor domain.Actor
	if err := requireOperator(operator); err != nil {
		return actor, err
	}
	if operator.WorkspaceID == "" {
		return actor, domain.Invalid("a workspace is required")
	}
	if blank(externalID) || len(externalID) > 200 {
		return actor, domain.Invalid("the person's id must have 1 to 200 characters").With("field", "id")
	}
	name, err := checkName("name", name)
	if err != nil {
		return actor, err
	}
	if scopes, err = cleanScopes(scopes); err != nil {
		return actor, err
	}

	const find = `SELECT ` + principalColumns + ` FROM lf.principals p WHERE p.workspace_id = $1 AND p.kind = 'human' AND p.external_id = $2`
	var p domain.Principal
	err = s.db.InSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, find, operator.WorkspaceID, externalID).Scan(principalFields(&p)...)
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return actor, store.ClientError(err)
	}
	if err != nil || p.Name != name {
		err = s.write(ctx, operator, func(tx pgx.Tx) error {
			p = domain.Principal{}
			err := tx.QueryRow(ctx, find+` FOR NO KEY UPDATE`, operator.WorkspaceID, externalID).Scan(principalFields(&p)...)
			event := eventAgentUpdated
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				event = store.EventAgentCreated
				p = domain.Principal{
					ID: store.NewID(store.PrefixPrincipal), Kind: domain.PrincipalHuman, ExternalID: externalID,
					Scopes: []string{}, Status: domain.PrincipalActive, Metadata: domain.Metadata{}, CreatedAt: store.Now(),
				}
				p.RootID = p.ID
				tag, err := tx.Exec(ctx, `INSERT INTO lf.principals (id, workspace_id, kind, name, external_id, root_id, scopes, created_at)
					SELECT $1, w.id, 'human', $3, $4, $1, $5, $6 FROM lf.workspaces w WHERE w.id = $2`,
					p.ID, operator.WorkspaceID, name, externalID, p.Scopes, p.CreatedAt)
				if err != nil {
					return err
				}
				if tag.RowsAffected() == 0 {
					return domain.NotFound("workspace", operator.WorkspaceID)
				}
			case err != nil:
				return err
			case p.ParentID != "" || p.Status == domain.PrincipalRevoked || p.Name == name:
				return nil // refused below, or another request made the same change
			default:
				if _, err := tx.Exec(ctx, `UPDATE lf.principals SET name = $3 WHERE workspace_id = $1 AND id = $2`,
					operator.WorkspaceID, p.ID, name); err != nil {
					return err
				}
			}
			p.Name = name
			_, err = store.Append(ctx, tx, operator.WorkspaceID, event, p.ID, actorID(operator), p)
			return err
		})
		if store.IsUnique(err, "") { // a simultaneous first request created the same person
			return s.ActAsHuman(ctx, operator, externalID, name, scopes)
		}
		if err != nil {
			return actor, err
		}
	}
	if p.ParentID != "" {
		return actor, domain.E(http.StatusConflict, domain.CodeConflict, "this person is registered as a delegate of %s", p.ParentID)
	}
	if p.Status == domain.PrincipalRevoked {
		return actor, domain.Forbidden("this person's access to the workspace was revoked")
	}
	p.Scopes = scopes
	return domain.Actor{WorkspaceID: operator.WorkspaceID, Principal: p}, nil
}

const keyColumns = `k.id, k.principal_id, k.name, k.hint, k.expires_at, k.revoked_at, k.last_used_at, k.created_at`

func scanKey(row pgx.CollectableRow) (k domain.APIKey, err error) {
	return k, row.Scan(&k.ID, &k.PrincipalID, &k.Name, &k.Hint, &k.ExpiresAt, &k.RevokedAt, &k.LastUsedAt, &k.CreatedAt)
}

func (s *Service) CreateKey(ctx context.Context, a domain.Actor, principalID string, in domain.CreateKey) (domain.APIKey, error) {
	var out domain.APIKey
	name, err := checkName("name", in.Name)
	if err != nil {
		return out, err
	}
	if in.ExpiresAt != nil {
		at := in.ExpiresAt.UTC().Truncate(time.Microsecond)
		if !at.After(store.Now()) {
			return out, domain.Invalid("expires_at must be in the future").With("field", "expires_at")
		}
		in.ExpiresAt = &at
	}
	secret := newSecret()
	hash := sha256.Sum256([]byte(secret))
	err = s.write(ctx, a, func(tx pgx.Tx) error {
		if err := passGates(ctx, tx, a.WorkspaceID, "", principalID, callerID(a)); err != nil {
			return err
		}
		a, caller, path, err := loadManaged(ctx, tx, a, principalID)
		if err != nil {
			return err
		}
		if err := requireOwnTree(a, caller, path); err != nil {
			return err
		}
		p := path[len(path)-1].Principal
		for _, n := range path {
			if n.Principal.Status == domain.PrincipalRevoked {
				return revokedState(n.Principal.ID)
			}
		}
		if p.ExternalID != "" && !a.Operator {
			// Whoever holds a key acts as that person, outside the control of the operator.
			return domain.Forbidden("%s has an external_id, so only an operator can create its keys; create a service without one and use its key instead", label(p))
		}
		// A key is a grant: whoever holds it can use every scope of the principal.
		// approvals:decide counts even while an ancestor suppresses it, because that can change.
		scopes := effectiveScopes(path)
		if slices.Contains(p.Scopes, domain.ScopeApprovalsDecide) {
			scopes = append(scopes, domain.ScopeApprovalsDecide)
		}
		if err := checkGrant(a, scopes, nil); err != nil {
			return err
		}
		k := domain.APIKey{ID: store.NewID(store.PrefixKey), PrincipalID: p.ID, Name: name, ExpiresAt: in.ExpiresAt, CreatedAt: store.Now()}
		public := credentialPrefix + strings.TrimPrefix(k.ID, store.PrefixKey+"_")
		k.Hint = public + "_..." + secret[secretLength-4:]
		if _, err := tx.Exec(ctx, `INSERT INTO lf.api_keys (id, workspace_id, principal_id, name, secret_hash, hint, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, k.ID, a.WorkspaceID, p.ID, k.Name, hash[:], k.Hint, k.ExpiresAt, k.CreatedAt); err != nil {
			return err
		}
		// The verifier compares the digest with the stored hash, so a planted secret is noticed.
		// It is a hash of the hash, because events reach webhooks.
		digest := sha256.Sum256(hash[:])
		payload := struct {
			domain.APIKey
			SecretDigest string `json:"secret_digest"`
		}{k, hex.EncodeToString(digest[:])}
		if _, err := store.Append(ctx, tx, a.WorkspaceID, store.EventKeyCreated, k.ID, actorID(a), payload); err != nil {
			return err
		}
		k.Secret = public + "_" + secret // added only after the event was written
		out = k
		return nil
	})
	return out, err
}

func (s *Service) ListKeys(ctx context.Context, a domain.Actor, principalID string) ([]domain.APIKey, error) {
	out := []domain.APIKey{}
	err := s.read(ctx, a, func(tx pgx.Tx) error {
		if _, err := loadReadable(ctx, tx, a, principalID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+keyColumns+` FROM lf.api_keys k
			WHERE k.workspace_id = $1 AND k.principal_id = $2 ORDER BY k.id DESC`, a.WorkspaceID, principalID)
		if err != nil {
			return err
		}
		out, err = pgx.AppendRows(out, rows, scanKey)
		return err
	})
	return out, err
}

func (s *Service) RevokeKey(ctx context.Context, a domain.Actor, keyID string) (domain.APIKey, error) {
	var out domain.APIKey
	err := s.write(ctx, a, func(tx pgx.Tx) error {
		// Find the owner first: gates come before the key row, as in RevokePrincipal.
		var owner string
		err := tx.QueryRow(ctx, `SELECT principal_id FROM lf.api_keys WHERE workspace_id = $1 AND id = $2`, a.WorkspaceID, keyID).Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NotFound("key", keyID)
		}
		if err != nil {
			return err
		}
		// The exclusive gate waits for requests that already use the key, and stops later ones.
		if err := gateManaged(ctx, tx, a, owner); err != nil {
			return err
		}
		if _, _, _, err := loadManaged(ctx, tx, a, owner); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+keyColumns+` FROM lf.api_keys k WHERE k.workspace_id = $1 AND k.id = $2 FOR NO KEY UPDATE`, a.WorkspaceID, keyID)
		if err != nil {
			return err
		}
		k, err := pgx.CollectExactlyOneRow(rows, scanKey)
		if err != nil {
			return err
		}
		if k.RevokedAt == nil {
			now := store.Now()
			k.RevokedAt = &now
			if _, err := tx.Exec(ctx, `UPDATE lf.api_keys SET revoked_at = $3 WHERE workspace_id = $1 AND id = $2`, a.WorkspaceID, keyID, now); err != nil {
				return err
			}
			if _, err := store.Append(ctx, tx, a.WorkspaceID, store.EventKeyRevoked, k.ID, actorID(a), k); err != nil {
				return err
			}
		}
		out = k
		return nil
	})
	return out, err
}
