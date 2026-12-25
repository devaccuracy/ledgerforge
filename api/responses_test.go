package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
	"github.com/devaccuracy/ledgerforge/v2/internal/servicetest"
)

const operatorToken = "operator-token-0123456789-0123456789"

// sample gives plain string fields a value that their schema allows.
var sample = map[string]string{
	"PolicyOutcome.code": "approval_required", "Admission.code": "approval_required", "Entry.bucket": "posted", "Entry.side": "debit", "ProofStep.side": "left",
	"BudgetWindow.window": "day", "Asset.code": "USD", "Receipt.version": "ledgerforge.receipt.v1", "WebhookDelivery.status": "failed",
	"Principal.scopes": "ledger:read",
}

var enums = map[reflect.Type]string{
	reflect.TypeFor[domain.TransferStatus](): "posted", reflect.TypeFor[domain.TransferMode](): "hold", reflect.TypeFor[domain.TransferKind](): "reversal",
	reflect.TypeFor[domain.AccountKind](): "asset", reflect.TypeFor[domain.AccountStatus](): "open",
	reflect.TypeFor[domain.PrincipalKind](): "agent", reflect.TypeFor[domain.PrincipalStatus](): "active",
	reflect.TypeFor[domain.ApprovalStatus](): "pending", reflect.TypeFor[domain.Decision](): "approval_required", reflect.TypeFor[domain.Code](): "policy_denied",
}

// fill makes a value as a service could return it: with every field set, or with only those that
// are always sent.
func fill(typ reflect.Type, where string, full bool) reflect.Value {
	v := reflect.New(typ).Elem()
	switch {
	case typ == reflect.TypeFor[time.Time]():
		v.Set(reflect.ValueOf(time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)))
	case typ == reflect.TypeFor[json.RawMessage]():
		v.SetBytes([]byte(`{"a":1}`))
	case typ == reflect.TypeFor[domain.Amount]():
		v.Set(reflect.ValueOf(domain.NewAmount(1250)))
	case typ.Kind() == reflect.Struct:
		for i := range typ.NumField() {
			f := typ.Field(i)
			name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" || (!full && strings.Contains(opts, "omitempty")) {
				continue
			}
			v.Field(i).Set(fill(f.Type, typ.Name()+"."+name, full))
		}
	case typ.Kind() == reflect.Pointer:
		if full {
			v.Set(reflect.New(typ.Elem()))
			v.Elem().Set(fill(typ.Elem(), where, full))
		}
	case typ.Kind() == reflect.Slice:
		v.Set(reflect.MakeSlice(typ, 0, 1))
		if full {
			v.Set(reflect.Append(v, fill(typ.Elem(), where, full)))
		}
	case typ.Kind() == reflect.Map:
		v.Set(reflect.MakeMap(typ))
	case typ.Kind() == reflect.String:
		text := "x"
		if strings.HasSuffix(where, "hash") || strings.HasSuffix(where, "merkle_root") {
			text = strings.Repeat("0a", 32)
		}
		if s := sample[where]; s != "" {
			text = s
		} else if s := enums[typ]; s != "" {
			text = s
		}
		v.SetString(text)
	case typ.Kind() == reflect.Bool:
		v.SetBool(full)
	case typ.Kind() == reflect.Int, typ.Kind() == reflect.Int64:
		v.SetInt(1)
	}
	return v
}

func resolve(doc object, v any) object {
	for {
		r, ok := at(v, "$ref").(string)
		if !ok {
			return obj(v)
		}
		v = at(doc, strings.Split(strings.TrimPrefix(r, "#/"), "/")...)
	}
}

func exampleBody(t *testing.T, doc, op object, route string) string {
	t.Helper()
	content := at(op, "requestBody", "content", "application/json")
	if content == nil {
		return ""
	}
	example := at(content, "example")
	if example == nil {
		schema := resolve(doc, at(content, "schema"))
		if list, _ := schema["examples"].([]any); len(list) > 0 {
			example = list[0]
		} else {
			example = schema["example"]
		}
	}
	if example == nil {
		t.Errorf("%s has a body without an example", route)
	}
	b, _ := json.Marshal(example)
	return string(b)
}

// What the server really sends must satisfy the document: every endpoint, with full and sparse
// results, and its common errors.
func TestResponsesMatchDocument(t *testing.T) {
	doc := load(t)
	validate, checked := validator(t, doc)
	fake := servicetest.New()
	for secret, scopes := range map[string][]string{"all": domain.AllScopes, "none": {}} {
		a := fake.Key(secret, scopes...)
		a.Principal.Metadata = map[string]any{}
		fake.Keys[secret] = a
	}
	h := httpapi.New(httpapi.Options{Ledger: fake, Agents: fake, Audit: fake, Webhooks: fake, OperatorToken: operatorToken,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

	call := func(what, route, target, token, body string, op object, want string) {
		t.Helper()
		method, _, _ := strings.Cut(route, " ")
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		where := fmt.Sprintf("%s, %s: %d", route, what, w.Code)
		if got := map[bool]string{true: "success", false: "error"}[w.Code < 300]; want != "any" && got != want {
			t.Errorf("%s: %s", where, w.Body)
			return
		}
		response := resolve(doc, at(op, "responses", fmt.Sprint(w.Code)))
		if response == nil {
			t.Errorf("%s is not documented", where)
			return
		}
		schema := at(response, "content", "application/json", "schema")
		if schema == nil {
			text := at(response, "content", "text/plain") != nil && strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain")
			if w.Body.Len() > 0 && !text {
				t.Errorf("%s: a body is not documented: %s", where, w.Body)
			}
			return
		}
		validate(where, schema, json.RawMessage(w.Body.Bytes()))
	}

	services := reflect.TypeOf(fake)
	for route, op := range operations(doc) {
		_, path, _ := strings.Cut(route, " ")
		if path == "/mcp" {
			continue
		}
		target := strings.NewReplacer("{id}", "x_1", "{code}", "USD").Replace(path)
		if strings.HasSuffix(path, "/usage") {
			target += "?from=2026-01-01T00:00:00Z&to=2026-02-01T00:00:00Z"
		}
		body := exampleBody(t, doc, op, route)
		token, public := "all", !strings.HasPrefix(path, "/v2/") && path != "/metrics"
		if strings.HasPrefix(path, "/v2/operator/") || path == "/metrics" {
			token = operatorToken
		}
		for _, full := range []bool{true, false} {
			for m := range services.Methods() {
				if out := m.Type; out.NumOut() > 1 {
					fake.Results[m.Name] = fill(out.Out(0), "", full).Interface()
				}
			}
			call(fmt.Sprintf("full %v", full), route, target, token, body, op, "success")
		}
		if public {
			continue
		}
		call("no credential", route, target, "", body, op, "error")
		call("no scope", route, target, "none", body, op, "any") // some endpoints need no scope
		call("unknown parameter", route, path+"?zz=1", token, body, op, "error")
	}
	fake.Errors["PutPolicy"] = domain.E(http.StatusConflict, domain.CodeInvalidState, "the principal is permanently revoked")
	const put = "PUT /v2/agents/{id}/policy"
	call("revoked principal", put, "/v2/agents/x_1/policy", "all", `{"rules":[]}`, operations(doc)[put], "error")
	if *checked < 200 {
		t.Errorf("only %d responses", *checked)
	}
}
