package api_test

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"go.yaml.in/yaml/v3"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
	"github.com/devaccuracy/ledgerforge/v2/internal/strictjson"
)

type object = map[string]any

func load(t *testing.T) object {
	t.Helper()
	data, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc object
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// at follows keys through nested objects; a missing key gives nil.
func at(v any, keys ...string) any {
	for _, k := range keys {
		m, _ := v.(object)
		v = m[k]
	}
	return v
}

func obj(v any) object { m, _ := v.(object); return m }

func operations(doc object) map[string]object {
	out := map[string]object{}
	for path, item := range obj(doc["paths"]) {
		for method, op := range obj(item) {
			out[strings.ToUpper(method)+" "+path] = obj(op)
		}
	}
	return out
}

func TestRoutesAndDocumentAgree(t *testing.T) {
	ops := operations(load(t))
	routes := append(httpapi.Routes(), "POST /mcp") // mounted separately
	for _, r := range routes {
		if ops[r] == nil {
			t.Errorf("%s is served but not documented", r)
		}
	}
	for r := range ops {
		if !slices.Contains(routes, r) {
			t.Errorf("%s is documented but not served", r)
		}
	}
}

func TestOperationsAreComplete(t *testing.T) {
	doc := load(t)
	seen := map[string]string{}
	param := regexp.MustCompile(`\{(\w+)\}`)
	for route, op := range operations(doc) {
		id, _ := op["operationId"].(string)
		if id == "" || op["summary"] == nil {
			t.Errorf("%s lacks an operationId or summary", route)
		}
		if other := seen[id]; other != "" {
			t.Errorf("%s and %s share operationId %s", route, other, id)
		}
		seen[id] = route
		var declared []string
		params, _ := op["parameters"].([]any)
		for _, p := range params {
			if at(p, "in") == "path" {
				declared = append(declared, at(p, "name").(string))
			}
		}
		var used []string
		for _, m := range param.FindAllStringSubmatch(route, -1) {
			used = append(used, m[1])
		}
		if !slices.Equal(declared, used) {
			t.Errorf("%s: path parameters %v, declared %v", route, used, declared)
		}
		schema := resolve(doc, at(op, "requestBody", "content", "application/json", "schema"))
		if schema["required"] != nil && at(op, "requestBody", "required") != true {
			t.Errorf("%s: the body has required fields, so it must be required", route)
		}
		want := []string{"400", "401", "403", "429", "500", "503"}
		if strings.Contains(route, "/metrics") {
			want = want[:5] // it answers without the database
		}
		if strings.Contains(route, "/healthz") || strings.Contains(route, "/readyz") {
			want = nil
		}
		for _, status := range want {
			if at(op, "responses", status) == nil {
				t.Errorf("%s does not document %s", route, status)
			}
		}
	}
	checkRefs(t, doc, doc)
}

func checkRefs(t *testing.T, doc object, v any) {
	switch v := v.(type) {
	case object:
		if r, ok := v["$ref"].(string); ok {
			if at(doc, strings.Split(strings.TrimPrefix(r, "#/"), "/")...) == nil {
				t.Errorf("%s does not exist", r)
			}
		}
		for _, child := range v {
			checkRefs(t, doc, child)
		}
	case []any:
		for _, child := range v {
			checkRefs(t, doc, child)
		}
	}
}

func jsonFields(typ reflect.Type) (all, always []string) {
	for f := range slices.Values(reflect.VisibleFields(typ)) {
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" || name == "" {
			continue
		}
		all = append(all, name)
		if !strings.Contains(opts, "omitempty") {
			always = append(always, name)
		}
	}
	return all, always
}

func TestSchemasMatchGoTypes(t *testing.T) {
	schemas := obj(at(load(t), "components", "schemas"))
	responses := []any{httpapi.Me{}, domain.Workspace{}, domain.Asset{}, domain.Ledger{}, domain.Balances{}, domain.Account{}, domain.Entry{}, domain.Leg{},
		domain.Transfer{}, domain.Principal{}, domain.APIKey{}, domain.Policy{}, domain.BudgetWindow{}, domain.EffectivePolicy{}, domain.PolicyOutcome{},
		domain.Admission{}, domain.Approval{}, domain.AccountEffect{}, domain.Preview{}, domain.Event{}, domain.Checkpoint{}, domain.Receipt{}, domain.AuditStatus{},
		domain.Finding{}, domain.AuditReport{}, domain.WebhookEndpoint{}, domain.WebhookDelivery{}, domain.Usage{}}
	requests := []any{domain.Intent{}, domain.Rule{}, domain.PolicyDocument{}, domain.PutPolicy{}, domain.CreateLedger{}, domain.CreateAccount{}, domain.UpdateAccount{}, domain.LegInput{},
		domain.CreateTransfer{}, domain.LegAmount{}, domain.CaptureTransfer{}, domain.ReverseTransfer{}, domain.CreatePrincipal{}, domain.CreateKey{}, domain.CreateWebhook{}}
	check := func(v any, response bool) {
		typ := reflect.TypeOf(v)
		schema := obj(schemas[typ.Name()])
		fields, always := jsonFields(typ)
		props := obj(schema["properties"])
		for _, f := range fields {
			if props[f] == nil {
				t.Errorf("%s.%s is not documented", typ.Name(), f)
			}
		}
		for p := range props {
			if !slices.Contains(fields, p) {
				t.Errorf("%s.%s is documented but does not exist", typ.Name(), p)
			}
		}
		if response {
			required, _ := schema["required"].([]any)
			for _, f := range always {
				if !slices.Contains(required, any(f)) {
					t.Errorf("%s.%s is always sent but not marked required", typ.Name(), f)
				}
			}
		} else if schema["additionalProperties"] != false {
			t.Errorf("%s must refuse unknown fields", typ.Name())
		}
	}
	for _, v := range responses {
		check(v, true)
	}
	for _, v := range requests {
		check(v, false)
	}
}

func TestEnums(t *testing.T) {
	schemas := at(load(t), "components", "schemas")
	src, err := os.ReadFile("../internal/domain/errors.go")
	if err != nil {
		t.Fatal(err)
	}
	var codes []any
	for _, m := range regexp.MustCompile(`Code = "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		codes = append(codes, m[1])
	}
	if got := at(schemas, "ErrorCode", "enum"); !reflect.DeepEqual(got, codes) {
		t.Errorf("error codes\n%v\n%v", got, codes)
	}
	src, err = os.ReadFile("../internal/domain/types.go")
	if err != nil {
		t.Fatal(err)
	}
	var decisions []any
	for _, m := range regexp.MustCompile(`Decision = "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		decisions = append(decisions, m[1])
	}
	if got := at(schemas, "PolicyOutcome", "properties", "decision", "enum"); !reflect.DeepEqual(got, decisions) {
		t.Errorf("decisions\n%v\n%v", got, decisions)
	}
	scopes := []any{domain.ScopeAll}
	for _, s := range domain.AllScopes {
		scopes = append(scopes, s)
	}
	if got := at(schemas, "Scope", "enum"); !reflect.DeepEqual(got, scopes) {
		t.Errorf("scopes\n%v\n%v", got, scopes)
	}
}

// validator returns a function that checks a value against a schema of the document, and the
// number of checks so far.
func validator(t *testing.T, doc object) (validate func(where string, schema, value any), checked *int) {
	t.Helper()
	data, err := json.Marshal(at(doc, "components", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	defs := strings.ReplaceAll(string(data), "#/components/schemas/", "#/$defs/")
	checked = new(int)
	cache := map[string]*jsonschema.Resolved{}
	return func(where string, schema, example any) {
		t.Helper()
		s, err := json.Marshal(schema)
		if err != nil {
			t.Fatal(err)
		}
		resolved := cache[string(s)]
		if resolved == nil {
			var root jsonschema.Schema
			text := `{"allOf":[` + strings.ReplaceAll(string(s), "#/components/schemas/", "#/$defs/") + `],"$defs":` + defs + `}`
			if err := json.Unmarshal([]byte(text), &root); err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			if resolved, err = root.Resolve(nil); err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			cache[string(s)] = resolved
		}
		e, _ := json.Marshal(example)
		var value any
		_ = json.Unmarshal(e, &value)
		if err := resolved.Validate(value); err != nil {
			t.Errorf("%s: %v\n%s", where, err, e)
		}
		*checked++
	}, checked
}

// Every example must satisfy its schema, and request examples must be accepted by the server.
func TestExamples(t *testing.T) {
	doc := load(t)
	validate, checked := validator(t, doc)
	var walk func(where string, v any)
	walk = func(where string, v any) {
		switch v := v.(type) {
		case object:
			if e, ok := v["example"]; ok && v["schema"] != nil {
				validate(where, v["schema"], e)
			}
			if list, ok := v["examples"].([]any); ok {
				for _, e := range list {
					validate(where, v, e)
				}
			}
			for k, child := range v {
				if k != "example" && k != "examples" {
					walk(where+"/"+k, child)
				}
			}
		case []any:
			for _, child := range v {
				walk(where, child)
			}
		}
	}
	walk("", doc)
	if *checked < 30 {
		t.Errorf("only %d examples", *checked)
	}

	for name, dst := range map[string]any{"CreateLedger": &domain.CreateLedger{}, "CreateAccount": &domain.CreateAccount{}, "UpdateAccount": &domain.UpdateAccount{},
		"CreateTransfer": &domain.CreateTransfer{}, "CaptureTransfer": &domain.CaptureTransfer{}, "ReverseTransfer": &domain.ReverseTransfer{},
		"CreatePrincipal": &domain.CreatePrincipal{}, "CreateKey": &domain.CreateKey{}, "CreateWebhook": &domain.CreateWebhook{}, "PolicyDocument": &domain.PolicyDocument{}, "PutPolicy": &domain.PutPolicy{}} {
		examples, _ := at(doc, "components", "schemas", name, "examples").([]any)
		if len(examples) == 0 {
			t.Errorf("%s has no example", name)
		}
		for _, e := range examples {
			body, _ := json.Marshal(e)
			if err := strictjson.Decode(body, dst); err != nil {
				t.Errorf("%s example: %v", name, err)
			}
		}
	}
}
