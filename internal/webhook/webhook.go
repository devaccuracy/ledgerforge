// Package webhook manages webhook endpoints and delivers journaled events to them. The
// deliveries themselves are created by a database trigger, in the transaction of the event.
package webhook

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/policy"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

// Changing where events are sent is itself a state change, so it is journaled. The payload
// names only the host, because webhook URLs often contain a token.
const (
	EventCreated = "webhook.created"
	EventUpdated = "webhook.updated"
)

type Options struct {
	// AllowPrivate permits private, loopback and link-local destinations.
	AllowPrivate bool
	// Client replaces the default HTTP client in tests. Redirects stay off, and unless
	// AllowPrivate is set its dialer is replaced by one that refuses private addresses.
	Client *http.Client
}

type Service struct {
	db           *store.DB
	client       *http.Client
	allowPrivate bool
}

var _ domain.WebhookService = (*Service)(nil)

func New(db *store.DB, o Options) *Service {
	return &Service{db: db, client: newClient(o), allowPrivate: o.AllowPrivate}
}

const (
	maxURLLength  = 2048
	maxEventTypes = 100
	maxEndpoints  = 20 // enabled ones, per workspace
)

var eventType = regexp.MustCompile(`^[a-z]+\.[a-z_]+$`)

func (s *Service) validate(in domain.CreateWebhook) (*url.URL, error) {
	u, err := url.Parse(in.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(in.URL) > maxURLLength {
		return nil, domain.Invalid("url must be an absolute http or https URL without credentials or a fragment, at most %d characters", maxURLLength)
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, domain.Invalid("url has an invalid port")
		}
	}
	// An early answer for literal addresses. Names are judged at every delivery instead.
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil && !s.allowPrivate && blocked(addr) {
		return nil, domain.Invalid("url points to an address that is not public")
	}
	if len(in.EventTypes) > maxEventTypes {
		return nil, domain.Invalid("event_types has more than %d entries", maxEventTypes)
	}
	for _, t := range in.EventTypes {
		if !eventType.MatchString(t) {
			return nil, domain.Invalid("event type %q is not valid; use exact names such as %q, or an empty list for all events", t, store.EventTransferPosted)
		}
	}
	return u, nil
}

// checkRoom refuses one more enabled endpoint above the limit. The lock makes simultaneous
// requests count one after the other.
func checkRoom(ctx context.Context, tx pgx.Tx, ws string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('lf_webhooks:' || $1, 0))`, ws); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM lf.webhook_endpoints WHERE workspace_id = $1 AND enabled`, ws).Scan(&n); err != nil {
		return err
	}
	if n >= maxEndpoints {
		return domain.E(http.StatusConflict, domain.CodeConflict, "a workspace can have at most %d enabled webhook endpoints; disable one first", maxEndpoints).With("limit", maxEndpoints)
	}
	return nil
}

// wrap keeps client-safe errors and hides the rest.
func wrap(err error) error { return domain.AsError(store.ClientError(err)) }

const endpointColumns = `id, url, event_types, enabled, created_at`

func scanEndpoint(row pgx.CollectableRow) (domain.WebhookEndpoint, error) {
	var e domain.WebhookEndpoint
	err := row.Scan(&e.ID, &e.URL, &e.EventTypes, &e.Enabled, &e.CreatedAt)
	e.CreatedAt = e.CreatedAt.UTC()
	return e, err
}

func journal(ctx context.Context, tx pgx.Tx, a domain.Actor, typ string, e domain.WebhookEndpoint) error {
	host := ""
	if u, err := url.Parse(e.URL); err == nil {
		host = u.Host
	}
	payload := map[string]any{"id": e.ID, "host": host, "event_types": e.EventTypes, "enabled": e.Enabled, "created_at": e.CreatedAt}
	if typ == EventCreated {
		// Neither can change, so the verifier compares them with this digest. The random secret
		// also keeps the digest from confirming a guess at the URL.
		digest := sha256.Sum256([]byte(e.Secret + "\n" + e.URL))
		payload["destination_digest"] = hex.EncodeToString(digest[:])
	}
	_, err := store.Append(ctx, tx, a.WorkspaceID, typ, e.ID, a.ID(), payload)
	return err
}

// CreateEndpoint also needs audit:read, because an endpoint receives what GET /v2/events returns.
// Revoking its creator disables it; see policy.RevokePrincipal.
func (s *Service) CreateEndpoint(ctx context.Context, a domain.Actor, in domain.CreateWebhook) (domain.WebhookEndpoint, error) {
	if err := a.Require(domain.ScopeWebhooksManage); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	if err := a.Require(domain.ScopeAuditRead); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	if _, err := s.validate(in); err != nil {
		return domain.WebhookEndpoint{}, err
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return domain.WebhookEndpoint{}, domain.Internal(err)
	}
	types := slices.Compact(slices.Sorted(slices.Values(in.EventTypes)))
	if types == nil {
		types = []string{}
	}
	e := domain.WebhookEndpoint{
		ID: store.NewID(store.PrefixWebhook), URL: in.URL, Secret: "whsec_" + base64.RawURLEncoding.EncodeToString(random),
		EventTypes: types, Enabled: true, CreatedAt: store.Now(),
	}
	err := s.db.InWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		if err := policy.CheckCaller(ctx, tx, a, domain.ScopeWebhooksManage, domain.ScopeAuditRead); err != nil {
			return err
		}
		if err := checkRoom(ctx, tx, a.WorkspaceID); err != nil {
			return err
		}
		// Journaled first, so the new endpoint is not notified of its own creation.
		if err := journal(ctx, tx, a, EventCreated, e); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO lf.webhook_endpoints (id, workspace_id, url, secret, event_types, enabled, created_at)
			VALUES ($1, $2, $3, $4, $5, true, $6)`, e.ID, a.WorkspaceID, e.URL, e.Secret, e.EventTypes, e.CreatedAt)
		return err
	})
	if err != nil {
		return domain.WebhookEndpoint{}, wrap(err)
	}
	return e, nil
}

func (s *Service) ListEndpoints(ctx context.Context, a domain.Actor) ([]domain.WebhookEndpoint, error) {
	if err := a.Require(domain.ScopeWebhooksManage); err != nil {
		return nil, err
	}
	var out []domain.WebhookEndpoint
	err := s.db.ReadWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+endpointColumns+` FROM lf.webhook_endpoints WHERE workspace_id = $1 ORDER BY id DESC`, a.WorkspaceID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, scanEndpoint)
		return err
	})
	if err != nil {
		return nil, wrap(err)
	}
	return out, nil
}

// SetEndpointEnabled pauses or resumes an endpoint. While paused it gets no new deliveries,
// and the ones already queued wait until it is enabled again. Enabling needs audit:read, like
// CreateEndpoint, because events flow again.
func (s *Service) SetEndpointEnabled(ctx context.Context, a domain.Actor, id string, enabled bool) (domain.WebhookEndpoint, error) {
	var e domain.WebhookEndpoint
	scopes := []string{domain.ScopeWebhooksManage}
	if enabled {
		scopes = append(scopes, domain.ScopeAuditRead)
	}
	for _, scope := range scopes {
		if err := a.Require(scope); err != nil {
			return e, err
		}
	}
	err := s.db.InWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		if err := policy.CheckCaller(ctx, tx, a, scopes...); err != nil {
			return err
		}
		var room error // matters only if this enables a disabled endpoint
		if enabled {
			room = checkRoom(ctx, tx, a.WorkspaceID)
			if room != nil && !domain.IsCode(room, domain.CodeConflict) {
				return room
			}
		}
		rows, err := tx.Query(ctx, `SELECT `+endpointColumns+` FROM lf.webhook_endpoints WHERE workspace_id = $1 AND id = $2 FOR UPDATE`, a.WorkspaceID, id)
		if err != nil {
			return err
		}
		e, err = pgx.CollectExactlyOneRow(rows, scanEndpoint)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NotFound("webhook endpoint", id)
		}
		if err != nil || e.Enabled == enabled {
			return err
		}
		if room != nil {
			return room
		}
		e.Enabled = enabled
		if _, err := tx.Exec(ctx, `UPDATE lf.webhook_endpoints SET enabled = $3 WHERE workspace_id = $1 AND id = $2`, a.WorkspaceID, id, enabled); err != nil {
			return err
		}
		return journal(ctx, tx, a, EventUpdated, e)
	})
	if err != nil {
		return domain.WebhookEndpoint{}, wrap(err)
	}
	return e, nil
}

const deliveryColumns = `id, endpoint_id, event_id, status, attempts, next_attempt_at, coalesce(response_status, 0), coalesce(last_error, ''), delivered_at, created_at`

func scanDelivery(row pgx.CollectableRow) (domain.WebhookDelivery, error) {
	var d domain.WebhookDelivery
	err := row.Scan(&d.ID, &d.EndpointID, &d.EventID, &d.Status, &d.Attempts, &d.NextAttemptAt, &d.ResponseStatus, &d.LastError, &d.DeliveredAt, &d.CreatedAt)
	d.NextAttemptAt, d.CreatedAt = d.NextAttemptAt.UTC(), d.CreatedAt.UTC()
	if d.DeliveredAt != nil {
		at := d.DeliveredAt.UTC()
		d.DeliveredAt = &at
	}
	return d, err
}

func (s *Service) ListDeliveries(ctx context.Context, a domain.Actor, endpointID string, o domain.ListOptions) (domain.Page[domain.WebhookDelivery], error) {
	page := domain.Page[domain.WebhookDelivery]{Data: []domain.WebhookDelivery{}}
	if err := a.Require(domain.ScopeWebhooksManage); err != nil {
		return page, err
	}
	size := o.Size()
	err := s.db.ReadWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM lf.webhook_endpoints WHERE workspace_id = $1 AND id = $2)`, a.WorkspaceID, endpointID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return domain.NotFound("webhook endpoint", endpointID)
		}
		// An endpoint has one delivery per event, and (endpoint_id, event_id) is indexed.
		rows, err := tx.Query(ctx, `SELECT `+deliveryColumns+` FROM lf.webhook_deliveries
			WHERE workspace_id = $1 AND endpoint_id = $2 AND ($3 = '' OR event_id < $3) ORDER BY event_id DESC LIMIT $4`,
			a.WorkspaceID, endpointID, o.Cursor, size+1)
		if err != nil {
			return err
		}
		page.Data, err = pgx.CollectRows(rows, scanDelivery)
		return err
	})
	if err != nil {
		return domain.Page[domain.WebhookDelivery]{Data: []domain.WebhookDelivery{}}, wrap(err)
	}
	if len(page.Data) > size {
		page.Data = page.Data[:size]
		page.NextCursor = page.Data[size-1].EventID
	}
	return page, nil
}

// Redeliver sends a finished or waiting delivery again now, with a fresh set of attempts.
func (s *Service) Redeliver(ctx context.Context, a domain.Actor, deliveryID string) (domain.WebhookDelivery, error) {
	var d domain.WebhookDelivery
	if err := a.Require(domain.ScopeWebhooksManage); err != nil {
		return d, err
	}
	err := s.db.InWorkspace(ctx, a.WorkspaceID, func(tx pgx.Tx) error {
		if err := policy.CheckCaller(ctx, tx, a, domain.ScopeWebhooksManage); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+deliveryColumns+` FROM lf.webhook_deliveries WHERE workspace_id = $1 AND id = $2 FOR UPDATE`, a.WorkspaceID, deliveryID)
		if err != nil {
			return err
		}
		d, err = pgx.CollectExactlyOneRow(rows, scanDelivery)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NotFound("webhook delivery", deliveryID)
		}
		if err != nil {
			return err
		}
		// A claim clears last_error, so a pending delivery without one is queued or being sent.
		if d.Status == "pending" && d.LastError == "" {
			return domain.E(http.StatusConflict, domain.CodeInvalidState, "this delivery is already queued or being sent")
		}
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT enabled FROM lf.webhook_endpoints WHERE workspace_id = $1 AND id = $2`, a.WorkspaceID, d.EndpointID).Scan(&enabled); err != nil {
			return err
		}
		if !enabled {
			return domain.E(http.StatusConflict, domain.CodeInvalidState, "the endpoint is disabled; enable it first")
		}
		rows, err = tx.Query(ctx, `UPDATE lf.webhook_deliveries SET status = 'pending', attempts = 0, next_attempt_at = now(),
				response_status = NULL, last_error = NULL, delivered_at = NULL
			WHERE workspace_id = $1 AND id = $2 RETURNING `+deliveryColumns, a.WorkspaceID, deliveryID)
		if err != nil {
			return err
		}
		d, err = pgx.CollectExactlyOneRow(rows, scanDelivery)
		return err
	})
	if err != nil {
		return domain.WebhookDelivery{}, wrap(err)
	}
	return d, nil
}

const (
	maxAttempts = 12
	// firstDelay doubles after every attempt: the 11 waits add up to 42s * 2047, about 24 hours.
	firstDelay = 42 * time.Second
)

// backoff is the wait after the given failed attempt, with 20% jitter either way. random is
// in [0, 1).
func backoff(attempt int, random float64) time.Duration {
	return time.Duration(float64(firstDelay<<(attempt-1)) * (0.8 + 0.4*random))
}
