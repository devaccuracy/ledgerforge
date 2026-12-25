package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/strictjson"
)

const (
	headerWorkspace = "LedgerForge-Workspace"
	headerActAs     = "LedgerForge-Act-As"

	// MinOperatorToken is the shortest operator token that is accepted.
	MinOperatorToken = 32

	maxActAs = 8 << 10
)

func unauthenticated() error {
	return domain.E(http.StatusUnauthorized, domain.CodeUnauthenticated,
		"send a valid API key as Authorization: Bearer <key>")
}

func bearer(h http.Header) (string, bool) {
	values := h.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,") {
		return "", false
	}
	return token, true
}

func (s *server) isOperator(token string) bool {
	if !s.operatorEnabled {
		return false
	}
	// Hashing first makes both sides the same length, so length does not leak either.
	got := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(got[:], s.operatorHash[:]) == 1
}

// authenticate turns credentials into an Actor and charges the request to a rate limit.
// needWorkspace is false only for routes that manage workspaces themselves.
func (s *server) authenticate(w http.ResponseWriter, r *http.Request, needWorkspace bool) (domain.Actor, error) {
	token, ok := bearer(r.Header)
	if !ok {
		if err := charge(w, s.failures, clientAddress(r.RemoteAddr)); err != nil {
			return domain.Actor{}, err
		}
		return domain.Actor{}, unauthenticated()
	}
	if s.isOperator(token) {
		actor, err := s.operator(r.Context(), r.Header, needWorkspace)
		if err == nil {
			err = s.checkRate(w, actor)
		}
		return actor, err
	}
	actor, err := s.authenticateKey(w, r, token)
	if err != nil {
		return domain.Actor{}, err
	}
	if actor.Operator {
		return domain.Actor{}, errors.New("an API key resolved to an operator")
	}
	// Charged before the headers are checked, so that refused requests count too.
	if err := s.checkRate(w, actor); err != nil {
		return actor, err
	}
	if len(r.Header.Values(headerWorkspace)) > 0 || len(r.Header.Values(headerActAs)) > 0 {
		return actor, domain.Forbidden("%s and %s are only accepted with the operator token", headerWorkspace, headerActAs)
	}
	return actor, nil
}

// authenticateKey looks the key up, and limits how often one address can make that fail. The
// token is taken before the lookup and given back on success, so parallel guesses count too.
func (s *server) authenticateKey(w http.ResponseWriter, r *http.Request, token string) (domain.Actor, error) {
	if s.failures == nil {
		return s.Agents.Authenticate(r.Context(), token)
	}
	address, known := clientAddress(r.RemoteAddr), s.known.has(token)
	if !known {
		if err := charge(w, s.failures, address); err != nil {
			return domain.Actor{}, err
		}
	}
	actor, err := s.Agents.Authenticate(r.Context(), token)
	switch {
	case domain.IsCode(err, domain.CodeUnauthenticated):
		s.known.remove(token)
		return actor, err
	case !known:
		s.failures.refund(address)
	}
	if err == nil && !known {
		s.known.add(token)
	}
	return actor, err
}

// operator resolves the workspace and the person that the operator token acts for.
func (s *server) operator(ctx context.Context, h http.Header, needWorkspace bool) (domain.Actor, error) {
	workspaces, actAs := h.Values(headerWorkspace), h.Values(headerActAs)
	operator := domain.Actor{Operator: true}
	if len(workspaces) > 1 || len(actAs) > 1 {
		return operator, domain.Invalid("%s and %s may each be sent once", headerWorkspace, headerActAs)
	}
	if len(workspaces) == 0 {
		if len(actAs) > 0 {
			return operator, domain.Invalid("%s requires %s", headerActAs, headerWorkspace)
		}
		if needWorkspace {
			return operator, domain.Invalid("with the operator token, choose a workspace with the %s header", headerWorkspace)
		}
		return operator, nil
	}
	if !validID(workspaces[0]) {
		return operator, domain.Invalid("the %s header is not a workspace ID", headerWorkspace)
	}
	operator.WorkspaceID = workspaces[0]
	// Without this check a mistyped workspace would look like an empty one.
	if _, err := s.Agents.GetWorkspace(ctx, operator); err != nil {
		return operator, err
	}
	if len(actAs) == 0 {
		return operator, nil
	}
	person, err := parseActAs(actAs[0])
	if err != nil {
		return operator, err
	}
	actor, err := s.Agents.ActAsHuman(ctx, operator, person.ID, person.Name, person.Scopes)
	if err != nil {
		return operator, err
	}
	if actor.Operator || actor.WorkspaceID != operator.WorkspaceID {
		return operator, errors.New("ActAsHuman returned an actor with the wrong authority")
	}
	return actor, nil
}

type actAsPerson struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

// parseActAs never repeats the header's contents: they identify a person.
func parseActAs(header string) (actAsPerson, error) {
	invalid := domain.Invalid(`the %s header must be base64url JSON {"id","name","scopes"} with known scopes`, headerActAs)
	var p actAsPerson
	if len(header) > maxActAs {
		return p, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimRight(header, "="))
	if err != nil || strictjson.Decode(raw, &p) != nil {
		return p, invalid
	}
	if p.ID == "" || p.Name == "" || p.Scopes == nil || len(p.ID) > 200 || len(p.Name) > 200 {
		return p, invalid
	}
	for _, scope := range p.Scopes {
		if scope != domain.ScopeAll && !slices.Contains(domain.AllScopes, scope) {
			return p, invalid
		}
	}
	return p, nil
}

func validID(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

type actorKey struct{}

// ActorFrom returns the caller authenticated by this package's middleware.
func ActorFrom(ctx context.Context) (domain.Actor, bool) {
	a, ok := ctx.Value(actorKey{}).(domain.Actor)
	return a, ok
}
