package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
	"github.com/devaccuracy/ledgerforge/v2/internal/mcp"
	"github.com/devaccuracy/ledgerforge/v2/internal/servicetest"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type fixture struct {
	t    *testing.T
	fake *servicetest.Fake
	url  string
	log  *syncBuffer
}

// setup serves MCP behind the real HTTP middleware.
func setup(t *testing.T) *fixture {
	fake := servicetest.New()
	fake.Key("reader", domain.ScopeLedgerRead, domain.ScopeTransfersRead, domain.ScopeApprovalsRead, domain.ScopeAuditRead, domain.ScopeAgentsRead)
	fake.Key("writer", domain.ScopeAll)
	fake.Key("payer", domain.ScopeTransfersRead, domain.ScopeTransfersWrite)
	log := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(log, nil))
	srv := httptest.NewServer(httpapi.New(httpapi.Options{Ledger: fake, Agents: fake, Audit: fake, Webhooks: fake, Logger: logger,
		MCP: mcp.New(mcp.Options{Ledger: fake, Agents: fake, Audit: fake, Actor: httpapi.ActorFrom, Logger: logger, Version: "test"})}))
	t.Cleanup(srv.Close)
	return &fixture{t: t, fake: fake, url: srv.URL + "/mcp", log: log}
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func (f *fixture) connect(key string) (*sdk.ClientSession, error) {
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	return client.Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: f.url, HTTPClient: &http.Client{Transport: bearer(key)}, MaxRetries: -1}, nil)
}

func (f *fixture) session(key string) *sdk.ClientSession {
	f.t.Helper()
	s, err := f.connect(key)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { s.Close() })
	return s
}

type reply struct {
	Outcome  string         `json:"outcome"`
	Next     string         `json:"next"`
	Replayed bool           `json:"replayed"`
	Transfer map[string]any `json:"transfer"`
	Error    *struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
	NotShown []struct{ Part, Reason string } `json:"not_shown"`
	raw      string
}

func (f *fixture) call(s *sdk.ClientSession, tool string, args any) reply {
	f.t.Helper()
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		f.t.Fatalf("%s: %v", tool, err)
	}
	text := res.Content[0].(*sdk.TextContent).Text
	var out reply
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		f.t.Fatalf("%s returned %q: %v", tool, text, err)
	}
	out.raw = text
	if tool == "preview_transfer" && !res.IsError {
		out.Error = nil // a preview reports a would-be failure as its answer
	}
	if res.IsError != (out.Error != nil) {
		f.t.Errorf("%s: isError %v but %s", tool, res.IsError, text)
	}
	if out.Error != nil && (out.Error.Code == "" || out.Error.Message == "" || out.Error.Details == nil || out.Next == "") {
		f.t.Errorf("%s: incomplete refusal %s", tool, text)
	}
	var structured map[string]any
	b, _ := json.Marshal(res.StructuredContent)
	if json.Unmarshal(b, &structured) != nil || structured == nil {
		f.t.Errorf("%s: no structured content", tool)
	}
	return out
}

var (
	readTools  = []string{"explain_transfer", "find_accounts", "get_account", "get_audit_status", "get_transfer", "list_approvals", "list_transfers", "whoami"}
	writeTools = []string{"capture_transfer", "create_transfer", "preview_transfer", "release_transfer", "reverse_transfer"}
)

func toolNames(t *testing.T, s *sdk.ClientSession) (names []string, tools []*sdk.Tool) {
	t.Helper()
	for tool, err := range s.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names, tools = append(names, tool.Name), append(tools, tool)
	}
	slices.Sort(names)
	return names, tools
}

func TestToolList(t *testing.T) {
	f := setup(t)
	names, _ := toolNames(t, f.session("reader"))
	if !slices.Equal(names, readTools) {
		t.Errorf("reader sees %v", names)
	}
	names, tools := toolNames(t, f.session("writer"))
	want := slices.Sorted(slices.Values(append(slices.Clone(readTools), writeTools...)))
	if !slices.Equal(names, want) {
		t.Errorf("writer sees %v", names)
	}
	for _, tool := range tools {
		for _, word := range []string{"approve", "reject", "decide"} {
			if strings.Contains(tool.Name, word) {
				t.Errorf("%s looks like a tool that decides", tool.Name)
			}
		}
		schema, _ := json.Marshal(tool.InputSchema)
		if len(tool.Description) < 80 || tool.Annotations == nil || tool.Annotations.Title == "" {
			t.Errorf("%s is poorly described", tool.Name)
		}
		if strings.Contains(string(schema), `"amount"`) && !strings.Contains(tool.Description, "1250 is 12.50 USD") {
			t.Errorf("%s does not explain amounts", tool.Name)
		}
		readOnly := slices.Contains(readTools, tool.Name) || tool.Name == "preview_transfer"
		if tool.Annotations.ReadOnlyHint != readOnly {
			t.Errorf("%s: read-only hint %v", tool.Name, tool.Annotations.ReadOnlyHint)
		}
	}

	// Hiding a tool is not the only guard: calling it anyway fails.
	if _, err := f.session("reader").CallTool(context.Background(), &sdk.CallToolParams{Name: "create_transfer", Arguments: payment()}); err == nil {
		t.Error("a reader could call create_transfer")
	}
	if _, called := f.fake.Last("CreateTransfer"); called {
		t.Error("the service was reached")
	}
}

func TestAuthentication(t *testing.T) {
	f := setup(t)
	if s, err := f.connect("wrong"); err == nil {
		s.Close()
		t.Error("connected with a wrong key")
	}
	// Every request is authenticated, so revoking a key ends a session that is open.
	s := f.session("writer")
	f.call(s, "whoami", nil)
	delete(f.fake.Keys, "writer")
	if _, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: "whoami"}); err == nil {
		t.Error("a revoked key still works")
	}
}

func payment() map[string]any {
	return map[string]any{"reference": "inv-1", "source": "@ops", "destination": "@vendor", "asset": "USD", "amount": "1250", "rationale": "Invoice 1 is due", "task_id": "t1"}
}

func with(m map[string]any, k string, v any) map[string]any {
	if v == nil {
		delete(m, k)
	} else {
		m[k] = v
	}
	return m
}

func TestCreateTransfer(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	f.fake.Results["CreateTransfer"] = domain.Transfer{ID: "trf_1", Status: domain.StatusPosted, Intent: &domain.Intent{Rationale: "x"}}
	r := f.call(s, "create_transfer", payment())
	if r.Outcome != "posted" || r.Transfer["intent_note"] != "stated by the agent, not verified" {
		t.Errorf("reply %s", r.raw)
	}
	call, _ := f.fake.Last("CreateTransfer")
	amount := domain.NewAmount(1250)
	want := domain.CreateTransfer{Reference: "inv-1", Source: "@ops", Destination: "@vendor", Asset: "USD", Amount: &amount,
		Intent: &domain.Intent{Rationale: "Invoice 1 is due", TaskID: "t1"}}
	if !reflect.DeepEqual(call.Args[0], want) || call.Actor.Principal.ID != "prn_writer" || call.Actor.KeyID != "key_writer" {
		t.Errorf("call %+v", call)
	}

	f.fake.Results["CreateTransfer"] = domain.Transfer{ID: "trf_1", Status: domain.StatusAwaitingApproval}
	r = f.call(s, "create_transfer", payment())
	if r.Outcome != "approval_required" || !strings.Contains(r.Next, "No money has moved") || r.Error != nil {
		t.Errorf("approval: %s", r.raw)
	}
	f.fake.Replayed = true
	if r = f.call(s, "create_transfer", payment()); !r.Replayed {
		t.Errorf("replay: %s", r.raw)
	}
}

func TestInvalidArguments(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	for name, args := range map[string]map[string]any{
		"no rationale":    with(payment(), "rationale", nil),
		"empty rationale": with(payment(), "rationale", ""),
		"blank rationale": with(payment(), "rationale", "  "),
		"no reference":    with(payment(), "reference", nil),
		"number amount":   with(payment(), "amount", 1250),
		"decimal amount":  with(payment(), "amount", "12.50"),
		"zero amount":     with(payment(), "amount", "0"),
		"negative amount": with(payment(), "amount", "-5"),
		"unknown field":   with(payment(), "approve", true),
		"wrong case":      with(payment(), "Amount", "5"),
		"bad mode":        with(payment(), "mode", "instant"),
		"bad leg":         with(payment(), "legs", []any{map[string]any{"source": "a", "destination": "b", "asset": "USD", "amount": "1.5"}}),
	} {
		if r := f.call(s, "create_transfer", args); r.Error == nil || r.Error.Code != "invalid_request" {
			t.Errorf("%s: %s", name, r.raw)
		}
	}
	if r := f.call(s, "list_transfers", map[string]any{"status": "paid"}); r.Error == nil {
		t.Error("an unknown status was accepted")
	}
	if r := f.call(s, "list_transfers", map[string]any{"limit": 1000}); r.Error == nil {
		t.Error("a large limit was accepted")
	}
	if r := f.call(s, "reverse_transfer", map[string]any{"id": "trf_1", "reference": "r"}); r.Error == nil {
		t.Error("a reversal without rationale was accepted")
	}
	if calls := f.fake.Calls(); len(calls) != 0 {
		t.Errorf("services were called: %v", calls)
	}
}

func TestRefusals(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	f.fake.Errors["CreateTransfer"] = domain.Denied(domain.CodePolicyDailyLimit, "over the daily limit").
		With("principal_id", "prn_parent").With("remaining", domain.NewAmount(300))
	r := f.call(s, "create_transfer", payment())
	if r.Error.Code != "policy_daily_limit_exceeded" || r.Error.Details["remaining"] != "300" || r.Error.Details["principal_id"] != "prn_parent" || !strings.Contains(r.Next, "remaining") {
		t.Errorf("refusal %s", r.raw)
	}

	f.fake.Errors["CreateTransfer"] = errors.New("db-secret")
	r = f.call(s, "create_transfer", payment())
	if r.Error.Code != "internal" || strings.Contains(r.raw, "db-secret") || !strings.Contains(f.log.String(), "db-secret") {
		t.Errorf("internal error %s", r.raw)
	}

	delete(f.fake.Errors, "CreateTransfer")
	f.fake.Panics["CreateTransfer"] = "boom"
	r = f.call(s, "create_transfer", payment())
	if r.Error.Code != "internal" || strings.Contains(r.raw, "boom") {
		t.Errorf("panic %s", r.raw)
	}
	f.call(s, "whoami", nil) // the server survived

	if r := f.call(f.session("payer"), "find_accounts", nil); r.Error == nil || r.Error.Code != "forbidden" {
		t.Errorf("a missing scope: %s", r.raw)
	}
	if strings.Contains(f.log.String(), "Invoice 1 is due") {
		t.Error("the log contains arguments")
	}
}

func TestEveryPolicyCodeHasAdvice(t *testing.T) {
	src, err := os.ReadFile("../domain/errors.go")
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t)
	s := f.session("writer")
	for _, m := range regexp.MustCompile(`Code = "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		if m[1] == "policy_exceeds_parent" || m[1] == "scope_exceeds_parent" {
			continue // managing agents is not possible over MCP
		}
		f.fake.Errors["ReleaseTransfer"] = domain.E(403, domain.Code(m[1]), "refused")
		if r := f.call(s, "release_transfer", map[string]any{"id": "trf_1"}); strings.HasPrefix(r.Next, "Read the message") {
			t.Errorf("%s has no advice", m[1])
		}
	}
}

func TestWhoami(t *testing.T) {
	f := setup(t)
	remaining := domain.NewAmount(70)
	f.fake.Results["EffectivePolicy"] = domain.EffectivePolicy{PrincipalID: "prn_writer", Document: domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD"}}}, Budgets: []domain.BudgetWindow{{Asset: "USD", Window: "day", Remaining: &remaining}}}
	f.fake.Results["ListAssets"] = []domain.Asset{{Code: "USD", Scale: 2}}
	r := f.call(f.session("writer"), "whoami", nil)
	for _, want := range []string{`"remaining":"70"`, `"scale":2`, `"can_pay":true`, `"prn_writer"`} {
		if !strings.Contains(r.raw, want) {
			t.Errorf("no %s in %s", want, r.raw)
		}
	}
	if r := f.call(f.session("payer"), "whoami", nil); r.Error != nil {
		t.Errorf("whoami must work without ledger:read: %s", r.raw)
	}
}

func TestOtherTools(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	intent := &domain.Intent{Rationale: "r"}
	page := domain.ListOptions{Limit: 20}
	for _, tc := range []struct {
		tool   string
		args   map[string]any
		method string
		want   []any
	}{
		{"find_accounts", map[string]any{"query": "acme", "asset": "USD", "limit": 5}, "ListAccounts", []any{domain.AccountFilter{ListOptions: domain.ListOptions{Limit: 5}, Asset: "USD", Search: "acme"}}},
		{"get_account", map[string]any{"id": "@ops"}, "GetAccount", []any{"@ops"}},
		{"list_transfers", map[string]any{"status": "held", "since": "2026-01-01T00:00:00Z"}, "ListTransfers", []any{domain.TransferFilter{ListOptions: page, Status: domain.StatusHeld, Since: &since}}},
		{"get_transfer", map[string]any{"id": "ref:inv-1"}, "GetTransfer", []any{"ref:inv-1"}},
		{"list_approvals", map[string]any{"status": "pending"}, "ListApprovals", []any{domain.ApprovalFilter{ListOptions: page, Status: domain.ApprovalPending}}},
		{"get_audit_status", nil, "Status", nil},
		{"capture_transfer", map[string]any{"id": "trf_1", "reference": "cap-1", "legs": []any{map[string]any{"leg": 0, "amount": "5"}}, "keep_open": true}, "CaptureTransfer",
			[]any{"trf_1", domain.CaptureTransfer{Reference: "cap-1", Legs: []domain.LegAmount{{Amount: domain.NewAmount(5)}}, KeepOpen: true}}},
		{"release_transfer", map[string]any{"id": "trf_1"}, "ReleaseTransfer", []any{"trf_1"}},
		{"reverse_transfer", map[string]any{"id": "trf_1", "reference": "rev", "rationale": "r"}, "ReverseTransfer", []any{"trf_1", domain.ReverseTransfer{Reference: "rev", Intent: intent}}},
	} {
		if r := f.call(s, tc.tool, tc.args); r.Error != nil {
			t.Errorf("%s: %s", tc.tool, r.raw)
		}
		call, ok := f.fake.Last(tc.method)
		if !ok || !reflect.DeepEqual(call.Args, tc.want) {
			t.Errorf("%s: %s got %#v", tc.tool, tc.method, call.Args)
		}
	}
}

func TestPreview(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	args := with(with(payment(), "reference", nil), "task_id", nil)
	for _, tc := range []struct {
		preview domain.Preview
		next    string
	}{
		{domain.Preview{WouldSucceed: true, Policy: domain.PolicyOutcome{Decision: domain.DecisionAllowed}}, "Call create_transfer"},
		{domain.Preview{WouldSucceed: true, Policy: domain.PolicyOutcome{Decision: domain.DecisionApprovalRequired}}, "person must approve"},
		{domain.Preview{Policy: domain.PolicyOutcome{Decision: domain.DecisionDenied, Code: domain.CodePolicyHourlyLimit}}, "next UTC hour"},
		{domain.Preview{Error: domain.E(422, domain.CodeInsufficientFunds, "short")}, "available"},
	} {
		f.fake.Results["PreviewTransfer"] = tc.preview
		if r := f.call(s, "preview_transfer", args); !strings.Contains(r.Next, tc.next) {
			t.Errorf("%+v: %s", tc.preview, r.Next)
		}
	}
}

func TestExplain(t *testing.T) {
	f := setup(t)
	f.fake.Results["GetTransfer"] = domain.Transfer{ID: "trf_1", AdmissionID: "adm_1", ApprovalID: "apr_1", InitiatedBy: "prn_x", Status: domain.StatusPosted}
	f.fake.Results["ListAdmissions"] = domain.Page[domain.Admission]{Data: []domain.Admission{{ID: "adm_0"}, {ID: "adm_1", Decision: domain.DecisionApprovalRequired}}}
	f.fake.Results["GetApproval"] = domain.Approval{ID: "apr_1", DecidedBy: "prn_human"}
	f.fake.Results["ListEvents"] = domain.Page[domain.Event]{Data: []domain.Event{{ID: "evt_1", Type: "transfer.posted", Payload: json.RawMessage(`{"x":1}`)}}}
	r := f.call(f.session("reader"), "explain_transfer", map[string]any{"id": "trf_1"})
	for _, want := range []string{`"adm_1"`, `"decided_by":"prn_human"`, `"transfer.posted"`} {
		if !strings.Contains(r.raw, want) {
			t.Errorf("no %s in %s", want, r.raw)
		}
	}
	if len(r.NotShown) != 0 {
		t.Errorf("not shown: %v", r.NotShown)
	}

	r = f.call(f.session("payer"), "explain_transfer", map[string]any{"id": "trf_1"})
	if r.Error != nil || len(r.NotShown) != 3 {
		t.Errorf("without read scopes: %s", r.raw)
	}
}
