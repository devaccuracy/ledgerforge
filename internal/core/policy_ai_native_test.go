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

package core

import (
	"context"
	"errors"
	"math/big"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/devaccuracy/ledgerforge/database"
	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
	"github.com/go-redis/redismock/v9"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockPolicyStore struct {
	simulateFn       func(ctx context.Context, keyID string, legs []model.PolicyLeg) (*model.PolicyProjection, error)
	freezeFn         func(ctx context.Context, keyID string, actor policy.Principal, reason string) (*model.PolicyFreezeState, error)
	unfreezeFn       func(ctx context.Context, keyID string, actor policy.Principal) (*model.PolicyFreezeState, error)
	delegationRootFn func(ctx context.Context, keyID string) (string, error)
	admitFn          func(ctx context.Context, keyID, identity string, legs []model.PolicyLeg) (*model.PolicyAdmission, error)
	checkCommitFn    func(ctx context.Context, txID string) error
	getKeyPolicyFn   func(ctx context.Context, keyID string) (*model.KeyPolicy, error)
}

type mockPolicyDataSource struct {
	database.IDataSource
	store *mockPolicyStore
}

func (m *mockPolicyDataSource) GetKeyPolicy(ctx context.Context, keyID string) (*model.KeyPolicy, error) {
	if m.store.getKeyPolicyFn != nil {
		return m.store.getKeyPolicyFn(ctx, keyID)
	}
	return nil, nil
}
func (m *mockPolicyDataSource) PutKeyPolicy(ctx context.Context, p model.KeyPolicy) (*model.KeyPolicy, error) {
	return &p, nil
}
func (m *mockPolicyDataSource) DeleteKeyPolicy(ctx context.Context, keyID string) error {
	return nil
}
func (m *mockPolicyDataSource) FreezeKeyPolicy(ctx context.Context, keyID string, actor policy.Principal, reason string) (*model.PolicyFreezeState, error) {
	if m.store.freezeFn != nil {
		return m.store.freezeFn(ctx, keyID, actor, reason)
	}
	now := time.Now().UTC()
	return &model.PolicyFreezeState{APIKeyID: keyID, Frozen: true, Reason: reason, FrozenBy: actor.APIKeyID, FrozenAt: &now}, nil
}
func (m *mockPolicyDataSource) UnfreezeKeyPolicy(ctx context.Context, keyID string, actor policy.Principal) (*model.PolicyFreezeState, error) {
	if m.store.unfreezeFn != nil {
		return m.store.unfreezeFn(ctx, keyID, actor)
	}
	return &model.PolicyFreezeState{APIKeyID: keyID, Frozen: false}, nil
}
func (m *mockPolicyDataSource) KeyDelegationRoot(ctx context.Context, keyID string) (string, error) {
	if m.store.delegationRootFn != nil {
		return m.store.delegationRootFn(ctx, keyID)
	}
	return keyID, nil
}
func (m *mockPolicyDataSource) SimulatePolicy(ctx context.Context, keyID string, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
	if m.store.simulateFn != nil {
		return m.store.simulateFn(ctx, keyID, legs)
	}
	return nil, nil
}
func (m *mockPolicyDataSource) AdmitPolicy(ctx context.Context, keyID, identity string, legs []model.PolicyLeg) (*model.PolicyAdmission, error) {
	if m.store.admitFn != nil {
		return m.store.admitFn(ctx, keyID, identity, legs)
	}
	return nil, nil
}
func (m *mockPolicyDataSource) VerifyPolicyLeg(ctx context.Context, t *model.Transaction) (*model.PolicyAdmission, error) {
	return nil, nil
}
func (m *mockPolicyDataSource) CheckPolicyCommit(ctx context.Context, txID string) error {
	if m.store.checkCommitFn != nil {
		return m.store.checkCommitFn(ctx, txID)
	}
	return nil
}
func (m *mockPolicyDataSource) ReleasePolicyLeg(ctx context.Context, txID string) error {
	return nil
}
func (m *mockPolicyDataSource) ListPolicyApprovals(ctx context.Context, keyID string) ([]model.PolicyAdmission, error) {
	return nil, nil
}
func (m *mockPolicyDataSource) DecidePolicyApproval(ctx context.Context, id string, actor policy.Principal, approve bool) (*model.PolicyAdmission, error) {
	return nil, nil
}
func (m *mockPolicyDataSource) PolicyCapacity(ctx context.Context, keyID string) ([]model.PolicyCapacity, error) {
	return nil, nil
}
func (m *mockPolicyDataSource) PolicyHoldIDs(ctx context.Context, id string) ([]string, error) {
	return nil, nil
}

var _ policy.Store = (*mockPolicyDataSource)(nil)

func TestPolicyAINative_PreviewTransaction(t *testing.T) {
	agentCtx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_agent_1"})

	cases := []struct {
		name               string
		projection         *model.PolicyProjection
		wantWouldApply     bool
		wantStatus         string
		wantRejectionCode  string
		wantNoteSubstring  string
		wantBalancesFrozen bool
	}{
		{
			name: "allowed",
			projection: &model.PolicyProjection{
				Evaluated:     true,
				Outcome:       "allowed",
				PolicyVersion: 3,
			},
			wantWouldApply: true,
			wantStatus:     StatusApplied,
		},
		{
			name: "approval_required forces INFLIGHT and note",
			projection: &model.PolicyProjection{
				Evaluated:     true,
				Outcome:       "approval_required",
				PolicyVersion: 3,
			},
			wantWouldApply:    true,
			wantStatus:        StatusInflight,
			wantNoteSubstring: "approval_above",
		},
		{
			name: "denied by daily limit",
			projection: &model.PolicyProjection{
				Evaluated:     true,
				Outcome:       "denied",
				PolicyVersion: 3,
				Code:          string(apierror.ErrPolDailyLimitExceeded),
				Reason:        "daily spending limit exceeded",
			},
			wantWouldApply:     false,
			wantStatus:         "",
			wantRejectionCode:  string(apierror.ErrPolDailyLimitExceeded),
			wantBalancesFrozen: true,
		},
		{
			name: "denied by frozen policy",
			projection: &model.PolicyProjection{
				Evaluated:     true,
				Outcome:       "denied",
				PolicyVersion: 3,
				Code:          string(apierror.ErrPolFrozen),
				Reason:        "spending policy is frozen",
			},
			wantWouldApply:     false,
			wantStatus:         "",
			wantRejectionCode:  string(apierror.ErrPolFrozen),
			wantBalancesFrozen: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lf, dbMock, redisMock := newPreviewTestLedgerForge(t, false)
			var capturedLegs []model.PolicyLeg
			lf.datasource = &mockPolicyDataSource{
				IDataSource: lf.datasource,
				store: &mockPolicyStore{
					simulateFn: func(_ context.Context, keyID string, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
						assert.Equal(t, "key_agent_1", keyID)
						capturedLegs = legs
						return tc.projection, nil
					},
				},
			}

			dbMock.ExpectQuery(regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM ledgerforge.transactions WHERE reference = $1)`)).
				WithArgs("preview_ref_1").
				WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
			expectBalanceLite(dbMock, previewSourceID, "USD", 50000, 50000, 0, 0)
			expectBalanceLite(dbMock, previewDestinationID, "USD", 0, 0, 0, 0)
			allowLockRoundTrip(redisMock)

			preview, err := lf.PreviewTransaction(agentCtx, previewTransaction(100))
			require.NoError(t, err)
			require.Len(t, capturedLegs, 1)
			assert.Equal(t, previewSourceID, capturedLegs[0].Source)
			assert.Equal(t, previewDestinationID, capturedLegs[0].Destination)
			assert.Equal(t, "general_ledger_id", capturedLegs[0].SourceLedger)
			assert.Equal(t, "general_ledger_id", capturedLegs[0].DestinationLedger)
			assert.Equal(t, "10000", capturedLegs[0].Amount)

			assert.Equal(t, tc.wantWouldApply, preview.WouldApply)
			assert.Equal(t, tc.wantStatus, preview.Status)
			require.NotNil(t, preview.Policy)
			assert.Equal(t, tc.projection.Outcome, preview.Policy.Outcome)

			if tc.wantRejectionCode != "" {
				require.NotNil(t, preview.Rejection)
				assert.Equal(t, tc.wantRejectionCode, preview.Rejection.Code)
			} else {
				assert.Nil(t, preview.Rejection)
			}

			if tc.wantNoteSubstring != "" {
				found := false
				for _, n := range preview.Notes {
					if assert.ObjectsAreEqual(true, len(n) > 0) && regexp.MustCompile(tc.wantNoteSubstring).MatchString(n) {
						found = true
					}
				}
				assert.True(t, found, "expected note containing %q in %v", tc.wantNoteSubstring, preview.Notes)
			}

			if tc.wantBalancesFrozen {
				require.Len(t, preview.Balances, 2)
				assert.Equal(t, preview.Balances[0].CurrentBalance, preview.Balances[0].ResultingBalance)
				assert.Equal(t, preview.Balances[1].CurrentBalance, preview.Balances[1].ResultingBalance)
			}
			require.NoError(t, dbMock.ExpectationsWereMet())
		})
	}
}

func TestPolicyAINative_PreviewBulkTransactions(t *testing.T) {
	agentCtx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_agent_bulk"})

	t.Run("aggregate denial marks batch WouldApply false with note", func(t *testing.T) {
		lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
		var capturedLegs []model.PolicyLeg
		simCalls := 0
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				simulateFn: func(_ context.Context, keyID string, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
					simCalls++
					assert.Equal(t, "key_agent_bulk", keyID)
					capturedLegs = legs
					return &model.PolicyProjection{
						Evaluated: true,
						Outcome:   "denied",
						Code:      string(apierror.ErrPolDailyLimitExceeded),
						Reason:    "aggregate batch exceeds daily limit",
					}, nil
				},
			},
		}

		expectBalanceLite(dbMock, previewSourceID, "USD", 50000, 50000, 0, 0)
		expectBalanceLite(dbMock, previewDestinationID, "USD", 0, 0, 0, 0)

		req := &model.BulkTransactionRequest{
			SkipQueue: true,
			Transactions: []*model.Transaction{
				{Reference: "bulk_ref_1", Source: previewSourceID, Destination: previewDestinationID, Amount: 60, Precision: 100, Currency: "USD"},
				{Reference: "bulk_ref_2", Source: previewSourceID, Destination: previewDestinationID, Amount: 70, Precision: 100, Currency: "USD"},
			},
		}

		preview, err := lf.PreviewBulkTransactions(agentCtx, req)
		require.NoError(t, err)
		assert.Equal(t, 1, simCalls)
		require.Len(t, capturedLegs, 2)
		assert.Equal(t, "6000", capturedLegs[0].Amount)
		assert.Equal(t, "7000", capturedLegs[1].Amount)

		assert.False(t, preview.WouldApply)
		require.NotNil(t, preview.Policy)
		assert.Equal(t, "denied", preview.Policy.Outcome)
		assert.Contains(t, preview.Notes[len(preview.Notes)-1], string(apierror.ErrPolDailyLimitExceeded))
		require.Len(t, preview.Results, 2)
		for _, res := range preview.Results {
			assert.False(t, res.WouldApply)
			assert.Empty(t, res.Status)
			require.NotNil(t, res.Rejection)
			assert.Equal(t, string(apierror.ErrPolDailyLimitExceeded), res.Rejection.Code)
		}
		require.Len(t, preview.Balances, 2)
		for _, b := range preview.Balances {
			assert.Equal(t, b.CurrentBalance, b.ResultingBalance)
			assert.Equal(t, b.CurrentInflightDebitBalance, b.ResultingInflightDebitBalance)
			assert.Equal(t, b.CurrentInflightCreditBalance, b.ResultingInflightCreditBalance)
		}
		require.NoError(t, dbMock.ExpectationsWereMet())
	})

	t.Run("aggregate approval_required adds INFLIGHT note", func(t *testing.T) {
		lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				simulateFn: func(_ context.Context, _ string, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
					assert.Len(t, legs, 2)
					return &model.PolicyProjection{
						Evaluated: true,
						Outcome:   "approval_required",
					}, nil
				},
			},
		}

		dbMock.ExpectQuery(regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM ledgerforge.transactions WHERE reference = $1)`)).
			WithArgs("bulk_ref_a").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		dbMock.ExpectQuery(regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM ledgerforge.transactions WHERE reference = $1)`)).
			WithArgs("bulk_ref_b").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		expectBalanceLite(dbMock, previewSourceID, "USD", 50000, 50000, 0, 0)
		expectBalanceLite(dbMock, previewDestinationID, "USD", 0, 0, 0, 0)

		req := &model.BulkTransactionRequest{
			SkipQueue: true,
			Transactions: []*model.Transaction{
				{Reference: "bulk_ref_a", Source: previewSourceID, Destination: previewDestinationID, Amount: 40, Precision: 100, Currency: "USD"},
				{Reference: "bulk_ref_b", Source: previewSourceID, Destination: previewDestinationID, Amount: 40, Precision: 100, Currency: "USD"},
			},
		}

		preview, err := lf.PreviewBulkTransactions(agentCtx, req)
		require.NoError(t, err)
		assert.True(t, preview.WouldApply)
		require.NotNil(t, preview.Policy)
		assert.Equal(t, "approval_required", preview.Policy.Outcome)
		assert.Contains(t, preview.Notes[len(preview.Notes)-1], "INFLIGHT")
		require.NoError(t, dbMock.ExpectationsWereMet())
	})
}

func TestPolicyAINative_FreezeUnfreezePermissions(t *testing.T) {
	storeCalled := false
	lf := &LedgerForge{
		datasource: &mockPolicyDataSource{
			store: &mockPolicyStore{
				freezeFn: func(_ context.Context, keyID string, actor policy.Principal, reason string) (*model.PolicyFreezeState, error) {
					storeCalled = true
					return &model.PolicyFreezeState{APIKeyID: keyID, Frozen: true, Reason: reason, FrozenBy: actor.APIKeyID}, nil
				},
				unfreezeFn: func(_ context.Context, keyID string, _ policy.Principal) (*model.PolicyFreezeState, error) {
					storeCalled = true
					return &model.PolicyFreezeState{APIKeyID: keyID, Frozen: false}, nil
				},
			},
		},
	}

	unprivCtx := policy.WithPrincipal(context.Background(), policy.Principal{
		APIKeyID: "key_agent",
		Scopes:   []string{"transactions:write"},
	})

	_, err := lf.FreezeKeyPolicy(unprivCtx, "key_target", "runaway loop")
	require.Error(t, err)
	assert.True(t, errors.Is(err, policy.ErrDenied))
	v, ok := policy.ExtractViolation(err)
	require.True(t, ok)
	assert.Equal(t, apierror.ErrPolDenied, v.Code)
	assert.False(t, storeCalled)

	_, err = lf.UnfreezeKeyPolicy(unprivCtx, "key_target")
	require.Error(t, err)
	assert.True(t, errors.Is(err, policy.ErrDenied))
	assert.False(t, storeCalled)

	mgrCtx := policy.WithPrincipal(context.Background(), policy.Principal{
		APIKeyID: "key_admin",
		Scopes:   []string{"policies:write"},
	})

	frozen, err := lf.FreezeKeyPolicy(mgrCtx, "key_target", "runaway loop")
	require.NoError(t, err)
	assert.True(t, storeCalled)
	assert.True(t, frozen.Frozen)
	assert.Equal(t, "runaway loop", frozen.Reason)
	assert.Equal(t, "key_admin", frozen.FrozenBy)

	unfrozen, err := lf.UnfreezeKeyPolicy(mgrCtx, "key_target")
	require.NoError(t, err)
	assert.False(t, unfrozen.Frozen)
}

func TestPolicyAINative_StampTransactionProvenance(t *testing.T) {
	lf := &LedgerForge{
		datasource: &mockPolicyDataSource{
			store: &mockPolicyStore{
				delegationRootFn: func(_ context.Context, keyID string) (string, error) {
					if keyID == "key_child_agent" {
						return "key_root_org", nil
					}
					return keyID, nil
				},
			},
		},
	}

	t.Run("unauthenticated leaves Provenance nil", func(t *testing.T) {
		txn := &model.Transaction{Reference: "ref_anon"}
		lf.stampTransactionProvenance(context.Background(), txn, nil)
		assert.Nil(t, txn.Provenance)
	})

	t.Run("authenticated agent with intent and delegation root", func(t *testing.T) {
		ctx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_child_agent"})
		ctx = policy.WithIntent(ctx, model.PolicyIntent{
			Rationale: "pay cloud vendor invoice",
			TaskID:    "task_42",
			TraceID:   "trace_99",
		})
		txn := &model.Transaction{Reference: "ref_agent"}
		lf.stampTransactionProvenance(ctx, txn, nil)

		require.NotNil(t, txn.Provenance)
		assert.Equal(t, "key_child_agent", txn.Provenance.InitiatorKeyID)
		assert.Equal(t, "key_root_org", txn.Provenance.DelegationRootID)
		assert.Equal(t, "task_42", txn.Provenance.TaskID)
		assert.NotEmpty(t, txn.Provenance.IntentHash)
		assert.Empty(t, txn.Provenance.ApproverKeyID)
	})

	t.Run("enriches approver without overwriting existing initiator provenance", func(t *testing.T) {
		originalProv := &model.TransactionProvenance{
			InitiatorKeyID:    "key_child_agent",
			DelegationRootID:  "key_root_org",
			PolicyAdmissionID: "adm_1",
			PolicyVersion:     5,
			IntentHash:        "hash_abc",
			TaskID:            "task_42",
		}
		txn := &model.Transaction{
			Reference:  "ref_commit",
			Provenance: originalProv,
		}
		approverCtx := policy.WithPrincipal(context.Background(), policy.Principal{Master: true})
		admission := &model.PolicyAdmission{
			ID:         "adm_1",
			APIKeyID:   "key_child_agent",
			Version:    5,
			DecidedBy:  "key_human_approver",
			IntentHash: "hash_abc",
			TaskID:     "task_42",
		}
		lf.stampTransactionProvenance(approverCtx, txn, admission)

		require.NotNil(t, txn.Provenance)
		assert.Equal(t, "key_child_agent", txn.Provenance.InitiatorKeyID)
		assert.Equal(t, "key_root_org", txn.Provenance.DelegationRootID)
		assert.Equal(t, "adm_1", txn.Provenance.PolicyAdmissionID)
		assert.Equal(t, int64(5), txn.Provenance.PolicyVersion)
		assert.Equal(t, "key_human_approver", txn.Provenance.ApproverKeyID)
		// Original pointer must not be mutated in place.
		assert.Empty(t, originalProv.ApproverKeyID)
	})
}

func TestPolicyAINative_PolicyWebhooksNilSafe(t *testing.T) {
	assert.Equal(t, "policy.approval_required", WebhookEventPolicyApprovalRequired)
	assert.Equal(t, "policy.approved", WebhookEventPolicyApproved)
	assert.Equal(t, "policy.rejected", WebhookEventPolicyRejected)
	assert.Equal(t, "policy.denied", WebhookEventPolicyDenied)
	assert.Equal(t, "policy.frozen", WebhookEventPolicyFrozen)
	assert.Equal(t, "policy.unfrozen", WebhookEventPolicyUnfrozen)

	lf := &LedgerForge{} // asynqClient == nil
	assert.NotPanics(t, func() {
		lf.emitPolicyWebhook(WebhookEventPolicyDenied, map[string]any{"code": string(apierror.ErrPolDenied)})
		lf.emitPolicyWebhook(WebhookEventPolicyFrozen, &model.PolicyFreezeState{APIKeyID: "key_1", Frozen: true})
	})
}

func TestPolicyAINative_PrepareRefundClearsProvenanceAndPolicyMetadata(t *testing.T) {
	original := &model.Transaction{
		TransactionID: "txn_orig_1",
		Reference:     "ref_orig_1",
		Source:        "bln_src",
		Destination:   "bln_dst",
		Amount:        100,
		Precision:     100,
		Currency:      "USD",
		Status:        StatusApplied,
		Provenance: &model.TransactionProvenance{
			InitiatorKeyID:    "key_agent_1",
			PolicyAdmissionID: "adm_orig_1",
			ApproverKeyID:     "key_approver_1",
		},
		MetaData: map[string]interface{}{
			"policy_admission_id": "adm_orig_1",
			"policy_approval":     "approved",
			"inflight":            true,
			"order_id":            "ord_123",
		},
	}

	refund := prepareRefundTransaction(original, RefundOptions{SkipQueue: true})

	assert.Nil(t, refund.Provenance)
	assert.NotContains(t, refund.MetaData, "policy_admission_id")
	assert.NotContains(t, refund.MetaData, "policy_approval")
	assert.NotContains(t, refund.MetaData, "inflight")
	assert.Equal(t, "ord_123", refund.MetaData["order_id"])

	// Original transaction must remain completely unmutated.
	require.NotNil(t, original.Provenance)
	assert.Equal(t, "adm_orig_1", original.Provenance.PolicyAdmissionID)
	assert.Equal(t, "adm_orig_1", original.MetaData["policy_admission_id"])
	assert.Equal(t, "approved", original.MetaData["policy_approval"])
	assert.Equal(t, true, original.MetaData["inflight"])
}

func TestPolicyAINative_PreviewApprovalRequiredInflightBalancesAndCumulativeBulk(t *testing.T) {
	agentCtx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_agent_1"})

	t.Run("single preview sets inflight debit/credit balances and leaves settled balance unchanged", func(t *testing.T) {
		lf, dbMock, redisMock := newPreviewTestLedgerForge(t, false)
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				simulateFn: func(_ context.Context, _ string, _ []model.PolicyLeg) (*model.PolicyProjection, error) {
					return &model.PolicyProjection{
						Evaluated:     true,
						Outcome:       "approval_required",
						PolicyVersion: 2,
					}, nil
				},
			},
		}

		dbMock.ExpectQuery(regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM ledgerforge.transactions WHERE reference = $1)`)).
			WithArgs("preview_ref_1").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		expectBalanceLite(dbMock, previewSourceID, "USD", 50000, 50000, 0, 0)
		expectBalanceLite(dbMock, previewDestinationID, "USD", 0, 0, 0, 0)
		allowLockRoundTrip(redisMock)

		preview, err := lf.PreviewTransaction(agentCtx, previewTransaction(100))
		require.NoError(t, err)
		assert.True(t, preview.WouldApply)
		assert.Equal(t, StatusInflight, preview.Status)
		require.Len(t, preview.Balances, 2)

		src := preview.Balances[0]
		assert.Equal(t, "50000", src.CurrentBalance)
		assert.Equal(t, "50000", src.ResultingBalance)
		assert.Equal(t, "0", src.CurrentInflightDebitBalance)
		assert.Equal(t, "10000", src.ResultingInflightDebitBalance)

		dst := preview.Balances[1]
		assert.Equal(t, "0", dst.CurrentBalance)
		assert.Equal(t, "0", dst.ResultingBalance)
		assert.Equal(t, "0", dst.CurrentInflightCreditBalance)
		assert.Equal(t, "10000", dst.ResultingInflightCreditBalance)
		require.NoError(t, dbMock.ExpectationsWereMet())
	})

	t.Run("cumulative bulk approval_required fails item 2 when item 1 holds available funds inflight", func(t *testing.T) {
		lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				simulateFn: func(_ context.Context, _ string, _ []model.PolicyLeg) (*model.PolicyProjection, error) {
					return &model.PolicyProjection{
						Evaluated: true,
						Outcome:   "approval_required",
					}, nil
				},
			},
		}

		expectBalanceLite(dbMock, previewSourceID, "USD", 10000, 10000, 0, 0)
		expectBalanceLite(dbMock, previewDestinationID, "USD", 0, 0, 0, 0)
		dbMock.ExpectQuery(regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM ledgerforge.transactions WHERE reference = $1)`)).
			WithArgs("bulk_inf_1").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		dbMock.ExpectQuery(regexp.QuoteMeta(`SELECT EXISTS(SELECT 1 FROM ledgerforge.transactions WHERE reference = $1)`)).
			WithArgs("bulk_inf_2").
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

		req := &model.BulkTransactionRequest{
			SkipQueue: true,
			Inflight:  false,
			Transactions: []*model.Transaction{
				{Reference: "bulk_inf_1", Source: previewSourceID, Destination: previewDestinationID, Amount: 80, Precision: 100, Currency: "USD"},
				{Reference: "bulk_inf_2", Source: previewSourceID, Destination: previewDestinationID, Amount: 50, Precision: 100, Currency: "USD"},
			},
		}

		preview, err := lf.PreviewBulkTransactions(agentCtx, req)
		require.NoError(t, err)
		assert.False(t, req.Inflight, "caller request must not be mutated")
		assert.False(t, preview.WouldApply)
		require.Len(t, preview.Results, 2)
		assert.True(t, preview.Results[0].WouldApply)
		assert.Equal(t, StatusInflight, preview.Results[0].Status)
		assert.False(t, preview.Results[1].WouldApply)
		assert.Empty(t, preview.Results[1].Status)
		require.NotNil(t, preview.Results[1].Rejection)
		require.Len(t, preview.Balances, 2)
		assert.Equal(t, "8000", preview.Balances[0].ResultingInflightDebitBalance)
		assert.Equal(t, "10000", preview.Balances[0].ResultingBalance)
		require.NoError(t, dbMock.ExpectationsWereMet())
	})
}

func TestPolicyAINative_PreviewDeniedReturnsUnchangedBalances_SplitAndRefund(t *testing.T) {
	agentCtx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_agent_1"})

	t.Run("split preview denied keeps all balances unchanged", func(t *testing.T) {
		lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				simulateFn: func(_ context.Context, _ string, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
					assert.Len(t, legs, 2)
					return &model.PolicyProjection{
						Evaluated: true,
						Outcome:   "denied",
						Code:      string(apierror.ErrPolDailyLimitExceeded),
						Reason:    "split exceeds daily limit",
					}, nil
				},
			},
		}

		expectBalanceLite(dbMock, previewSourceID, "USD", 50000, 50000, 0, 0)
		expectBalanceLite(dbMock, "bln_dst_1", "USD", 1000, 1000, 0, 0)
		expectBalanceLite(dbMock, "bln_dst_2", "USD", 2000, 2000, 0, 0)

		txn := &model.Transaction{
			Reference: "split_denied_1",
			Source:    previewSourceID,
			Amount:    100,
			Precision: 100,
			Currency:  "USD",
			SkipQueue: true,
			Destinations: []model.Distribution{
				{Identifier: "bln_dst_1", Distribution: "50%"},
				{Identifier: "bln_dst_2", Distribution: "50%"},
			},
		}

		preview, err := lf.PreviewTransaction(agentCtx, txn)
		require.NoError(t, err)
		assert.False(t, preview.WouldApply)
		assert.Empty(t, preview.Status)
		require.NotNil(t, preview.Rejection)
		assert.Equal(t, string(apierror.ErrPolDailyLimitExceeded), preview.Rejection.Code)
		require.Len(t, preview.Balances, 3)
		for _, b := range preview.Balances {
			assert.Equal(t, b.CurrentBalance, b.ResultingBalance)
			assert.Equal(t, b.CurrentDebitBalance, b.ResultingDebitBalance)
			assert.Equal(t, b.CurrentCreditBalance, b.ResultingCreditBalance)
		}
		require.NoError(t, dbMock.ExpectationsWereMet())
	})

	t.Run("refund preview denied keeps all balances unchanged", func(t *testing.T) {
		lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				simulateFn: func(_ context.Context, _ string, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
					assert.Len(t, legs, 1)
					return &model.PolicyProjection{
						Evaluated: true,
						Outcome:   "denied",
						Code:      string(apierror.ErrPolFrozen),
						Reason:    "spending policy is frozen",
					}, nil
				},
			},
		}

		now := time.Now().UTC()
		txnCols := []string{
			"transaction_id", "parent_transaction", "source", "reference", "amount", "precise_amount", "precision",
			"currency", "destination", "description", "status", "created_at", "meta_data", "scheduled_for", "hash",
		}
		dbMock.ExpectQuery(`SELECT\s+t\.transaction_id[\s\S]+FROM\s+ledgerforge\.transactions`).
			WithArgs("txn_applied_1", 100, int64(0)).
			WillReturnRows(sqlmock.NewRows(txnCols).AddRow(
				"txn_applied_1", "", previewSourceID, "ref_applied_1", 100.0, "10000", 100.0,
				"USD", previewDestinationID, "orig", StatusApplied, now, []byte(`{}`), time.Time{}, "hash1",
			))
		dbMock.ExpectQuery(`SELECT EXISTS`).
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
		expectBalanceLite(dbMock, previewDestinationID, "USD", 10000, 10000, 0, 0)
		expectBalanceLite(dbMock, previewSourceID, "USD", 40000, 50000, 10000, 0)

		preview, err := lf.PreviewRefund(agentCtx, "txn_applied_1")
		require.NoError(t, err)
		assert.False(t, preview.WouldApply)
		assert.Empty(t, preview.Status)
		require.NotNil(t, preview.Rejection)
		assert.Equal(t, string(apierror.ErrPolFrozen), preview.Rejection.Code)
		require.Len(t, preview.Balances, 2)
		for _, b := range preview.Balances {
			assert.Equal(t, b.CurrentBalance, b.ResultingBalance)
			assert.Equal(t, b.CurrentDebitBalance, b.ResultingDebitBalance)
			assert.Equal(t, b.CurrentCreditBalance, b.ResultingCreditBalance)
		}
		require.NoError(t, dbMock.ExpectationsWereMet())
	})
}

func TestPolicyAINative_FrozenKeyBlockedFromCommitAndShortCircuitsIndicator(t *testing.T) {
	frozenPolicy := &model.KeyPolicy{
		APIKeyID:     "key_frozen_agent",
		Frozen:       true,
		FrozenBy:     "key_admin",
		FrozenReason: "runaway spend",
	}
	agentCtx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_frozen_agent"})

	t.Run("CommitInflightTransactionWithRef rejects frozen key before lock or DB", func(t *testing.T) {
		lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				getKeyPolicyFn: func(_ context.Context, keyID string) (*model.KeyPolicy, error) {
					assert.Equal(t, "key_frozen_agent", keyID)
					return frozenPolicy, nil
				},
			},
		}

		_, err := lf.CommitInflightTransactionWithRef(agentCtx, "txn_hold_1", big.NewInt(0), "ref_commit_1")
		require.Error(t, err)
		v, ok := policy.ExtractViolation(err)
		require.True(t, ok)
		assert.Equal(t, apierror.ErrPolFrozen, v.Code)
		assert.Equal(t, "key_admin", v.Details["frozen_by"])
		assert.Equal(t, "runaway spend", v.Details["reason"])
		require.NoError(t, dbMock.ExpectationsWereMet())
	})

	t.Run("admitDirectPolicy short-circuits frozen key before @indicator resolution", func(t *testing.T) {
		lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
		lf.datasource = &mockPolicyDataSource{
			IDataSource: lf.datasource,
			store: &mockPolicyStore{
				getKeyPolicyFn: func(_ context.Context, _ string) (*model.KeyPolicy, error) {
					return frozenPolicy, nil
				},
			},
		}

		txn := &model.Transaction{
			Reference:   "ref_frozen_indicator",
			Source:      "@NewIndicatorSrc",
			Destination: "@NewIndicatorDst",
			Amount:      10,
			Precision:   100,
			Currency:    "USD",
		}
		_, err := lf.admitDirectPolicy(agentCtx, txn)
		require.Error(t, err)
		v, ok := policy.ExtractViolation(err)
		require.True(t, ok)
		assert.Equal(t, apierror.ErrPolFrozen, v.Code)
		// Zero DB queries executed — @indicator balances were never resolved or created.
		require.NoError(t, dbMock.ExpectationsWereMet())
	})
}

func TestPolicyAINative_ClearCallerPolicyMetadata(t *testing.T) {
	agentCtx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_agent_9"})
	txn := &model.Transaction{
		MetaData: map[string]interface{}{
			"policy_admission_id":  "spoofed",
			"POLICY_APPROVAL":      "approved",
			"Policy_Custom":        "x",
			"provenance":           map[string]any{"initiator": "master"},
			"__execution_controls": map[string]any{"bypass": true},
			"order_id":             "ord_42",
		},
	}

	clearCallerPolicyMetadata(agentCtx, txn)

	assert.NotContains(t, txn.MetaData, "policy_admission_id")
	assert.NotContains(t, txn.MetaData, "POLICY_APPROVAL")
	assert.NotContains(t, txn.MetaData, "Policy_Custom")
	assert.NotContains(t, txn.MetaData, "provenance")
	assert.NotContains(t, txn.MetaData, "__execution_controls")
	assert.Equal(t, "ord_42", txn.MetaData["order_id"])
	assert.Equal(t, "key_agent_9", txn.MetaData["LEDGERFORGE_GENERATED_BY"])

	// Internal context must leave metadata untouched.
	internalTxn := &model.Transaction{
		MetaData: map[string]interface{}{
			"policy_admission_id": "adm_real",
		},
	}
	clearCallerPolicyMetadata(policy.Internal(agentCtx), internalTxn)
	assert.Equal(t, "adm_real", internalTxn.MetaData["policy_admission_id"])
}

func TestPolicyAINative_AdmitPolicyTransactions_NoDeniedWebhookOnDBError(t *testing.T) {
	lf, dbMock, _ := newPreviewTestLedgerForge(t, false)
	webhookRedis, webhookRedisMock := redismock.NewClientMock()
	lf.asynqClient = asynq.NewClientFromRedisClient(webhookRedis)

	dbErr := errors.New("pq: connection reset by peer")
	lf.datasource = &mockPolicyDataSource{
		IDataSource: lf.datasource,
		store: &mockPolicyStore{
			admitFn: func(_ context.Context, _, _ string, _ []model.PolicyLeg) (*model.PolicyAdmission, error) {
				return nil, dbErr
			},
		},
	}

	expectBalanceLite(dbMock, previewSourceID, "USD", 50000, 50000, 0, 0)
	expectBalanceLite(dbMock, previewDestinationID, "USD", 0, 0, 0, 0)

	agentCtx := policy.WithPrincipal(context.Background(), policy.Principal{APIKeyID: "key_agent_1"})
	txn := &model.Transaction{
		TransactionID: "txn_db_err",
		Reference:     "ref_db_err",
		Source:        previewSourceID,
		Destination:   previewDestinationID,
		Amount:        10,
		Precision:     100,
		Currency:      "USD",
	}

	_, err := lf.admitPolicyTransactions(agentCtx, txn.Reference, []*model.Transaction{txn})
	require.ErrorIs(t, err, dbErr)
	// No webhook enqueue commands were sent to Redis on a non-policy DB error.
	require.NoError(t, webhookRedisMock.ExpectationsWereMet())
	require.NoError(t, dbMock.ExpectationsWereMet())
}
