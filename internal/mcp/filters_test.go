package mcp_test

import (
	"strings"
	"testing"
)

// To a model, a list that ignored its filter looks like the answer to the question it asked.
func TestEmptyFiltersAreRejected(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	for tool, filters := range map[string][]string{
		"find_accounts":  {"query", "asset", "ledger_id"},
		"list_transfers": {"status", "account_id", "initiated_by", "query", "since", "until"},
		"list_approvals": {"status", "requested_by"},
	} {
		for _, name := range filters {
			r := f.call(s, tool, map[string]any{name: ""})
			if r.Error == nil || r.Error.Code != "invalid_request" || !strings.Contains(r.Error.Message, name) {
				t.Errorf("%s with an empty %s: %s", tool, name, r.raw)
			}
		}
	}
	if calls := f.fake.Calls(); len(calls) != 0 {
		t.Errorf("services were called: %v", calls)
	}
	for _, tool := range []string{"find_accounts", "list_transfers", "list_approvals"} {
		if r := f.call(s, tool, map[string]any{"cursor": ""}); r.Error != nil {
			t.Errorf("%s with an empty cursor: %s", tool, r.raw)
		}
	}
}
