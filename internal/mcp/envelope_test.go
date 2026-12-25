package mcp_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

func (f *fixture) post(body string) (int, string) {
	f.t.Helper()
	r, _ := http.NewRequest("POST", f.url, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer writer")
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestEnvelope(t *testing.T) {
	f := setup(t)
	f.fake.Results["GetTransfer"] = domain.Transfer{ID: "trf_1", Status: domain.StatusPosted}
	one := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_transfer","arguments":{"id":"trf_1"}}}`
	for name, body := range map[string]string{
		"batch":                `[` + strings.Repeat(one+",", 499) + one + `]`,
		"batch of one":         " \n[" + one + "]",
		"empty batch":          `[]`,
		"empty":                ``,
		"duplicate arguments":  `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_transfer","arguments":{"id":"a"},"arguments":{"id":"b"}}}`,
		"escaped duplicate":    `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_transfer","arguments":{"id":"a"},"\u0061rguments":{"id":"b"}}}`,
		"duplicate params":     `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{},"params":{"name":"get_transfer","arguments":{"id":"b"}}}`,
		"duplicate name":       `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","name":"get_transfer","arguments":{"id":"b"}}}`,
		"data after the value": one + one,
	} {
		status, reply := f.post(body)
		var e struct {
			Error struct {
				Code    int
				Message string
			}
		}
		if status != 400 || json.Unmarshal([]byte(reply), &e) != nil || e.Error.Code != -32600 || e.Error.Message == "" {
			t.Errorf("%s: %d %s", name, status, reply)
		}
	}
	if calls := f.fake.Calls(); len(calls) != 0 {
		t.Errorf("%d service calls", len(calls))
	}
	if status, reply := f.post(`{"jsonrpc":"2.0","id":1,"method":"x","params":"` + strings.Repeat("x", 1<<20) + `"}`); status != 413 {
		t.Errorf("too large: %d %s", status, reply)
	}
	if status, reply := f.post(one); status != 200 || !strings.Contains(reply, "trf_1") {
		t.Errorf("one call: %d %s", status, reply)
	}
}
