package httpapi

import (
	"strings"
	"testing"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

func TestNullFloorIsRejected(t *testing.T) {
	f := setup(t)
	for _, body := range []string{`{"floor":null}`, `{"floor": null, "unbounded":true}`, `{"fl\u006for":null}`} {
		for _, target := range []string{"POST /v2/accounts", "PATCH /v2/accounts/acc_1"} {
			method, path, _ := strings.Cut(target, " ")
			e := f.wantError(f.do(method, path, "all", body), 400, domain.CodeInvalidRequest)
			if !strings.Contains(e.Error.Message, `"unbounded": true`) || e.Error.Details["field"] != "floor" {
				t.Errorf("%s %s: %+v", target, body, e.Error)
			}
		}
	}
	if calls := f.fake.Calls(); len(calls) != 0 {
		t.Errorf("services were called: %v", calls)
	}
}

func TestEmptyFiltersAreRejected(t *testing.T) {
	f := setup(t)
	for _, target := range []string{
		"/v2/transfers?account_id=", "/v2/transfers?account_id", "/v2/transfers?status=", "/v2/transfers?since=", "/v2/transfers?limit=",
		"/v2/accounts/acc_1/balances?at=", "/v2/events?type=", "/v2/agents?kind=",
	} {
		e := f.wantError(f.do("GET", target, "all", ""), 400, domain.CodeInvalidRequest)
		if !strings.Contains(e.Error.Message, "empty") {
			t.Errorf("%s: %s", target, e.Error.Message)
		}
	}
	if calls := f.fake.Calls(); len(calls) != 0 {
		t.Errorf("services were called: %v", calls)
	}
	// The first page may be asked for with the empty next_cursor of a response.
	if w := f.do("GET", "/v2/transfers?cursor=", "all", ""); w.Code != 200 {
		t.Errorf("empty cursor: %d %s", w.Code, w.Body)
	}
}
