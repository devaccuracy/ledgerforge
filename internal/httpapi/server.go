// Package httpapi exposes the LedgerForge services over HTTP. It authenticates, decodes and
// maps errors. Scopes, policy and money rules belong to the services.
package httpapi

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/strictjson"
)

// Options configures New. The four services are required.
type Options struct {
	Ledger   domain.LedgerService
	Agents   domain.AgentService
	Audit    domain.AuditService
	Webhooks domain.WebhookService

	// Ready reports whether the database can be used. Nil means always ready.
	Ready func(context.Context) error
	// Stats returns the values of GET /metrics that come from the database. It may return some
	// of them together with an error.
	Stats func(context.Context) ([]Metric, error)
	// OperatorToken enables operator access. Tokens under MinOperatorToken are ignored.
	OperatorToken string
	// RateLimit is requests per second for each API key, with bursts of twice that. Failed
	// authentication has the same limit per client address. 0 disables both.
	RateLimit float64
	// ClientIPHeader names a header in which the host itself puts the caller's address, such as
	// cf-connecting-ip. Empty means the address of the connection.
	ClientIPHeader string
	Logger         *slog.Logger
	// Timeout bounds an ordinary request; 0 means 15 seconds. Slow routes have their own limit.
	Timeout time.Duration
	// MCP, if set, serves /mcp for authenticated callers, who are available from ActorFrom.
	MCP http.Handler
}

type server struct {
	Options
	operatorEnabled bool
	operatorHash    [32]byte
	limiter         *limiter // per API key
	failures        *limiter // failed authentication, per client address
	known           *keySet
	stats           *requestStats
	mux             *http.ServeMux
	noAddress       sync.Once // warns that ClientIPHeader does not arrive
}

// New returns the complete HTTP API.
func New(o Options) http.Handler { return build(o) }

// NewSplit returns the API twice: public does not know the operator token, so that it is refused
// like any unknown key, and private is complete. They share rate limits and request counts.
func NewSplit(o Options) (public, private http.Handler) {
	full := build(o)
	o.OperatorToken = ""
	pub := build(o)
	pub.limiter, pub.failures, pub.known, pub.stats = full.limiter, full.failures, full.known, full.stats
	// Callers of the private address do not come through the host's proxy, so a header proves nothing.
	full.ClientIPHeader = ""
	return pub, full
}

func build(o Options) *server {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	s := &server{Options: o, stats: newRequestStats(), mux: http.NewServeMux()}
	if len(o.OperatorToken) >= MinOperatorToken {
		s.operatorEnabled, s.operatorHash = true, sha256.Sum256([]byte(o.OperatorToken))
	}
	if o.RateLimit > 0 {
		s.limiter, s.failures, s.known = newLimiter(o.RateLimit), newLimiter(o.RateLimit), newKeySet(maxKnown)
	}
	for _, rt := range s.routes() {
		s.mux.Handle(rt.method+" "+rt.path, s.route(rt))
	}
	if o.MCP != nil {
		s.mux.Handle("/mcp", s.route(route{path: "/mcp", timeout: batchTimeout, effect: store.Writes, handle: func(c *call) error {
			c.r.Body = http.MaxBytesReader(c.w, c.r.Body, maxBody)
			o.MCP.ServeHTTP(c.w, c.r)
			return nil
		}}))
	}
	return s
}

// Routes lists every "METHOD /path" of the JSON API and health checks, for documentation tests.
func Routes() []string {
	var out []string
	for _, rt := range (&server{}).routes() {
		out = append(out, rt.method+" "+rt.path)
	}
	return out
}

type access int

const (
	accessWorkspace access = iota // any credential, in a workspace
	accessPublic
	accessOperator // the operator token, outside any workspace
)

type route struct {
	method, path string
	access       access
	timeout      time.Duration // 0 means Options.Timeout
	effect       store.Effect
	handle       func(*call) error
}

const (
	defaultTimeout = 15 * time.Second
	readyTimeout   = 2 * time.Second
	batchTimeout   = 30 * time.Second
	receiptTimeout = time.Minute
	verifyTimeout  = 4*time.Minute + 30*time.Second // less than the server's write timeout
)

// call is one authenticated request.
type call struct {
	w     http.ResponseWriter
	r     *http.Request
	ctx   context.Context
	actor domain.Actor
}

func (c *call) id() string { return c.r.PathValue("id") }

// body decodes a required JSON object.
func (c *call) body(dst any) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	data, err := readBody(c.w, c.r)
	if err != nil {
		return err
	}
	return strictjson.Decode(data, dst)
}

// accountBody is body for an account. A null floor decodes like an absent one, so a caller who
// means "no floor" would get a success that did nothing.
func (c *call) accountBody(dst any) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	data, err := readBody(c.w, c.r)
	if err != nil {
		return err
	}
	if err := strictjson.Decode(data, dst); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return domain.Invalid("the input is not valid JSON")
	}
	if string(fields["floor"]) == "null" {
		return domain.Invalid(`floor must not be null: send "unbounded": true to remove the floor, or leave floor out`).With("field", "floor")
	}
	return nil
}

// optionalBody also accepts no body at all.
func (c *call) optionalBody(dst any) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	return c.readOptional(dst)
}

// readOptional is optionalBody for a route that also takes query parameters.
func (c *call) readOptional(dst any) error {
	data, err := readBody(c.w, c.r)
	if err != nil || len(data) == 0 {
		return err
	}
	return strictjson.Decode(data, dst)
}

func (c *call) noBody() error { return c.optionalBody(&struct{}{}) }

// noQuery rejects query parameters on routes that take none.
func (c *call) noQuery() error {
	q, err := parseQuery(c.r.URL.RawQuery)
	if err != nil {
		return err
	}
	return q.done()
}

func (s *server) route(rt route) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := infoFrom(r.Context())
		info.route, info.effect = rt.path, rt.effect
		timeout := cmp.Or(rt.timeout, s.Timeout, defaultTimeout)
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)
		c := &call{w: w, r: r, ctx: ctx}
		if rt.access != accessPublic {
			actor, err := s.authenticate(w, r, rt.access == accessWorkspace)
			info.actor = actor
			if err == nil && rt.access == accessOperator && !actor.Operator {
				err = domain.Forbidden("this endpoint needs the operator token")
			}
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			c.actor = actor
			c.ctx = context.WithValue(c.ctx, actorKey{}, actor)
			c.r = r.WithContext(c.ctx)
		}
		if err := rt.handle(c); err != nil {
			s.writeError(w, r, err)
		}
	})
}

func (s *server) checkRate(w http.ResponseWriter, a domain.Actor) error {
	key := a.KeyID
	if key == "" {
		key = a.WorkspaceID + "/" + a.ID()
	}
	return charge(w, s.limiter, key)
}

// charge takes one token of key, or refuses. A nil limiter allows everything.
func charge(w http.ResponseWriter, l *limiter, key string) error {
	if l == nil {
		return nil
	}
	wait, ok := l.allow(key)
	if ok {
		return nil
	}
	seconds := int(math.Ceil(wait.Seconds()))
	return domain.E(http.StatusTooManyRequests, domain.CodeRateLimited, "too many requests; wait and try again").
		With("retry_after_seconds", max(1, seconds))
}

type requestInfo struct {
	id     string
	route  string
	effect store.Effect
	actor  domain.Actor
}

type infoKey struct{}

func infoFrom(ctx context.Context) *requestInfo {
	if i, ok := ctx.Value(infoKey{}).(*requestInfo); ok {
		return i
	}
	return &requestInfo{}
}

// ServeHTTP gives every request an ID, one log line, panic recovery and JSON errors. The log
// has the route pattern rather than the URL, because paths and queries carry customer data.
func (s *server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	start := time.Now()
	info := &requestInfo{id: "req_" + strings.ToLower(rand.Text())}
	r = r.WithContext(context.WithValue(r.Context(), infoKey{}, info))
	w := &recorder{ResponseWriter: rw}
	h := w.Header()
	h.Set("X-Request-Id", info.id)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")

	defer func() {
		p := recover()
		aborted := p == http.ErrAbortHandler
		if p != nil && !aborted {
			s.Logger.Error("panic", "request_id", info.id, "route", info.route, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			if w.status == 0 {
				s.sendError(w, info, domain.Internal(nil))
			} else {
				aborted = true // part of a response went out; do not let it look complete
			}
		}
		level := slog.LevelInfo
		if info.route == "/healthz" || info.route == "/readyz" || info.route == "/metrics" {
			level = slog.LevelDebug
		}
		s.stats.observe(r.Method, info.route, w.status, time.Since(start))
		s.Logger.Log(r.Context(), level, "request", "request_id", info.id, "method", r.Method, "route", info.route,
			"status", w.status, "duration_ms", time.Since(start).Milliseconds(),
			"workspace_id", info.actor.WorkspaceID, "actor_id", info.actor.ID(), "key_id", info.actor.KeyID)
		if aborted {
			panic(http.ErrAbortHandler)
		}
	}()
	s.dispatch(w, r)
}

func (s *server) dispatch(w http.ResponseWriter, r *http.Request) {
	query, err := url.QueryUnescape(r.URL.RawQuery)
	if err != nil || !cleanText(query) || !cleanText(r.URL.Path) {
		s.writeError(w, r, domain.Invalid("the URL contains invalid characters"))
		return
	}
	if handler, pattern := s.mux.Handler(r); pattern == "" {
		// The mux answers in plain text; learn whether it is 404 or 405 and answer in JSON.
		probe := &probeWriter{header: http.Header{}}
		handler.ServeHTTP(probe, r)
		if allow := probe.header.Get("Allow"); probe.status == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", allow)
			s.writeError(w, r, domain.E(http.StatusMethodNotAllowed, domain.CodeInvalidRequest,
				"%s is not supported here; use %s", r.Method, allow))
			return
		}
		s.writeError(w, r, domain.E(http.StatusNotFound, domain.CodeNotFound, "there is no such endpoint"))
		return
	}
	s.mux.ServeHTTP(w, r)
}

func cleanText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

type errorBody struct {
	Code      domain.Code    `json:"code"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details"`
	RequestID string         `json:"request_id"`
}

func (s *server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	info := infoFrom(r.Context())
	e := domain.AsError(err)
	if e.Status < 400 || e.Status > 599 {
		e = domain.Internal(err)
	}
	if e.Status == http.StatusInternalServerError {
		if outage := store.Unavailable(err, info.effect); outage != nil {
			e = outage
		}
	}
	if e.Status >= 500 {
		level := slog.LevelError
		if errors.Is(r.Context().Err(), context.Canceled) {
			level = slog.LevelInfo // the client left; its cancelled query is not a fault
		}
		s.Logger.Log(r.Context(), level, "request failed", "request_id", info.id, "route", info.route, "code", string(e.Code), "error", err.Error())
	}
	s.sendError(w, info, e)
}

func (s *server) sendError(w http.ResponseWriter, info *requestInfo, e *domain.Error) {
	if e.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="ledgerforge"`)
	}
	if e.Status == http.StatusTooManyRequests || e.Status == http.StatusServiceUnavailable {
		wait, ok := e.Details["retry_after_seconds"].(int)
		if !ok {
			wait = store.RetryAfter
		}
		w.Header().Set("Retry-After", strconv.Itoa(wait))
	}
	body := errorBody{Code: e.Code, Message: e.Message, Details: e.Details, RequestID: info.id}
	if body.Details == nil {
		body.Details = map[string]any{}
	}
	if err := writeJSON(w, e.Status, map[string]errorBody{"error": body}); err != nil {
		s.Logger.Error("error details could not be encoded", "request_id", info.id, "error", err.Error())
		body.Details = map[string]any{}
		_ = writeJSON(w, e.Status, map[string]errorBody{"error": body})
	}
}

// recorder remembers the status for the log and for panic recovery.
type recorder struct {
	http.ResponseWriter
	status int
}

func (w *recorder) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *recorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *recorder) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

type probeWriter struct {
	header http.Header
	status int
}

func (p *probeWriter) Header() http.Header         { return p.header }
func (p *probeWriter) Write(b []byte) (int, error) { return len(b), nil }
func (p *probeWriter) WriteHeader(status int)      { p.status = status }
