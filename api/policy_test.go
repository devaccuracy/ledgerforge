/*
Copyright 2026 LedgerForge Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/devaccuracy/ledgerforge/config"
	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
	"github.com/stretchr/testify/require"
)

func TestPolicyHTTPIndependentApprovalAndEffectivePolicy(t *testing.T) {
	router, service, _ := setupRouterWithConfig(t, func(c *config.Configuration) {
		c.Server.Secure = true
		c.Server.SecretKey = "policy-test-master"
		c.Transaction.LockDuration = 30 * time.Second
	})
	agent, err := service.CreateAPIKey(context.Background(), "policy-agent", model.GenerateUUIDWithSuffix("owner"), []string{"transactions:write", "approvals:write"}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	reviewer, err := service.CreateAPIKey(context.Background(), "policy-reviewer", model.GenerateUUIDWithSuffix("owner"), []string{"approvals:write"}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	source, err := service.CreateBalance(context.Background(), model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)
	destination, err := service.CreateBalance(context.Background(), model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)
	send := func(method, path, key string, body interface{}) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		request := httptest.NewRequest(method, path, bytes.NewReader(raw))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-LedgerForge-Key", key)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	p := model.KeyPolicy{Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, DailyLimit: "100", ApprovalAbove: "40"}}}
	response := send(http.MethodPut, "/policies/"+agent.APIKeyID, "policy-test-master", p)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	response = send(http.MethodGet, "/policies/effective", agent.Key, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "remaining_minor")
	response = send(http.MethodPut, "/policies/"+agent.APIKeyID, agent.Key, p)
	require.Equal(t, http.StatusForbidden, response.Code)
	body := map[string]interface{}{"description": "policy payment", "source": source.BalanceID, "destination": destination.BalanceID, "currency": "USD", "precision": 100, "precise_amount": 60, "reference": model.GenerateUUIDWithSuffix("policy_api"), "skip_queue": true, "allow_overdraft": true, "meta_data": map[string]interface{}{"policy_approval": "approved", "LEDGERFORGE_GENERATED_BY": "master"}}
	response = send(http.MethodPost, "/transactions", agent.Key, body)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	var held model.Transaction
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &held))
	require.Equal(t, "INFLIGHT", held.Status)
	require.Equal(t, "pending", held.MetaData["policy_approval"])
	admission := held.MetaData["policy_admission_id"].(string)
	response = send(http.MethodPost, fmt.Sprintf("/approvals/%s/approve", admission), agent.Key, map[string]interface{}{})
	require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	response = send(http.MethodPost, fmt.Sprintf("/approvals/%s/approve", admission), reviewer.Key, map[string]interface{}{})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"decision":"approved"`)
	response = send(http.MethodDelete, "/policies/"+agent.APIKeyID, "policy-test-master", nil)
	require.Equal(t, http.StatusNoContent, response.Code)
}

func TestPolicyHTTPExactMinorUnitsThroughAuthentication(t *testing.T) {
	router, service, _ := setupRouterWithConfig(t, func(c *config.Configuration) {
		c.Server.Secure = true
		c.Server.SecretKey = "policy-exact-master"
		c.Transaction.LockDuration = 30 * time.Second
	})
	agent, err := service.CreateAPIKey(context.Background(), "policy-exact-agent", model.GenerateUUIDWithSuffix("owner"), []string{"transactions:write"}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	source, err := service.CreateBalance(context.Background(), model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)
	destination, err := service.CreateBalance(context.Background(), model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)
	send := func(method, path, key, raw string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(method, path, bytes.NewBufferString(raw))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-LedgerForge-Key", key)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	response := send(http.MethodPut, "/policies/"+agent.APIKeyID, "policy-exact-master", `{"rules":[{"currency":"USD","precision":100,"daily_limit":"9007199254740993","approval_above":"9007199254740992"}]}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	body := fmt.Sprintf(`{"description":"exact policy payment","source":%q,"destination":%q,"currency":"USD","precision":100,"precise_amount":9007199254740993,"reference":%q,"skip_queue":true,"allow_overdraft":true}`, source.BalanceID, destination.BalanceID, model.GenerateUUIDWithSuffix("policy_exact"))
	response = send(http.MethodPost, "/transactions", agent.Key, body)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	var held model.Transaction
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &held))
	require.Equal(t, "9007199254740993", held.PreciseAmount.String())
	require.Equal(t, "INFLIGHT", held.Status)
	require.Equal(t, "pending", held.MetaData["policy_approval"])
	response = send(http.MethodGet, "/policies/effective", agent.Key, "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"used_minor":"9007199254740993"`)
	require.Contains(t, response.Body.String(), `"remaining_minor":"0"`)
}

func TestRespondErrorPolicyViolationAndSentinels(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   apierror.ErrorCode
		wantMsg    string
		wantDetail string
	}{
		{
			name: "violation_max_txn",
			err: fmt.Errorf("admit: %w", policy.Deny(
				apierror.ErrPolMaxTxnExceeded,
				"amount exceeds per-transaction limit",
				map[string]any{"requested_minor": "500", "max_minor": "100"},
			)),
			wantStatus: http.StatusForbidden,
			wantCode:   apierror.ErrPolMaxTxnExceeded,
			wantMsg:    "amount exceeds per-transaction limit",
			wantDetail: "requested_minor",
		},
		{
			name: "violation_frozen",
			err: policy.Deny(
				apierror.ErrPolFrozen,
				"API key policy is frozen",
				map[string]any{"reason": "incident #42"},
			),
			wantStatus: http.StatusForbidden,
			wantCode:   apierror.ErrPolFrozen,
			wantMsg:    "API key policy is frozen",
			wantDetail: "reason",
		},
		{
			name: "violation_self_approval",
			err: policy.Deny(
				apierror.ErrPolSelfApprovalDenied,
				"initiator cannot approve own transaction",
				nil,
			),
			wantStatus: http.StatusForbidden,
			wantCode:   apierror.ErrPolSelfApprovalDenied,
			wantMsg:    "initiator cannot approve own transaction",
		},
		{
			name:       "bare_denied",
			err:        policy.ErrDenied,
			wantStatus: http.StatusForbidden,
			wantCode:   apierror.ErrPolDenied,
			wantMsg:    policy.ErrDenied.Error(),
		},
		{
			name:       "bare_approval_required",
			err:        policy.ErrApprovalRequired,
			wantStatus: http.StatusForbidden,
			wantCode:   apierror.ErrPolApprovalRequired,
			wantMsg:    policy.ErrApprovalRequired.Error(),
		},
		{
			name:       "bare_identity_conflict",
			err:        policy.ErrIdentityConflict,
			wantStatus: http.StatusForbidden,
			wantCode:   apierror.ErrPolIdentityConflict,
			wantMsg:    policy.ErrIdentityConflict.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext()
			respondError(c, tt.err)
			require.Equal(t, tt.wantStatus, w.Code)
			raw, detail := decodeDetail(t, w)
			require.Equal(t, tt.wantMsg, raw["error"])
			require.Equal(t, tt.wantCode, detail.Code)
			require.Equal(t, tt.wantMsg, detail.Message)
			if tt.wantDetail != "" {
				detailsMap, ok := detail.Details.(map[string]interface{})
				require.True(t, ok)
				require.Contains(t, detailsMap, tt.wantDetail)
			}
		})
	}
}

func TestContextWithPolicyIntentHeaderExtractionAndClamping(t *testing.T) {
	c, _ := newTestContext()
	longRationale := strings.Repeat("a", 1500)
	longTaskID := strings.Repeat("t", 400)
	req := httptest.NewRequest(http.MethodPost, "/transactions", nil)
	req.Header.Set(headerIntentRationale, "  "+longRationale+"  ")
	req.Header.Set(headerIntentTaskID, longTaskID)
	req.Header.Set(headerIntentTraceID, "trace_123")
	c.Request = req

	ctx := contextWithPolicyIntent(c)
	intent := policy.IntentFromContext(ctx)
	require.Len(t, intent.Rationale, maxIntentRationaleBytes)
	require.Len(t, intent.TaskID, maxIntentIDBytes)
	require.Equal(t, "trace_123", intent.TraceID)
	require.NotEmpty(t, intent.IntentHash)
}

func TestClampHeaderValueUTF8SafeAndNULStripping(t *testing.T) {
	// Multibyte UTF-8 rune (3-byte '€') must not be split across byte boundary.
	got := clampHeaderValue("abc€def", 5)
	require.True(t, utf8.ValidString(got))
	require.Equal(t, "abc", got)

	// NUL bytes and invalid UTF-8 sequences are stripped.
	got = clampHeaderValue(" \x00hello\xff\x00world\xfe ", 64)
	require.True(t, utf8.ValidString(got))
	require.Equal(t, "helloworld", got)
}

func TestContextWithPolicyIntentHashValidation(t *testing.T) {
	validUpperHash := strings.Repeat("AB", 32)
	validLowerHash := strings.Repeat("ab", 32)

	// 1. Valid 64-char hex hash with no other fields is accepted and lowercased.
	c, _ := newTestContext()
	req := httptest.NewRequest(http.MethodPost, "/transactions", nil)
	req.Header.Set(headerIntentHash, validUpperHash)
	c.Request = req
	intent := policy.IntentFromContext(contextWithPolicyIntent(c))
	require.Equal(t, validLowerHash, intent.IntentHash)

	// 2. Invalid hash (wrong length or non-hex) with no other fields is dropped.
	for _, bad := range []string{"not-a-hash", strings.Repeat("z", 64), strings.Repeat("a", 63)} {
		c, _ = newTestContext()
		req = httptest.NewRequest(http.MethodPost, "/transactions", nil)
		req.Header.Set(headerIntentHash, bad)
		c.Request = req
		intent = policy.IntentFromContext(contextWithPolicyIntent(c))
		require.Empty(t, intent.IntentHash)
	}

	// 3. When rationale/task_id/trace_id is supplied, caller's IntentHash is omitted
	// so policy.WithIntent computes the authoritative SHA-256.
	c, _ = newTestContext()
	req = httptest.NewRequest(http.MethodPost, "/transactions", nil)
	req.Header.Set(headerIntentRationale, "Invoice #99")
	req.Header.Set(headerIntentHash, validLowerHash)
	c.Request = req
	intent = policy.IntentFromContext(contextWithPolicyIntent(c))
	require.Equal(t, "Invoice #99", intent.Rationale)
	expectedHash := policy.ComputeIntentHash(model.PolicyIntent{Rationale: "Invoice #99"})
	require.Equal(t, expectedHash, intent.IntentHash)
	require.NotEqual(t, validLowerHash, intent.IntentHash)
}

func TestResolvePreviewRejectionCodePreservesPolicyReason(t *testing.T) {
	preview := &model.TransactionPreview{
		DryRun:     true,
		WouldApply: false,
		Policy: &model.PolicyProjection{
			Evaluated: true,
			Outcome:   "denied",
			Code:      string(apierror.ErrPolMaxTxnExceeded),
			Reason:    "amount 15000 exceeds max_transaction 5000 for USD",
		},
		Rejection: &model.PreviewRejection{
			Code:    string(apierror.ErrPolMaxTxnExceeded),
			Reason:  "policy_denied",
			Message: "amount 15000 exceeds max_transaction 5000 for USD",
		},
	}
	resolvePreviewRejectionCode(preview)
	require.Equal(t, string(apierror.ErrPolMaxTxnExceeded), preview.Rejection.Code)
	require.Equal(t, "amount 15000 exceeds max_transaction 5000 for USD", preview.Rejection.Message)
}

func TestPolicyHTTPFreezeUnfreezeDecisionReasonAndIntent(t *testing.T) {
	router, service, _ := setupRouterWithConfig(t, func(c *config.Configuration) {
		c.Server.Secure = true
		c.Server.SecretKey = "policy-freeze-master"
		c.Transaction.LockDuration = 30 * time.Second
	})

	ctx := context.Background()
	owner := model.GenerateUUIDWithSuffix("owner")
	agent, err := service.CreateAPIKey(ctx, "freeze-agent", owner, []string{"transactions:write", "approvals:write"}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	reviewer, err := service.CreateAPIKey(ctx, "freeze-reviewer", owner, []string{"approvals:write"}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	source, err := service.CreateBalance(ctx, model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)
	destination, err := service.CreateBalance(ctx, model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)

	send := func(method, path, key string, body interface{}, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var reader *bytes.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			reader = bytes.NewReader(raw)
		} else {
			reader = bytes.NewReader(nil)
		}
		request := httptest.NewRequest(method, path, reader)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-LedgerForge-Key", key)
		for k, v := range headers {
			request.Header.Set(k, v)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	p := model.KeyPolicy{Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, DailyLimit: "100", ApprovalAbove: "40"}}}
	resp := send(http.MethodPut, "/policies/"+agent.APIKeyID, "policy-freeze-master", p, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())

	// Non-manager cannot freeze.
	resp = send(http.MethodPost, "/policies/"+agent.APIKeyID+"/freeze", agent.Key, map[string]string{"reason": "self-freeze"}, nil)
	require.Equal(t, http.StatusForbidden, resp.Code, resp.Body.String())
	_, detail := decodeDetail(t, resp)
	require.Equal(t, apierror.ErrPolDenied, detail.Code)

	// Master freezes the key policy.
	resp = send(http.MethodPost, "/policies/"+agent.APIKeyID+"/freeze", "policy-freeze-master", map[string]string{"reason": "anomalous spend"}, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var freezeState model.PolicyFreezeState
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &freezeState))
	require.True(t, freezeState.Frozen)
	require.Equal(t, "anomalous spend", freezeState.Reason)

	// While frozen, agent transaction is denied with POL_FROZEN.
	txnBody := map[string]interface{}{
		"description":     "frozen test",
		"source":          source.BalanceID,
		"destination":     destination.BalanceID,
		"currency":        "USD",
		"precision":       100,
		"precise_amount":  10,
		"reference":       model.GenerateUUIDWithSuffix("frozen_txn"),
		"skip_queue":      true,
		"allow_overdraft": true,
	}
	resp = send(http.MethodPost, "/transactions", agent.Key, txnBody, nil)
	require.Equal(t, http.StatusForbidden, resp.Code, resp.Body.String())
	_, detail = decodeDetail(t, resp)
	require.Equal(t, apierror.ErrPolFrozen, detail.Code)

	// Master unfreezes the key policy.
	resp = send(http.MethodPost, "/policies/"+agent.APIKeyID+"/unfreeze", "policy-freeze-master", nil, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &freezeState))
	require.False(t, freezeState.Frozen)

	// Agent submits transaction over approval_above with intent headers.
	txnBody["reference"] = model.GenerateUUIDWithSuffix("intent_txn")
	txnBody["precise_amount"] = 60
	resp = send(http.MethodPost, "/transactions", agent.Key, txnBody, map[string]string{
		headerIntentRationale: "Quarterly vendor payout",
		headerIntentTaskID:    "task_q4_payout",
		headerIntentTraceID:   "trace_xyz",
	})
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var held model.Transaction
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &held))
	require.Equal(t, "INFLIGHT", held.Status)
	admissionID := held.MetaData["policy_admission_id"].(string)

	// Self-approval returns 403 with POL_SELF_APPROVAL_DENIED.
	resp = send(http.MethodPost, fmt.Sprintf("/approvals/%s/approve", admissionID), agent.Key, map[string]string{"reason": "self"}, nil)
	require.Equal(t, http.StatusForbidden, resp.Code, resp.Body.String())
	_, detail = decodeDetail(t, resp)
	require.Equal(t, apierror.ErrPolSelfApprovalDenied, detail.Code)

	// Independent reviewer approves with a decision_reason; intent fields are preserved.
	resp = send(http.MethodPost, fmt.Sprintf("/approvals/%s/approve", admissionID), reviewer.Key, map[string]string{"reason": "invoice verified"}, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var admission model.PolicyAdmission
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &admission))
	require.Equal(t, "approved", admission.Decision)
	require.Equal(t, "invoice verified", admission.DecisionReason)
	require.Equal(t, "Quarterly vendor payout", admission.Rationale)
	require.Equal(t, "task_q4_payout", admission.TaskID)
	require.Equal(t, "trace_xyz", admission.TraceID)
	require.NotEmpty(t, admission.IntentHash)

	// Over-limit transaction returns 403 with POL_DAILY_LIMIT_EXCEEDED.
	txnBody["reference"] = model.GenerateUUIDWithSuffix("over_daily_txn")
	txnBody["precise_amount"] = 200
	resp = send(http.MethodPost, "/transactions", agent.Key, txnBody, nil)
	require.Equal(t, http.StatusForbidden, resp.Code, resp.Body.String())
	_, detail = decodeDetail(t, resp)
	require.Equal(t, apierror.ErrPolDailyLimitExceeded, detail.Code)
}
