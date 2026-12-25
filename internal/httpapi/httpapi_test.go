package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/servicetest"
)

const operatorToken = "operator-token-0123456789-0123456789"

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *syncBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

type fixture struct {
	t    *testing.T
	fake *servicetest.Fake
	h    http.Handler
	log  *syncBuffer
}

func setup(t *testing.T, change ...func(*Options)) *fixture {
	t.Helper()
	fake := servicetest.New()
	fake.Key("all", domain.AllScopes...)
	fake.Key("none")
	log := &syncBuffer{}
	o := Options{Ledger: fake, Agents: fake, Audit: fake, Webhooks: fake, OperatorToken: operatorToken,
		Logger: slog.New(slog.NewJSONHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	for _, f := range change {
		f(&o)
	}
	return &fixture{t: t, fake: fake, h: New(o), log: log}
}

func (f *fixture) do(method, target, token, body string, headers ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Header().Get("X-Request-Id") == "" {
		f.t.Errorf("%s %s: no request id", method, target)
	}
	return w
}

type errorReply struct {
	Error struct {
		Code      string         `json:"code"`
		Message   string         `json:"message"`
		Details   map[string]any `json:"details"`
		RequestID string         `json:"request_id"`
	} `json:"error"`
}

func (f *fixture) wantError(w *httptest.ResponseRecorder, status int, code domain.Code) errorReply {
	f.t.Helper()
	var e errorReply
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		f.t.Fatalf("not a JSON error: %q", w.Body)
	}
	if w.Code != status || e.Error.Code != string(code) {
		f.t.Errorf("got %d %s, want %d %s: %s", w.Code, e.Error.Code, status, code, w.Body)
	}
	if e.Error.RequestID != w.Header().Get("X-Request-Id") || e.Error.Message == "" || e.Error.Details == nil {
		f.t.Errorf("incomplete error: %s", w.Body)
	}
	return e
}

type routeCase struct {
	route, target, body string
	status              int
	method              string // the service method that must be called
	args                []any  // nil means not checked
	noScope             bool   // any credential may call it
	operator            bool
}

func ptr[T any](v T) *T { return &v }

var routeCases = []routeCase{
	{route: "GET /healthz", status: 200},
	{route: "GET /readyz", status: 200},
	{route: "GET /metrics", status: 200, operator: true},
	{route: "GET /v2/me", status: 200, method: "EffectivePolicy", args: []any{"prn_all"}, noScope: true},
	{route: "GET /v2/workspace", status: 200, method: "GetWorkspace", noScope: true},
	{route: "POST /v2/workspace/halt", body: `{"reason":"incident"}`, status: 200, method: "HaltWorkspace", args: []any{"incident"}},
	{route: "POST /v2/workspace/resume", status: 200, method: "ResumeWorkspace"},
	{route: "GET /v2/assets", status: 200, method: "ListAssets"},
	{route: "PUT /v2/assets/{code}", target: "/v2/assets/USD", body: `{"scale":0}`, status: 200, method: "PutAsset", args: []any{"USD", 0}},
	{route: "POST /v2/ledgers", body: `{"name":"main"}`, status: 201, method: "CreateLedger", args: []any{domain.CreateLedger{Name: "main"}}},
	{route: "GET /v2/ledgers", target: "/v2/ledgers?limit=3&cursor=abc", status: 200, method: "ListLedgers", args: []any{domain.ListOptions{Limit: 3, Cursor: "abc"}}},
	{route: "GET /v2/ledgers/{id}", target: "/v2/ledgers/led_1", status: 200, method: "GetLedger", args: []any{"led_1"}},
	{route: "POST /v2/accounts", body: `{"ledger_id":"led_1","asset":"USD","name":"Cash","floor":"-5"}`, status: 201, method: "CreateAccount",
		args: []any{domain.CreateAccount{LedgerID: "led_1", Asset: "USD", Name: "Cash", Floor: ptr(domain.NewAmount(-5))}}},
	{route: "GET /v2/accounts", target: "/v2/accounts?ledger_id=led_1&asset=USD&code=c&search=s", status: 200, method: "ListAccounts",
		args: []any{domain.AccountFilter{LedgerID: "led_1", Asset: "USD", Code: "c", Search: "s"}}},
	{route: "GET /v2/accounts/{id}", target: "/v2/accounts/@cash", status: 200, method: "GetAccount", args: []any{"@cash"}},
	{route: "PATCH /v2/accounts/{id}", target: "/v2/accounts/acc_1", body: `{"status":"frozen","unbounded":true}`, status: 200, method: "UpdateAccount",
		args: []any{"acc_1", domain.UpdateAccount{Status: ptr(domain.AccountFrozen), Unbounded: ptr(true)}}},
	{route: "GET /v2/accounts/{id}/balances", target: "/v2/accounts/acc_1/balances?at=2026-01-02T03:04:05Z", status: 200, method: "BalancesAt",
		args: []any{"acc_1", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}},
	{route: "GET /v2/accounts/{id}/entries", target: "/v2/accounts/acc_1/entries?limit=2", status: 200, method: "ListEntries", args: []any{"acc_1", domain.ListOptions{Limit: 2}}},
	{route: "POST /v2/transfers", body: `{"reference":"r1","source":"@a","destination":"@b","asset":"USD","amount":"1250"}`, status: 201, method: "CreateTransfer",
		args: []any{domain.CreateTransfer{Reference: "r1", Source: "@a", Destination: "@b", Asset: "USD", Amount: ptr(domain.NewAmount(1250))}}},
	{route: "GET /v2/transfers", target: "/v2/transfers?status=held&account_id=acc_1&initiated_by=prn_1&search=x&since=2026-01-01T00:00:00Z", status: 200, method: "ListTransfers",
		args: []any{domain.TransferFilter{Status: domain.StatusHeld, AccountID: "acc_1", InitiatedBy: "prn_1", Search: "x", Since: ptr(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))}}},
	{route: "GET /v2/transfers/{id}", target: "/v2/transfers/ref:a%2Fb", status: 200, method: "GetTransfer", args: []any{"ref:a/b"}},
	{route: "POST /v2/transfers/preview", body: `{"reference":"r1"}`, status: 200, method: "PreviewTransfer", args: []any{domain.CreateTransfer{Reference: "r1"}}},
	{route: "POST /v2/transfers/batch", body: `{"transfers":[{"reference":"r1"},{"reference":"r2"}]}`, status: 201, method: "CreateBatch",
		args: []any{[]domain.CreateTransfer{{Reference: "r1"}, {Reference: "r2"}}}},
	{route: "POST /v2/transfers/{id}/capture", target: "/v2/transfers/trf_1/capture", body: `{"reference":"cap-1","legs":[{"leg":0,"amount":"5"}],"keep_open":true}`, status: 200, method: "CaptureTransfer",
		args: []any{"trf_1", domain.CaptureTransfer{Reference: "cap-1", Legs: []domain.LegAmount{{Amount: domain.NewAmount(5)}}, KeepOpen: true}}},
	{route: "POST /v2/transfers/{id}/release", target: "/v2/transfers/trf_1/release", status: 200, method: "ReleaseTransfer", args: []any{"trf_1"}},
	{route: "POST /v2/transfers/{id}/reverse", target: "/v2/transfers/trf_1/reverse", body: `{"reference":"rev"}`, status: 201, method: "ReverseTransfer",
		args: []any{"trf_1", domain.ReverseTransfer{Reference: "rev"}}},
	{route: "POST /v2/transfers/{id}/reverse/preview", target: "/v2/transfers/trf_1/reverse/preview", status: 200, method: "PreviewReversal", args: []any{"trf_1", domain.ReverseTransfer{}}},
	{route: "GET /v2/transfers/{id}/receipts", target: "/v2/transfers/trf_1/receipts", status: 200, method: "TransferReceipts", args: []any{"trf_1"}},
	{route: "POST /v2/agents", body: `{"name":"buyer","scopes":["transfers:write"],"policy":{"rules":[{"asset":"USD","max_transfer":"100"}]}}`, status: 201, method: "CreatePrincipal",
		args: []any{domain.CreatePrincipal{Name: "buyer", Scopes: []string{"transfers:write"}, Policy: &domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD", MaxTransfer: ptr(domain.NewAmount(100))}}}}}},
	{route: "GET /v2/agents", target: "/v2/agents?kind=agent&parent_id=p&root_id=r", status: 200, method: "ListPrincipals",
		args: []any{domain.PrincipalFilter{Kind: domain.PrincipalAgent, ParentID: "p", RootID: "r"}}},
	{route: "GET /v2/agents/{id}", target: "/v2/agents/prn_1", status: 200, method: "GetPrincipal", args: []any{"prn_1"}},
	{route: "POST /v2/agents/{id}/freeze", target: "/v2/agents/prn_1/freeze", body: `{"reason":"odd"}`, status: 200, method: "FreezePrincipal", args: []any{"prn_1", "odd"}},
	{route: "POST /v2/agents/{id}/unfreeze", target: "/v2/agents/prn_1/unfreeze", status: 200, method: "UnfreezePrincipal", args: []any{"prn_1"}},
	{route: "POST /v2/agents/{id}/revoke", target: "/v2/agents/prn_1/revoke", body: `{}`, status: 200, method: "RevokePrincipal", args: []any{"prn_1"}},
	{route: "POST /v2/agents/{id}/keys", target: "/v2/agents/prn_1/keys", body: `{"name":"ci"}`, status: 201, method: "CreateKey", args: []any{"prn_1", domain.CreateKey{Name: "ci"}}},
	{route: "GET /v2/agents/{id}/keys", target: "/v2/agents/prn_1/keys", status: 200, method: "ListKeys", args: []any{"prn_1"}},
	{route: "DELETE /v2/keys/{id}", target: "/v2/keys/key_1", status: 200, method: "RevokeKey", args: []any{"key_1"}},
	{route: "GET /v2/agents/{id}/policy", target: "/v2/agents/prn_1/policy", status: 200, method: "GetPolicy", args: []any{"prn_1"}},
	{route: "PUT /v2/agents/{id}/policy", target: "/v2/agents/prn_1/policy", body: `{"rules":[],"require_intent":true}`, status: 200, method: "PutPolicy",
		args: []any{"prn_1", domain.PolicyDocument{Rules: []domain.Rule{}, RequireIntent: true}, (*int64)(nil)}},
	{route: "PUT /v2/agents/{id}/policy", target: "/v2/agents/prn_1/policy", body: `{"rules":[],"expected_version":0}`, status: 200, method: "PutPolicy",
		args: []any{"prn_1", domain.PolicyDocument{Rules: []domain.Rule{}}, new(int64)}},
	{route: "DELETE /v2/agents/{id}/policy", target: "/v2/agents/prn_1/policy", status: 204, method: "DeletePolicy", args: []any{"prn_1", (*int64)(nil)}},
	{route: "DELETE /v2/agents/{id}/policy", target: "/v2/agents/prn_1/policy?expected_version=3", status: 204, method: "DeletePolicy", args: []any{"prn_1", new(int64(3))}},
	{route: "GET /v2/agents/{id}/effective-policy", target: "/v2/agents/prn_1/effective-policy", status: 200, method: "EffectivePolicy", args: []any{"prn_1"}, noScope: true},
	{route: "GET /v2/admissions", target: "/v2/admissions?principal_id=p&decision=denied", status: 200, method: "ListAdmissions",
		args: []any{domain.AdmissionFilter{PrincipalID: "p", Decision: domain.DecisionDenied}}},
	{route: "GET /v2/approvals", target: "/v2/approvals?status=pending&requested_by=p", status: 200, method: "ListApprovals",
		args: []any{domain.ApprovalFilter{Status: domain.ApprovalPending, RequestedBy: "p"}}},
	{route: "GET /v2/approvals/{id}", target: "/v2/approvals/apr_1", status: 200, method: "GetApproval", args: []any{"apr_1"}},
	{route: "POST /v2/approvals/{id}/approve", target: "/v2/approvals/apr_1/approve", body: `{"reason":"ok"}`, status: 200, method: "DecideApproval",
		args: []any{"apr_1", domain.DecideApproval{Approve: true, Reason: "ok"}}},
	{route: "POST /v2/approvals/{id}/reject", target: "/v2/approvals/apr_1/reject", status: 200, method: "DecideApproval", args: []any{"apr_1", domain.DecideApproval{}}},
	{route: "GET /v2/events", target: "/v2/events?type=transfer.*&subject_id=s&actor_id=a", status: 200, method: "ListEvents",
		args: []any{domain.EventFilter{Type: "transfer.*", SubjectID: "s", ActorID: "a"}}},
	{route: "GET /v2/audit/status", status: 200, method: "Status"},
	{route: "GET /v2/audit/checkpoints", status: 200, method: "ListCheckpoints"},
	{route: "POST /v2/audit/verify", body: `{"anchor":[{"workspace_id":"wsp_1","from_seq":1,"to_seq":2,"merkle_root":"","head_hash":"","created_at":"2026-01-01T00:00:00Z"}]}`, status: 200, method: "Verify",
		args: []any{[]domain.Checkpoint{{WorkspaceID: "wsp_1", FromSeq: 1, ToSeq: 2, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}}}},
	{route: "POST /v2/webhooks", body: `{"url":"https://example.com","event_types":["transfer.posted"]}`, status: 201, method: "CreateEndpoint",
		args: []any{domain.CreateWebhook{URL: "https://example.com", EventTypes: []string{"transfer.posted"}}}},
	{route: "GET /v2/webhooks", status: 200, method: "ListEndpoints"},
	{route: "PATCH /v2/webhooks/{id}", target: "/v2/webhooks/whk_1", body: `{"enabled":false}`, status: 200, method: "SetEndpointEnabled", args: []any{"whk_1", false}},
	{route: "GET /v2/webhooks/{id}/deliveries", target: "/v2/webhooks/whk_1/deliveries", status: 200, method: "ListDeliveries", args: []any{"whk_1", domain.ListOptions{}}},
	{route: "POST /v2/webhook-deliveries/{id}/redeliver", target: "/v2/webhook-deliveries/whd_1/redeliver", status: 200, method: "Redeliver", args: []any{"whd_1"}},
	{route: "POST /v2/operator/workspaces", body: `{"name":"acme","metadata":{"n":12345678901234567890}}`, status: 201, method: "CreateWorkspace",
		args: []any{"acme", domain.Metadata{"n": json.Number("12345678901234567890")}}, operator: true},
	{route: "GET /v2/operator/workspaces", status: 200, method: "ListWorkspaces", operator: true},
	{route: "GET /v2/operator/workspaces/{id}/usage", target: "/v2/operator/workspaces/wsp_9/usage?from=2026-01-01T00:00:00Z&to=2026-02-01T00:00:00Z", status: 200, method: "Usage",
		args: []any{"wsp_9", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)}, operator: true},
}

func (rc routeCase) request() (method, target string) {
	method, path, _ := strings.Cut(rc.route, " ")
	if rc.target != "" {
		path = rc.target
	}
	return method, path
}

func TestEveryRouteIsCovered(t *testing.T) {
	var covered []string
	for _, rc := range routeCases {
		covered = append(covered, rc.route)
	}
	want := Routes()
	slices.Sort(covered)
	covered = slices.Compact(covered)
	slices.Sort(want)
	if !slices.Equal(covered, want) {
		t.Errorf("route cases and routes differ:\n%v\n%v", covered, want)
	}
}

func TestRoutes(t *testing.T) {
	for _, rc := range routeCases {
		t.Run(rc.route, func(t *testing.T) {
			f := setup(t)
			method, target := rc.request()
			token := "all"
			if rc.operator {
				token = operatorToken
			}
			w := f.do(method, target, token, rc.body)
			if w.Code != rc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, rc.status, w.Body)
			}
			if rc.status != 204 && rc.route != "GET /metrics" && w.Header().Get("Content-Type") != "application/json" {
				t.Errorf("content type %q", w.Header().Get("Content-Type"))
			}
			if rc.method != "" {
				call, ok := f.fake.Last(rc.method)
				if !ok {
					t.Fatalf("%s was not called: %v", rc.method, f.fake.Calls())
				}
				if rc.args != nil && !reflect.DeepEqual(call.Args, rc.args) {
					t.Errorf("args %#v, want %#v", call.Args, rc.args)
				}
				if call.Actor.Operator != rc.operator || (!rc.operator && call.Actor.Principal.ID != "prn_all") {
					t.Errorf("wrong actor %+v", call.Actor)
				}
			}
			// Public routes need nothing; all others refuse a missing credential.
			if rc.method == "" {
				return
			}
			f.wantError(f.do(method, target, "", rc.body), 401, domain.CodeUnauthenticated)
			f.wantError(f.do(method, target, "wrong", rc.body), 401, domain.CodeUnauthenticated)
			w = f.do(method, target, "none", rc.body)
			switch {
			case rc.noScope && w.Code != rc.status:
				t.Errorf("without scopes: %d %s", w.Code, w.Body)
			case !rc.noScope:
				f.wantError(w, 403, domain.CodeForbidden)
			}
			f.fake.Errors[rc.method] = domain.NotFound("thing", "x")
			f.wantError(f.do(method, target, token, rc.body), 404, domain.CodeNotFound)
		})
	}
}

func TestTransferStatuses(t *testing.T) {
	for _, target := range []string{"/v2/transfers", "/v2/transfers/trf_1/reverse"} {
		name := "CreateTransfer"
		if strings.HasSuffix(target, "reverse") {
			name = "ReverseTransfer"
		}
		for _, tc := range []struct {
			status   domain.TransferStatus
			replayed bool
			want     int
		}{
			{domain.StatusPosted, false, 201}, {domain.StatusHeld, false, 201}, {domain.StatusScheduled, false, 201},
			{domain.StatusAwaitingApproval, false, 202}, {domain.StatusPosted, true, 200}, {domain.StatusAwaitingApproval, true, 200},
		} {
			f := setup(t)
			f.fake.Results[name], f.fake.Replayed = domain.Transfer{ID: "trf_1", Status: tc.status}, tc.replayed
			w := f.do("POST", target, "all", `{"reference":"r"}`)
			if w.Code != tc.want || (w.Header().Get("Idempotent-Replayed") == "true") != tc.replayed {
				t.Errorf("%s %+v: got %d, header %q", target, tc, w.Code, w.Header().Get("Idempotent-Replayed"))
			}
		}
	}
}

func TestListShape(t *testing.T) {
	f := setup(t)
	if got := strings.TrimSpace(f.do("GET", "/v2/ledgers", "all", "").Body.String()); got != `{"data":[],"next_cursor":""}` {
		t.Errorf("empty list: %s", got)
	}
	f.fake.Results["ListAssets"] = []domain.Asset{{Code: "USD", Scale: 2}}
	f.fake.Results["ListLedgers"] = domain.Page[domain.Ledger]{Data: []domain.Ledger{{ID: "led_1"}}, NextCursor: "n"}
	if got := f.do("GET", "/v2/assets", "all", "").Body.String(); !strings.Contains(got, `"USD"`) || !strings.Contains(got, `"next_cursor":""`) {
		t.Errorf("assets: %s", got)
	}
	if got := f.do("GET", "/v2/ledgers", "all", "").Body.String(); !strings.Contains(got, `"next_cursor":"n"`) {
		t.Errorf("ledgers: %s", got)
	}
}

func TestEventPayloadBytesAreKept(t *testing.T) {
	f := setup(t)
	payload := `{"note":"\u003ca\u003e \u0026","z":1,"a":2}`
	f.fake.Results["TransferReceipts"] = []domain.Receipt{{Event: domain.Event{Payload: json.RawMessage(payload)}}}
	if got := f.do("GET", "/v2/transfers/trf_1/receipts", "all", "").Body.String(); !strings.Contains(got, payload) {
		t.Errorf("payload changed: %s", got)
	}
}

func TestLiveBalances(t *testing.T) {
	f := setup(t)
	f.fake.Results["GetAccount"] = domain.Account{Balances: domain.Balances{HeldDebits: domain.NewAmount(7)}}
	if got := f.do("GET", "/v2/accounts/acc_1/balances", "all", "").Body.String(); !strings.Contains(got, `"held_debits":"7"`) {
		t.Errorf("got %s", got)
	}
}

func TestMalformedBodies(t *testing.T) {
	valid := `{"reference":"r","source":"@a","destination":"@b","asset":"USD","amount":"1"}`
	cases := map[string]string{
		"empty":                 ``,
		"spaces":                `  `,
		"not json":              `hello`,
		"truncated":             `{"reference":"r"`,
		"null":                  `null`,
		"array":                 `[]`,
		"string":                `"x"`,
		"trailing object":       valid + `{}`,
		"trailing text":         valid + ` x`,
		"trailing brace":        valid + `}`,
		"unknown field":         `{"reference":"r","amuont":"1"}`,
		"wrong case":            `{"Reference":"r"}`,
		"nested unknown":        `{"legs":[{"source":"a","fee":"1"}]}`,
		"unknown in intent":     `{"intent":{"why":"x"}}`,
		"duplicate":             `{"amount":"1","amount":"2"}`,
		"escaped duplicate":     `{"amount":"1","\u0061mount":"2"}`,
		"nested duplicate":      `{"legs":[{"amount":"1","amount":"2"}]}`,
		"duplicate in metadata": `{"metadata":{"a":{"b":1,"b":2}}}`,
		"numeric amount":        `{"amount":1250}`,
		"float amount":          `{"amount":12.5}`,
		"decimal string":        `{"amount":"12.50"}`,
		"exponent amount":       `{"amount":"1e3"}`,
		"leading zero":          `{"amount":"01"}`,
		"plus sign":             `{"amount":"+1"}`,
		"padded amount":         `{"amount":" 1"}`,
		"empty amount":          `{"amount":""}`,
		"long amount":           `{"amount":"` + strings.Repeat("9", 37) + `"}`,
		"boolean amount":        `{"amount":true}`,
		"object amount":         `{"amount":{}}`,
		"null leg amount":       `{"legs":[{"amount":null}]}`,
		"wrong type":            `{"reference":5}`,
		"legs as object":        `{"legs":{}}`,
		"bad time":              `{"execute_at":"tomorrow"}`,
		"numeric time":          `{"execute_at":5}`,
		"nul character":         `{"reference":"a\u0000b"}`,
		"nul in metadata key":   `{"metadata":{"a\u0000":1}}`,
		"invalid utf-8":         "{\"reference\":\"\xff\"}",
		"huge exponent":         `{"metadata":{"a":1e999999}}`,
		"too deep":              `{"metadata":{"a":` + strings.Repeat("[", 100) + strings.Repeat("]", 100) + `}}`,
		"extreme depth":         `{"metadata":{"a":` + strings.Repeat("[", 200_000),
		"comment":               `{/*x*/"reference":"r"}`,
		"single quotes":         `{'reference':'r'}`,
		"trailing comma":        `{"reference":"r",}`,
		"missing comma":         `{"reference":"r" "source":"a"}`,
		"byte order mark":       "\ufeff" + valid,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.wantError(f.do("POST", "/v2/transfers", "all", body), 400, domain.CodeInvalidRequest)
			if _, called := f.fake.Last("CreateTransfer"); called {
				t.Error("the service was called")
			}
		})
	}

	f := setup(t)
	e := f.wantError(f.do("POST", "/v2/transfers", "all", `{"legs":[{"amount":"1"},{"amount":5}]}`), 400, domain.CodeInvalidRequest)
	if e.Error.Details["field"] != "legs[1].amount" {
		t.Errorf("field %v", e.Error.Details)
	}
	f.wantError(f.do("POST", "/v2/transfers", "all", `{"description":"`+strings.Repeat("x", maxBody)+`"}`), 413, domain.CodePayloadTooLarge)
	f.wantError(f.do("POST", "/v2/transfers/trf_1/release", "all", `{"force":true}`), 400, domain.CodeInvalidRequest)
	f.wantError(f.do("PUT", "/v2/assets/USD", "all", `{}`), 400, domain.CodeInvalidRequest)
	f.wantError(f.do("PUT", "/v2/assets/USD", "all", `{"scale":1.5}`), 400, domain.CodeInvalidRequest)
	f.wantError(f.do("PATCH", "/v2/webhooks/whk_1", "all", `{}`), 400, domain.CodeInvalidRequest)
	if w := f.do("POST", "/v2/transfers", "all", " "+valid+"\n"); w.Code != 201 {
		t.Errorf("surrounding whitespace: %d %s", w.Code, w.Body)
	}
}

func TestMalformedURLs(t *testing.T) {
	f := setup(t)
	for _, target := range []string{
		"/v2/ledgers?limit=x", "/v2/ledgers?limit=0", "/v2/ledgers?limit=-1", "/v2/ledgers?limit=1&limit=2", "/v2/ledgers?lmit=1",
		"/v2/ledgers?limit=99999999999999999999", "/v2/ledgers?cursor=%00", "/v2/ledgers?cursor=%ff", "/v2/ledgers?cursor=%zz", "/v2/ledgers?a;b",
		"/v2/transfers?status=done", "/v2/transfers?since=yesterday", "/v2/agents?kind=robot", "/v2/approvals?status=x",
		"/v2/admissions?decision=x", "/v2/accounts/a%00b", "/v2/accounts/%ff", "/v2/accounts/acc_1?expand=x", "/v2/accounts/acc_1/balances?at=now",
		"/v2/me?x=1",
	} {
		f.wantError(f.do("GET", target, "all", ""), 400, domain.CodeInvalidRequest)
	}
	f.wantError(f.do("POST", "/v2/transfers?dry_run=true", "all", `{"reference":"r"}`), 400, domain.CodeInvalidRequest)
	base := "/v2/operator/workspaces/wsp_1/usage"
	for _, q := range []string{"", "?from=2026-01-01T00:00:00Z", "?from=2026-01-01T00:00:00Z&to=2026-01-01T00:00:00Z"} {
		f.wantError(f.do("GET", base+q, operatorToken, ""), 400, domain.CodeInvalidRequest)
	}
	for _, target := range []string{"/", "/v2", "/v2/nothing", "/v2/transfers/a/b/c", "/mcp"} {
		f.wantError(f.do("GET", target, "all", ""), 404, domain.CodeNotFound)
	}
	w := f.do("DELETE", "/v2/transfers", "all", "")
	f.wantError(w, 405, domain.CodeInvalidRequest)
	if !strings.Contains(w.Header().Get("Allow"), "POST") {
		t.Errorf("Allow %q", w.Header().Get("Allow"))
	}
}

func actAs(v string) string { return base64.RawURLEncoding.EncodeToString([]byte(v)) }

const person = `{"id":"user_1","name":"Ada Secretname","scopes":["approvals:decide"]}`

func TestCredentialHeaders(t *testing.T) {
	f := setup(t)
	for _, value := range []string{"", "all", "Basic all", "Bearer", "Bearer ", "Bearer  all", "Bearer all extra", "Bearer all,none"} {
		f.wantError(f.do("GET", "/v2/me", "", "", "Authorization", value), 401, domain.CodeUnauthenticated)
	}
	w := f.do("GET", "/v2/me", "all", "", "Authorization", "Bearer none")
	f.wantError(w, 401, domain.CodeUnauthenticated)
	if w.Header().Get("WWW-Authenticate") == "" {
		t.Error("no WWW-Authenticate")
	}
	if w := f.do("GET", "/v2/me", "", "", "Authorization", "bearer all"); w.Code != 200 {
		t.Errorf("the scheme is case-insensitive, got %d", w.Code)
	}

	// Ordinary keys can never use operator headers, whatever they contain.
	for _, h := range [][]string{
		{headerWorkspace, "wsp_1"}, {headerWorkspace, "wsp_2"}, {headerWorkspace, ""}, {headerActAs, actAs(person)}, {headerActAs, ""},
		{"ledgerforge-workspace", "wsp_2"}, {headerWorkspace, "wsp_2", headerActAs, actAs(person)},
	} {
		f.wantError(f.do("GET", "/v2/workspace", "all", "", h...), 403, domain.CodeForbidden)
	}
	f.wantError(f.do("GET", "/v2/workspace", "wrong", "", headerWorkspace, "wsp_1"), 401, domain.CodeUnauthenticated)
	if n := len(f.fake.Calls()); n != 1 { // only the successful /v2/me
		t.Errorf("%d service calls: %v", n, f.fake.Calls())
	}
}

func TestOperator(t *testing.T) {
	f := setup(t)
	ok := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Errorf("status %d, want %d: %s", w.Code, status, w.Body)
		}
	}
	invalid := func(headers ...string) {
		t.Helper()
		w := f.do("GET", "/v2/ledgers", operatorToken, "", headers...)
		f.wantError(w, 400, domain.CodeInvalidRequest)
		if strings.Contains(w.Body.String(), "Secretname") {
			t.Error("the reply repeats Act-As contents")
		}
	}
	invalid()
	invalid(headerActAs, actAs(person))
	invalid(headerWorkspace, "")
	invalid(headerWorkspace, "a b")
	invalid(headerWorkspace, "wsp_1", headerWorkspace, "wsp_2")
	invalid(headerWorkspace, "wsp_1", headerActAs, actAs(person), headerActAs, actAs(person))
	for _, v := range []string{"", "%%%", actAs(`x`), actAs(`{}`), actAs(`null`), actAs(person + person), person,
		actAs(`{"id":"","name":"Ada Secretname","scopes":[]}`), actAs(`{"id":"u","name":"Ada Secretname"}`),
		actAs(`{"id":"u","name":"Ada Secretname","scopes":["root"]}`), actAs(`{"id":"u","name":"Ada Secretname","scopes":[],"operator":true}`),
		actAs(`{"id":"u","id":"v","name":"Ada Secretname","scopes":[]}`), actAs(`{"id":"` + strings.Repeat("x", maxActAs) + `","name":"n","scopes":[]}`),
	} {
		invalid(headerWorkspace, "wsp_1", headerActAs, v)
	}
	if _, called := f.fake.Last("ActAsHuman"); called {
		t.Error("ActAsHuman was called for an invalid header")
	}

	ok(f.do("GET", "/v2/ledgers", operatorToken, "", headerWorkspace, "wsp_7"), 200)
	call, _ := f.fake.Last("ListLedgers")
	if !call.Actor.Operator || call.Actor.WorkspaceID != "wsp_7" || call.Actor.Principal.ID != "" {
		t.Errorf("operator actor %+v", call.Actor)
	}
	w := f.do("GET", "/v2/me", operatorToken, "", headerWorkspace, "wsp_7")
	ok(w, 200)
	if !strings.Contains(w.Body.String(), `"operator":true,"principal":null`) {
		t.Errorf("me: %s", w.Body)
	}

	human := []string{headerWorkspace, "wsp_7", headerActAs, actAs(person)}
	ok(f.do("POST", "/v2/approvals/apr_1/approve", operatorToken, "", human...), 200)
	call, _ = f.fake.Last("DecideApproval")
	if call.Actor.Operator || call.Actor.Principal.ExternalID != "user_1" || call.Actor.WorkspaceID != "wsp_7" {
		t.Errorf("human actor %+v", call.Actor)
	}
	padded := base64.URLEncoding.EncodeToString([]byte(person))
	ok(f.do("POST", "/v2/approvals/apr_1/approve", operatorToken, "", headerWorkspace, "wsp_7", headerActAs, padded), 200)
	// A person has only the scopes that were given, and is not an operator.
	f.wantError(f.do("GET", "/v2/ledgers", operatorToken, "", human...), 403, domain.CodeForbidden)
	f.wantError(f.do("GET", "/v2/operator/workspaces", operatorToken, "", human...), 403, domain.CodeForbidden)

	f.fake.Errors["GetWorkspace"] = domain.NotFound("workspace", "wsp_7")
	f.wantError(f.do("GET", "/v2/ledgers", operatorToken, "", headerWorkspace, "wsp_7"), 404, domain.CodeNotFound)

	for _, token := range []string{operatorToken[:len(operatorToken)-1], operatorToken + "x", strings.ToUpper(operatorToken)} {
		f.wantError(f.do("GET", "/v2/operator/workspaces", token, ""), 401, domain.CodeUnauthenticated)
	}
	short := setup(t, func(o *Options) { o.OperatorToken = "short" })
	short.wantError(short.do("GET", "/v2/operator/workspaces", "short", ""), 401, domain.CodeUnauthenticated)
}

func TestErrorMapping(t *testing.T) {
	refusal := domain.Denied(domain.CodePolicyDailyLimit, "over the daily limit").With("limit", domain.NewAmount(100)).With("rule", "daily_limit")
	for _, tc := range []struct {
		err    error
		status int
		code   domain.Code
	}{
		{refusal, 403, domain.CodePolicyDailyLimit},
		{fmt.Errorf("create: %w", refusal), 403, domain.CodePolicyDailyLimit},
		{domain.E(409, domain.CodeReferenceConflict, "used"), 409, domain.CodeReferenceConflict},
		{domain.E(422, domain.CodeInsufficientFunds, "short"), 422, domain.CodeInsufficientFunds},
		{domain.Internal(errors.New("secret-cause")), 500, domain.CodeInternal},
		{errors.New("secret-cause"), 500, domain.CodeInternal},
		{&domain.Error{Code: domain.CodeConflict, Message: "secret-cause"}, 500, domain.CodeInternal},
	} {
		f := setup(t)
		f.fake.Errors["CreateTransfer"] = tc.err
		w := f.do("POST", "/v2/transfers", "all", `{"reference":"body-secret"}`)
		e := f.wantError(w, tc.status, tc.code)
		if tc.code == domain.CodePolicyDailyLimit && (e.Error.Details["limit"] != "100" || e.Error.Details["rule"] != "daily_limit") {
			t.Errorf("details %v", e.Error.Details)
		}
		if tc.status == 500 {
			if strings.Contains(w.Body.String(), "secret-cause") {
				t.Error("the cause was sent to the client")
			}
			if !strings.Contains(f.log.String(), "secret-cause") || !strings.Contains(f.log.String(), e.Error.RequestID) {
				t.Errorf("the cause was not logged: %s", f.log)
			}
		}
	}
}

func TestReadiness(t *testing.T) {
	f := setup(t, func(o *Options) { o.Ready = func(context.Context) error { return errors.New("dial db-secret") } })
	w := f.do("GET", "/readyz", "", "")
	f.wantError(w, 503, domain.CodeUnavailable)
	if strings.Contains(w.Body.String(), "db-secret") || !strings.Contains(f.log.String(), "db-secret") {
		t.Error("the cause belongs in the log only")
	}
	if w := f.do("GET", "/healthz", "", ""); w.Code != 200 {
		t.Errorf("healthz %d", w.Code)
	}
}

func TestPanic(t *testing.T) {
	f := setup(t)
	f.fake.Panics["GetLedger"] = "boom"
	w := f.do("GET", "/v2/ledgers/led_1", "all", "")
	e := f.wantError(w, 500, domain.CodeInternal)
	if log := f.log.String(); strings.Contains(w.Body.String(), "boom") || !strings.Contains(log, "boom") || !strings.Contains(log, e.Error.RequestID) {
		t.Errorf("panic handling: %s / %s", w.Body, log)
	}
	if w := f.do("GET", "/v2/me", "all", ""); w.Code != 200 {
		t.Errorf("after a panic: %d", w.Code)
	}

	// A panic after output started must break the connection, not end the response neatly.
	f = setup(t, func(o *Options) {
		o.MCP = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "partial")
			_ = http.NewResponseController(w).Flush()
			panic("late")
		})
	})
	srv := httptest.NewServer(f.h)
	defer srv.Close()
	r, _ := http.NewRequest("POST", srv.URL+"/mcp", nil)
	r.Header.Set("Authorization", "Bearer all")
	resp, err := srv.Client().Do(r)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Error("the response looked complete")
	}
}

func TestLogsHoldNoSecrets(t *testing.T) {
	f := setup(t)
	f.fake.Key("lfk_topsecretkey", domain.AllScopes...)
	f.fake.Keys["lfk_topsecretkey"] = domain.Actor{WorkspaceID: "wsp_1", KeyID: "key_1", Principal: domain.Principal{ID: "prn_1", Scopes: domain.AllScopes}}
	f.do("POST", "/v2/transfers", "lfk_topsecretkey", `{"reference":"body-secret"}`)
	f.do("POST", "/v2/transfers", "lfk_topsecretkey", `{"body-secret":1}`)
	f.do("GET", "/v2/transfers/ref:path-secret?q=query-secret", "lfk_topsecretkey", "")
	f.do("GET", "/v2/me", "lfk_badsecretkey", "")
	header := actAs(person)
	f.do("POST", "/v2/approvals/a/approve", operatorToken, "", headerWorkspace, "wsp_1", headerActAs, header)
	f.do("POST", "/v2/approvals/a/approve", operatorToken, "", headerWorkspace, "wsp_1", headerActAs, header+"!")
	log := f.log.String()
	for _, secret := range []string{"secretkey", "body-secret", "path-secret", "query-secret", "Secretname", "user_1", header, operatorToken} {
		if strings.Contains(log, secret) {
			t.Errorf("the log contains %q:\n%s", secret, log)
		}
	}
	if strings.Count(log, `"msg":"request"`) != 6 || !strings.Contains(log, `"route":"/v2/transfers/{id}"`) || !strings.Contains(log, `"actor_id":"prn_1"`) {
		t.Errorf("log lines: %s", log)
	}
}

func TestRateLimit(t *testing.T) {
	f := setup(t, func(o *Options) { o.RateLimit = 1 })
	for i := range 2 {
		if w := f.do("GET", "/v2/me", "all", ""); w.Code != 200 {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	w := f.do("GET", "/v2/me", "all", "")
	f.wantError(w, 429, domain.CodeRateLimited)
	if w.Header().Get("Retry-After") != "1" {
		t.Errorf("Retry-After %q", w.Header().Get("Retry-After"))
	}
	if w := f.do("GET", "/v2/me", "none", ""); w.Code != 200 {
		t.Errorf("another key is limited too: %d", w.Code)
	}

	now := time.Unix(1000, 0)
	l := newLimiter(2)
	l.now = func() time.Time { return now }
	for range 4 {
		if _, ok := l.allow("a"); !ok {
			t.Fatal("the burst is too small")
		}
	}
	if wait, ok := l.allow("a"); ok || wait != 500*time.Millisecond {
		t.Errorf("wait %v %v", wait, ok)
	}
	now = now.Add(500 * time.Millisecond)
	if _, ok := l.allow("a"); !ok {
		t.Error("no refill")
	}
	now = now.Add(time.Hour)
	l.allow("b")
	if len(l.buckets) != 1 {
		t.Errorf("idle buckets are kept: %d", len(l.buckets))
	}
}

func TestMCPMount(t *testing.T) {
	f := setup(t, func(o *Options) {
		o.MCP = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a, ok := ActorFrom(r.Context())
			_, err := io.ReadAll(r.Body)
			fmt.Fprintf(w, "%s %t %t", a.Principal.ID, ok, err != nil)
		})
	})
	f.wantError(f.do("POST", "/mcp", "", "{}"), 401, domain.CodeUnauthenticated)
	f.wantError(f.do("POST", "/mcp", operatorToken, "{}"), 400, domain.CodeInvalidRequest)
	if got := f.do("POST", "/mcp", "all", "{}").Body.String(); got != "prn_all true false" {
		t.Errorf("got %q", got)
	}
	if got := f.do("POST", "/mcp", "all", strings.Repeat("x", maxBody+1)).Body.String(); !strings.HasSuffix(got, "true") {
		t.Errorf("the body limit does not apply: %q", got)
	}
}

func TestInterruptedBody(t *testing.T) {
	// A body read error is a client error, not an internal one.
	f := setup(t)
	r := httptest.NewRequest("POST", "/v2/transfers", io.MultiReader(strings.NewReader(`{"a`), errReader{}))
	r.Header.Set("Authorization", "Bearer all")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	f.wantError(w, 400, domain.CodeInvalidRequest)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
