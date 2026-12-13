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

package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/devaccuracy/ledgerforge"
	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/internal/filter"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
)

type richFakeService struct {
	fakeService
	mu sync.Mutex

	lastPrincipal policy.Principal
	lastIntent    model.PolicyIntent
	seenKeys      map[string]int

	queueErr error

	previewTxnReq  *model.Transaction
	previewTxnResp *model.TransactionPreview
	previewRefID   string
	previewRefResp *model.TransactionPreview
	previewBulkReq *model.BulkTransactionRequest
	previewBulkRes *model.BulkTransactionPreview

	lastFilterSet   *filter.QueryFilterSet
	lastFilterOpts  *filter.QueryOptions
	lastFilterLimit int
	lastFilterOff   int

	chainState  *model.ChainState
	verifyRes   ledgerforge.ChainVerifyResult
	verifyCalls int
	verifyHook  func(context.Context)
}

func (s *richFakeService) recordCtx(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := policy.FromContext(ctx)
	s.lastPrincipal = p
	s.lastIntent = policy.IntentFromContext(ctx)
	if s.seenKeys == nil {
		s.seenKeys = make(map[string]int)
	}
	if p.APIKeyID != "" {
		s.seenKeys[p.APIKeyID]++
	}
}

func (s *richFakeService) GetBalanceByID(ctx context.Context, id string, include []string, withQueued bool) (*model.Balance, error) {
	s.recordCtx(ctx)
	return s.fakeService.GetBalanceByID(ctx, id, include, withQueued)
}

func (s *richFakeService) QueueTransaction(ctx context.Context, transaction *model.Transaction) (*model.Transaction, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	err := s.queueErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.fakeService.QueueTransaction(ctx, transaction)
}

func (s *richFakeService) RefundTransaction(ctx context.Context, transactionID string, skipQueue bool) (*model.Transaction, error) {
	s.recordCtx(ctx)
	return s.fakeService.RefundTransaction(ctx, transactionID, skipQueue)
}

func (s *richFakeService) CreateBulkTransactions(ctx context.Context, request *model.BulkTransactionRequest) (*model.BulkTransactionResult, error) {
	s.recordCtx(ctx)
	return s.fakeService.CreateBulkTransactions(ctx, request)
}

func (s *richFakeService) GetKeyPolicy(ctx context.Context, keyID string) (*model.KeyPolicy, error) {
	s.recordCtx(ctx)
	return &model.KeyPolicy{
		APIKeyID: keyID,
		Version:  2,
		Rules:    []model.SpendingRule{{Currency: "USD", Precision: 100, DailyLimit: "50000"}},
	}, nil
}

func (s *richFakeService) PolicyCapacity(ctx context.Context, keyID string) ([]model.PolicyCapacity, error) {
	s.recordCtx(ctx)
	remaining := "45000"
	return []model.PolicyCapacity{{
		Currency:  "USD",
		Precision: 100,
		Used:      "5000",
		Remaining: &remaining,
	}}, nil
}

func (s *richFakeService) ListPolicyApprovals(ctx context.Context) ([]model.PolicyAdmission, error) {
	s.recordCtx(ctx)
	return []model.PolicyAdmission{{ID: "adm_1", Decision: "pending"}}, nil
}

func (s *richFakeService) PreviewTransaction(ctx context.Context, txn *model.Transaction) (*model.TransactionPreview, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	s.previewTxnReq = txn
	resp := s.previewTxnResp
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &model.TransactionPreview{
		DryRun:        true,
		WouldApply:    true,
		Currency:      txn.Currency,
		PreciseAmount: txn.PreciseAmount.String(),
		Precision:     txn.Precision,
		Policy: &model.PolicyProjection{
			Evaluated: true,
			Outcome:   "allowed",
		},
	}, nil
}

func (s *richFakeService) PreviewRefund(ctx context.Context, transactionID string) (*model.TransactionPreview, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	s.previewRefID = transactionID
	resp := s.previewRefResp
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &model.TransactionPreview{
		DryRun:        true,
		WouldApply:    true,
		Currency:      "USD",
		PreciseAmount: "2500",
		Precision:     100,
		Policy: &model.PolicyProjection{
			Evaluated: true,
			Outcome:   "approval_required",
		},
	}, nil
}

func (s *richFakeService) PreviewBulkTransactions(ctx context.Context, req *model.BulkTransactionRequest) (*model.BulkTransactionPreview, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	s.previewBulkReq = req
	resp := s.previewBulkRes
	s.mu.Unlock()
	if resp != nil {
		return resp, nil
	}
	return &model.BulkTransactionPreview{
		DryRun:     true,
		WouldApply: true,
		Cumulative: req.SkipQueue,
		Atomic:     req.Atomic,
		Policy: &model.PolicyProjection{
			Evaluated: true,
			Outcome:   "allowed",
		},
	}, nil
}

func (s *richFakeService) GetAllTransactionsWithFilterAndOptions(ctx context.Context, filters *filter.QueryFilterSet, opts *filter.QueryOptions, limit, offset int) ([]model.Transaction, *int64, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	s.lastFilterSet = filters
	s.lastFilterOpts = opts
	s.lastFilterLimit = limit
	s.lastFilterOff = offset
	s.mu.Unlock()
	var count int64 = 1
	var countPtr *int64
	if opts != nil && opts.IncludeCount {
		countPtr = &count
	}
	return []model.Transaction{{
		TransactionID: "txn_filtered_1",
		Reference:     "ref_filtered_1",
		Currency:      "USD",
		Precision:     100,
		PreciseAmount: big.NewInt(1500),
		Status:        "APPLIED",
	}}, countPtr, nil
}

func (s *richFakeService) GetAllBalancesWithFilterAndOptions(ctx context.Context, filters *filter.QueryFilterSet, opts *filter.QueryOptions, limit, offset int) ([]model.Balance, *int64, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	s.lastFilterSet = filters
	s.lastFilterOpts = opts
	s.lastFilterLimit = limit
	s.lastFilterOff = offset
	s.mu.Unlock()
	var count int64 = 1
	var countPtr *int64
	if opts != nil && opts.IncludeCount {
		countPtr = &count
	}
	return []model.Balance{{
		BalanceID:          "bal_filtered_1",
		LedgerID:           "ldg_1",
		Currency:           "USD",
		CurrencyMultiplier: 100,
		Balance:            big.NewInt(9000),
	}}, countPtr, nil
}

func (s *richFakeService) GetChainState(ctx context.Context) (*model.ChainState, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	state := s.chainState
	s.mu.Unlock()
	if state != nil {
		return state, nil
	}
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	return &model.ChainState{
		ChainKey:    "global",
		LastSeq:     42,
		HeadHash:    "abcd1234",
		GenesisHash: model.ChainGenesisHash,
		GenesisAt:   now.Add(-time.Hour),
		UpdatedAt:   now,
	}, nil
}

func (s *richFakeService) VerifyChain(ctx context.Context, _ func(int64)) (ledgerforge.ChainVerifyResult, error) {
	s.recordCtx(ctx)
	s.mu.Lock()
	s.verifyCalls++
	res := s.verifyRes
	hook := s.verifyHook
	s.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	if res.HeadHash != "" || res.Verified {
		return res, nil
	}
	return ledgerforge.ChainVerifyResult{
		Verified: true,
		LastSeq:  42,
		HeadHash: "abcd1234",
	}, nil
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	return h.base.RoundTrip(clone)
}

func connectHTTP(t *testing.T, endpoint string, headers map[string]string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	httpClient := &http.Client{
		Transport: &headerRoundTripper{
			base:    http.DefaultTransport,
			headers: headers,
		},
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ledgerforge-http-test", Version: "test"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestStreamableHTTPPrincipalPropagationScopesAndConcurrency(t *testing.T) {
	service := &richFakeService{}
	srv := New(service, Options{AllowWrites: true, RequireAuth: true})

	// Auth middleware maps X-Test-Principal to a policy.Principal on r.Context().
	principals := map[string]policy.Principal{
		"readonly": {APIKeyID: "key_ro", Scopes: []string{"balances:read", "transactions:read"}},
		"writer-a": {APIKeyID: "key_a", Scopes: []string{"balances:read", "transactions:write", "transactions:read"}},
		"writer-b": {APIKeyID: "key_b", Scopes: []string{"balances:read", "transactions:write", "transactions:read"}},
		"master":   {Master: true},
	}

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token := r.Header.Get("X-Test-Principal"); token != "" {
			if p, ok := principals[token]; ok {
				r = r.WithContext(policy.WithPrincipal(r.Context(), p))
			}
		}
		srv.HTTPHandler().ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	// 1. Policy tools and resources are registered in RequireAuth mode without static APIKey.
	roSession := connectHTTP(t, httpSrv.URL, map[string]string{"X-Test-Principal": "readonly"})
	tools, err := roSession.ListTools(context.Background(), nil)
	require.NoError(t, err)
	names := toolNames(tools.Tools)
	require.Contains(t, names, "ledgerforge_effective_policy")
	require.Contains(t, names, "ledgerforge_remaining_capacity")
	require.Contains(t, names, "ledgerforge_pending_approvals")
	require.Contains(t, names, "ledgerforge_submit_policy_transaction")

	// Read-only key can read balances and inspect its own policy.
	res, err := roSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_get_balance",
		Arguments: map[string]any{"balance_id": "bal_1"},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, "key_ro", service.lastPrincipal.APIKeyID)

	res, err = roSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_effective_policy",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "key_ro")

	// Read-only key is blocked from write tools.
	res, err = roSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_transfer_funds",
		Arguments: map[string]any{
			"source_balance_id":      "bal_src",
			"destination_balance_id": "bal_dst",
			"amount_minor":           "100",
			"currency":               "USD",
			"currency_multiplier":    100,
			"reference":              "ref_blocked",
			"confirm":                true,
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "lacks transactions:write")

	// 2. Missing principal fails closed when RequireAuth is true.
	anonSession := connectHTTP(t, httpSrv.URL, nil)
	res, err = anonSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_get_balance",
		Arguments: map[string]any{"balance_id": "bal_1"},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "authentication required")

	// 3. Master principal is allowed everywhere and effective_policy returns clear master message.
	masterSession := connectHTTP(t, httpSrv.URL, map[string]string{"X-Test-Principal": "master"})
	res, err = masterSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_effective_policy",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "master key has no per-key spending policy")

	// 4. Concurrent requests from distinct API keys stay isolated.
	sessionA := connectHTTP(t, httpSrv.URL, map[string]string{"X-Test-Principal": "writer-a"})
	sessionB := connectHTTP(t, httpSrv.URL, map[string]string{"X-Test-Principal": "writer-b"})

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			r, callErr := sessionA.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "ledgerforge_effective_policy",
				Arguments: map[string]any{},
			})
			require.NoError(t, callErr)
			require.False(t, r.IsError)
			require.Contains(t, r.Content[0].(*mcp.TextContent).Text, `"api_key_id":"key_a"`)
		}()
		go func() {
			defer wg.Done()
			r, callErr := sessionB.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "ledgerforge_effective_policy",
				Arguments: map[string]any{},
			})
			require.NoError(t, callErr)
			require.False(t, r.IsError)
			require.Contains(t, r.Content[0].(*mcp.TextContent).Text, `"api_key_id":"key_b"`)
		}()
	}
	wg.Wait()

	service.mu.Lock()
	require.Equal(t, 10, service.seenKeys["key_a"]) // GetKeyPolicy + PolicyCapacity * 5
	require.Equal(t, 10, service.seenKeys["key_b"])
	service.mu.Unlock()
}

func TestStructuredPolicyViolationErrorResponse(t *testing.T) {
	service := &richFakeService{
		queueErr: fmt.Errorf("wrapped: %w", policy.Deny(
			apierror.ErrPolDailyLimitExceeded,
			"daily spending limit exceeded",
			map[string]any{
				"currency":        "USD",
				"requested_minor": "15000",
				"remaining_minor": "4000",
			},
		)),
	}
	session := connect(t, New(service, Options{AllowWrites: true}))

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_transfer_funds",
		Arguments: map[string]any{
			"source_balance_id":      "bal_src",
			"destination_balance_id": "bal_dst",
			"amount_minor":           "15000",
			"currency":               "USD",
			"currency_multiplier":    100,
			"reference":              "ref_over_limit",
			"confirm":                true,
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Nil(t, res.StructuredContent)
	require.Len(t, res.Content, 1)

	var payload struct {
		ErrorCode string         `json:"error_code"`
		Message   string         `json:"message"`
		Details   map[string]any `json:"details"`
	}
	err = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &payload)
	require.NoError(t, err)
	require.Equal(t, string(apierror.ErrPolDailyLimitExceeded), payload.ErrorCode)
	require.Equal(t, "daily spending limit exceeded", payload.Message)
	require.Equal(t, "4000", payload.Details["remaining_minor"])
}

func TestWriteToolsPropagatePolicyIntent(t *testing.T) {
	service := &richFakeService{}
	session := connect(t, New(service, Options{AllowWrites: true}))

	// 1. transfer_funds
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_transfer_funds",
		Arguments: map[string]any{
			"source_balance_id":      "bal_src",
			"destination_balance_id": "bal_dst",
			"amount_minor":           "500",
			"currency":               "USD",
			"currency_multiplier":    100,
			"reference":              "ref_intent_1",
			"rationale":              "Vendor invoice #42 settlement",
			"task_id":                "task_inv_42",
			"trace_id":               "trace_abc",
			"confirm":                true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, "Vendor invoice #42 settlement", service.lastIntent.Rationale)
	require.Equal(t, "task_inv_42", service.lastIntent.TaskID)
	require.Equal(t, "trace_abc", service.lastIntent.TraceID)
	require.NotEmpty(t, service.lastIntent.IntentHash)

	// 2. refund_transaction
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_refund_transaction",
		Arguments: map[string]any{
			"transaction_id": "txn_orig_1",
			"rationale":      "Duplicate charge reversal",
			"task_id":        "task_refund_1",
			"confirm":        true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, "Duplicate charge reversal", service.lastIntent.Rationale)
	require.Equal(t, "task_refund_1", service.lastIntent.TaskID)

	// 3. create_bulk_transfers
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_create_bulk_transfers",
		Arguments: map[string]any{
			"transfers": []map[string]any{{
				"source_balance_id":      "bal_src",
				"destination_balance_id": "bal_dst",
				"amount_minor":           "250",
				"currency":               "USD",
				"currency_multiplier":    100,
				"reference":              "ref_bulk_intent_1",
			}},
			"rationale": "Weekly contractor payout",
			"task_id":   "task_payout_w50",
			"confirm":   true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, "Weekly contractor payout", service.lastIntent.Rationale)
	require.Equal(t, "task_payout_w50", service.lastIntent.TaskID)

	// 4. queue_transaction
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_queue_transaction",
		Arguments: map[string]any{
			"source":         "bal_src",
			"destination":    "bal_dst",
			"precise_amount": "750",
			"precision":      100,
			"currency":       "USD",
			"reference":      "ref_queue_intent_1",
			"rationale":      "Scheduled treasury sweep",
			"task_id":        "task_sweep_9",
			"confirm":        true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, "Scheduled treasury sweep", service.lastIntent.Rationale)
	require.Equal(t, "task_sweep_9", service.lastIntent.TaskID)
}

func TestExtraReadOnlyToolsPreviewFilterAndAudit(t *testing.T) {
	service := &richFakeService{}
	session := connect(t, New(service, Options{}))

	// 1. ledgerforge_preview_transfer (read-only, no confirm required)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_preview_transfer",
		Arguments: map[string]any{
			"source_balance_id":      "bal_src",
			"destination_balance_id": "bal_dst",
			"amount_minor":           "1200",
			"currency":               "USD",
			"currency_multiplier":    100,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.NotNil(t, service.previewTxnReq)
	require.Equal(t, "1200", service.previewTxnReq.PreciseAmount.String())
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"would_apply":true`)

	// 2. ledgerforge_preview_refund
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_preview_refund",
		Arguments: map[string]any{"transaction_id": "txn_abc"},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, "txn_abc", service.previewRefID)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"approval_required"`)

	// 3. ledgerforge_preview_bulk_transfers
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_preview_bulk_transfers",
		Arguments: map[string]any{
			"transfers": []map[string]any{{
				"source_balance_id":      "bal_src",
				"destination_balance_id": "bal_dst",
				"amount_minor":           "300",
				"currency":               "USD",
				"currency_multiplier":    100,
				"reference":              "ref_preview_bulk_1",
			}},
			"atomic":              true,
			"process_immediately": true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.NotNil(t, service.previewBulkReq)
	require.True(t, service.previewBulkReq.Atomic)
	require.True(t, service.previewBulkReq.SkipQueue)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"cumulative":true`)

	// 4. ledgerforge_filter_transactions
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_filter_transactions",
		Arguments: map[string]any{
			"filters": []map[string]any{
				{"field": "currency", "operator": "eq", "value": "USD"},
				{"field": "status", "operator": "in", "values": []any{"APPLIED", "QUEUED"}},
			},
			"logical_operator": "and",
			"sort_by":          "created_at",
			"sort_order":       "asc",
			"include_count":    true,
			"limit":            500, // should cap at 100
			"offset":           5,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, 100, service.lastFilterLimit)
	require.Equal(t, 5, service.lastFilterOff)
	require.Equal(t, filter.LogicalAnd, service.lastFilterSet.LogicalOperator)
	require.Len(t, service.lastFilterSet.Filters, 2)
	require.Equal(t, filter.SortAsc, service.lastFilterOpts.SortOrder)
	require.True(t, service.lastFilterOpts.IncludeCount)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"total_count":1`)

	// 5. ledgerforge_filter_balances
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_filter_balances",
		Arguments: map[string]any{
			"filters": []map[string]any{
				{"field": "currency", "operator": "eq", "value": "USD"},
			},
			"include_count": true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"bal_filtered_1"`)

	// 6. ledgerforge_get_audit_status (state only, then with verify: true)
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_get_audit_status",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, 0, service.verifyCalls)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"last_seq":42`)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"head_hash":"abcd1234"`)

	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_get_audit_status",
		Arguments: map[string]any{"verify": true},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Equal(t, 1, service.verifyCalls)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"verified":true`)
}

func TestPreviewToolsRequireBalancesReadScope(t *testing.T) {
	service := &richFakeService{}
	srv := New(service, Options{RequireAuth: true})

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := policy.Principal{APIKeyID: "key_txn_only", Scopes: []string{"transactions:read"}}
		r = r.WithContext(policy.WithPrincipal(r.Context(), p))
		srv.HTTPHandler().ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	session := connectHTTP(t, httpSrv.URL, nil)

	tests := []struct {
		name string
		args map[string]any
	}{
		{
			name: "ledgerforge_preview_transfer",
			args: map[string]any{
				"source_balance_id":      "bal_src",
				"destination_balance_id": "bal_dst",
				"amount_minor":           "100",
				"currency":               "USD",
				"currency_multiplier":    100,
			},
		},
		{
			name: "ledgerforge_preview_refund",
			args: map[string]any{"transaction_id": "txn_1"},
		},
		{
			name: "ledgerforge_preview_bulk_transfers",
			args: map[string]any{
				"transfers": []map[string]any{{
					"source_balance_id":      "bal_src",
					"destination_balance_id": "bal_dst",
					"amount_minor":           "100",
					"currency":               "USD",
					"currency_multiplier":    100,
					"reference":              "ref_1",
				}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      tc.name,
				Arguments: tc.args,
			})
			require.NoError(t, err)
			require.True(t, res.IsError)
			require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "lacks balances:read")
		})
	}
}

func TestPrecisionValidationInTransferAndPreview(t *testing.T) {
	service := &richFakeService{}
	session := connect(t, New(service, Options{AllowWrites: true}))

	for _, badPrecision := range []float64{0, -100, 0.5, 100.5} {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name: "ledgerforge_preview_transfer",
			Arguments: map[string]any{
				"source_balance_id":      "bal_src",
				"destination_balance_id": "bal_dst",
				"amount_minor":           "100",
				"currency":               "USD",
				"currency_multiplier":    badPrecision,
			},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "finite positive integer")

		res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
			Name: "ledgerforge_transfer_funds",
			Arguments: map[string]any{
				"source_balance_id":      "bal_src",
				"destination_balance_id": "bal_dst",
				"amount_minor":           "100",
				"currency":               "USD",
				"currency_multiplier":    badPrecision,
				"reference":              "ref_bad_prec",
				"confirm":                true,
			},
		})
		require.NoError(t, err)
		require.True(t, res.IsError)
		require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "finite positive integer")
	}
}

func TestAuditStatusVerifyAuthConcurrencyAndDeadline(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var hasDeadline bool

	service := &richFakeService{
		verifyHook: func(ctx context.Context) {
			_, hasDeadline = ctx.Deadline()
			close(started)
			<-release
		},
	}
	srv := New(service, Options{RequireAuth: true})

	principals := map[string]policy.Principal{
		"reader": {APIKeyID: "key_ledger_ro", Scopes: []string{"ledgers:read"}},
		"master": {Master: true},
	}
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token := r.Header.Get("X-Test-Principal"); token != "" {
			if p, ok := principals[token]; ok {
				r = r.WithContext(policy.WithPrincipal(r.Context(), p))
			}
		}
		srv.HTTPHandler().ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	readerSession := connectHTTP(t, httpSrv.URL, map[string]string{"X-Test-Principal": "reader"})
	// Non-master ledgers:read key can read O(1) chain state.
	res, err := readerSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_get_audit_status",
		Arguments: map[string]any{"verify": false},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)

	// Non-master key is rejected for full-chain verification.
	res, err = readerSession.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_get_audit_status",
		Arguments: map[string]any{"verify": true},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "administrator authority")

	// Master key can run verify: true, and a concurrent second call is rejected.
	masterSession1 := connectHTTP(t, httpSrv.URL, map[string]string{"X-Test-Principal": "master"})
	masterSession2 := connectHTTP(t, httpSrv.URL, map[string]string{"X-Test-Principal": "master"})

	var firstRes *mcp.CallToolResult
	var firstErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		firstRes, firstErr = masterSession1.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "ledgerforge_get_audit_status",
			Arguments: map[string]any{"verify": true},
		})
	}()

	<-started
	secondRes, err := masterSession2.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_get_audit_status",
		Arguments: map[string]any{"verify": true},
	})
	require.NoError(t, err)
	require.True(t, secondRes.IsError)
	require.Contains(t, secondRes.Content[0].(*mcp.TextContent).Text, "already in progress")

	close(release)
	<-done
	require.NoError(t, firstErr)
	require.False(t, firstRes.IsError)
	require.True(t, hasDeadline)
}

func TestCapabilitiesResourceAndPromptsRequireAuth(t *testing.T) {
	service := &richFakeService{}
	srv := New(service, Options{RequireAuth: true})

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Auth") == "ok" {
			r = r.WithContext(policy.WithPrincipal(r.Context(), policy.Principal{APIKeyID: "key_1"}))
		}
		srv.HTTPHandler().ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	anon := connectHTTP(t, httpSrv.URL, nil)
	_, err := anon.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "ledgerforge://capabilities"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "authentication required")

	_, err = anon.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "ledgerforge_investigate_balance",
		Arguments: map[string]string{"balance_id": "bal_1"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "authentication required")

	_, err = anon.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "ledgerforge_investigate_transaction",
		Arguments: map[string]string{"transaction_id": "txn_1"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "authentication required")

	_, err = anon.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name: "ledgerforge_prepare_transfer",
		Arguments: map[string]string{
			"source_balance_id":      "bal_1",
			"destination_balance_id": "bal_2",
			"amount_minor":           "100",
			"currency":               "USD",
			"reference":              "ref_1",
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "authentication required")

	authed := connectHTTP(t, httpSrv.URL, map[string]string{"X-Auth": "ok"})
	capRes, err := authed.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "ledgerforge://capabilities"})
	require.NoError(t, err)
	require.NotEmpty(t, capRes.Contents)

	promptRes, err := authed.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "ledgerforge_investigate_balance",
		Arguments: map[string]string{"balance_id": "bal_1"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, promptRes.Messages)
}

func TestFilterQueryBoundsAndTableValidation(t *testing.T) {
	service := &richFakeService{}
	session := connect(t, New(service, Options{}))

	// > 20 filter conditions rejected.
	tooMany := make([]map[string]any, 21)
	for i := range tooMany {
		tooMany[i] = map[string]any{"field": "currency", "operator": "eq", "value": "USD"}
	}
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "ledgerforge_filter_transactions",
		Arguments: map[string]any{"filters": tooMany},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "at most 20")

	// > 100 values in IN clause rejected.
	tooManyVals := make([]any, 101)
	for i := range tooManyVals {
		tooManyVals[i] = fmt.Sprintf("USD_%d", i)
	}
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_filter_transactions",
		Arguments: map[string]any{
			"filters": []map[string]any{{"field": "currency", "operator": "in", "values": tooManyVals}},
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "at most 100")

	// Invalid field for transactions rejected.
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_filter_transactions",
		Arguments: map[string]any{
			"filters": []map[string]any{{"field": "nonexistent_column", "operator": "eq", "value": "x"}},
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "invalid field")

	// Invalid sort_by for balances rejected.
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "ledgerforge_filter_balances",
		Arguments: map[string]any{
			"sort_by": "reference", // valid on transactions, invalid on balances
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "invalid sort_by")
}
