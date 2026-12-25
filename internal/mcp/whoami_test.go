package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

func TestWhoamiCanPay(t *testing.T) {
	now := time.Now()
	rules := domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD"}}}
	for name, tc := range map[string]struct {
		key       string
		policy    domain.EffectivePolicy
		workspace domain.Workspace
		reason    string // empty means it can pay
	}{
		"rules":        {policy: domain.EffectivePolicy{Document: rules}},
		"unrestricted": {policy: domain.EffectivePolicy{Unrestricted: true}},
		"no scope":     {key: "reader", policy: domain.EffectivePolicy{Document: rules}, reason: "transfers:write"},
		"halted":       {policy: domain.EffectivePolicy{Document: rules}, workspace: domain.Workspace{HaltedAt: &now}, reason: "policy_workspace_halted"},
		"frozen":       {policy: domain.EffectivePolicy{Document: rules, Frozen: true, FrozenAt: "prn_parent"}, reason: "prn_parent"},
		"deny all":     {policy: domain.EffectivePolicy{Document: domain.PolicyDocument{DenyAll: true, Rules: rules.Rules}}, reason: "policy_denied"},
		"no rules":     {policy: domain.EffectivePolicy{}, reason: "policy_asset_not_allowed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.fake.Results["EffectivePolicy"], f.fake.Results["GetWorkspace"] = tc.policy, tc.workspace
			if tc.key == "" {
				tc.key = "writer"
			}
			var out struct {
				CanPay bool   `json:"can_pay"`
				Reason string `json:"cannot_pay_reason"`
			}
			r := f.call(f.session(tc.key), "whoami", nil)
			if err := json.Unmarshal([]byte(r.raw), &out); err != nil {
				t.Fatal(err)
			}
			if out.CanPay != (tc.reason == "") || (out.Reason == "") != out.CanPay || !strings.Contains(out.Reason, tc.reason) {
				t.Errorf("can_pay %v, reason %q, want reason with %q", out.CanPay, out.Reason, tc.reason)
			}
		})
	}
}
