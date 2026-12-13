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

package database

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
	"github.com/stretchr/testify/require"
)

func policyIntPtr(v int) *int { return &v }

func policyTestStore(t *testing.T) (*Datasource, string) {
	t.Helper()
	d := openRealTestDB(t)
	key := model.GenerateUUIDWithSuffix("policy_test")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.policy_bindings WHERE admission_id IN (SELECT admission_id FROM ledgerforge.policy_admissions WHERE api_key_id=$1)`, key)
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.policy_admissions WHERE api_key_id=$1`, key)
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.policy_usage WHERE api_key_id=$1`, key)
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.policy_usage_hourly WHERE api_key_id=$1`, key)
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.policy_usage_lifetime WHERE api_key_id=$1`, key)
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.policy_rules WHERE api_key_id=$1`, key)
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.key_policies WHERE api_key_id=$1`, key)
	})
	return &d, key
}

func policyTestLeg(ref, amount string) model.PolicyLeg {
	return model.PolicyLeg{TransactionID: model.GenerateUUIDWithSuffix("txn"), Reference: ref, Source: "source", Destination: "destination", SourceLedger: "ledger", DestinationLedger: "ledger", Currency: "USD", Precision: 100, Amount: amount}
}

func TestPolicyPostgresParallelLimitsAndRetry(t *testing.T) {
	d, key := policyTestStore(t)
	ctx := context.Background()
	_, err := d.PutKeyPolicy(ctx, model.KeyPolicy{APIKeyID: key, Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, DailyLimit: "100"}}})
	require.NoError(t, err)
	var accepted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	errors := make(chan error, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ref := fmt.Sprintf("%s_%d", key, i)
			_, e := d.AdmitPolicy(ctx, key, ref, []model.PolicyLeg{policyTestLeg(ref, "11")})
			if e == nil {
				accepted.Add(1)
			} else if !isPolicyDenied(e) {
				errors <- e
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errors)
	for e := range errors {
		require.NoError(t, e)
	}
	require.Equal(t, int32(9), accepted.Load())
	capacity, err := d.PolicyCapacity(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "99", capacity[0].Used)
	require.Equal(t, "1", *capacity[0].Remaining)
	require.Equal(t, time.Now().UTC().Format("2006-01-02"), capacity[0].Day.Format("2006-01-02"))
	// Race many retries of one identity: a single additional reservation.
	_, err = d.PutKeyPolicy(ctx, model.KeyPolicy{APIKeyID: key, Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, DailyLimit: "1000"}}})
	require.NoError(t, err)
	ids := make(chan string, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, e := d.AdmitPolicy(ctx, key, "retry", []model.PolicyLeg{policyTestLeg(key+"retry", "10")})
			if e != nil {
				t.Errorf("retry admission: %v", e)
				return
			}
			ids <- a.ID
		}()
	}
	wg.Wait()
	close(ids)
	var first string
	for id := range ids {
		if first == "" {
			first = id
		}
		require.Equal(t, first, id)
	}
	capacity, err = d.PolicyCapacity(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "109", capacity[0].Used)
	_, err = d.AdmitPolicy(ctx, key, "retry", []model.PolicyLeg{policyTestLeg(key+"retry", "11")})
	require.ErrorIs(t, err, policy.ErrIdentityConflict)
}

func isPolicyDenied(err error) bool { return errors.Is(err, policy.ErrDenied) }
func TestPolicyPostgresAggregateAllowlistsAndExactAmounts(t *testing.T) {
	d, key := policyTestStore(t)
	ctx := context.Background()
	p := model.KeyPolicy{APIKeyID: key, Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, MaxTransaction: "10", DailyLimit: "100"}}, BalanceIDs: []string{"source", "destination"}, LedgerIDs: []string{"ledger"}}
	_, err := d.PutKeyPolicy(ctx, p)
	require.NoError(t, err)
	_, err = d.AdmitPolicy(ctx, key, "aggregate", []model.PolicyLeg{policyTestLeg(key+"a", "6"), policyTestLeg(key+"b", "6")})
	require.ErrorIs(t, err, policy.ErrDenied)
	forbidden := policyTestLeg(key+"forbidden", "1")
	forbidden.Destination = "outside"
	_, err = d.AdmitPolicy(ctx, key, "forbidden", []model.PolicyLeg{forbidden})
	require.ErrorIs(t, err, policy.ErrDenied)
	forbidden = policyTestLeg(key+"precision", "1")
	forbidden.Precision = 1
	_, err = d.AdmitPolicy(ctx, key, "precision", []model.PolicyLeg{forbidden})
	require.ErrorIs(t, err, policy.ErrDenied)
	p.Rules[0].MaxTransaction = "9007199254740993"
	p.Rules[0].DailyLimit = "9007199254740993"
	_, err = d.PutKeyPolicy(ctx, p)
	require.NoError(t, err)
	_, err = d.AdmitPolicy(ctx, key, "exact", []model.PolicyLeg{policyTestLeg(key+"exact", "9007199254740993")})
	require.NoError(t, err)
	_, err = d.AdmitPolicy(ctx, key, "extra", []model.PolicyLeg{policyTestLeg(key+"extra", "1")})
	require.ErrorIs(t, err, policy.ErrDenied)
	capacity, err := d.PolicyCapacity(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "9007199254740993", capacity[0].Used)
}

func TestPolicyPostgresDecisionAuthorityAndFinality(t *testing.T) {
	d, key := policyTestStore(t)
	ctx := context.Background()
	_, err := d.PutKeyPolicy(ctx, model.KeyPolicy{APIKeyID: key, Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, ApprovalAbove: "10"}}})
	require.NoError(t, err)
	leg := policyTestLeg(key+"hold", "11")
	a, err := d.AdmitPolicy(ctx, key, "hold", []model.PolicyLeg{leg})
	require.NoError(t, err)
	require.Equal(t, "pending", a.Decision)
	require.ErrorIs(t, d.CheckPolicyCommit(ctx, leg.TransactionID), policy.ErrApprovalRequired)
	_, err = d.DecidePolicyApproval(ctx, a.ID, policy.Principal{APIKeyID: key, Scopes: []string{"approvals:write"}}, true)
	require.ErrorIs(t, err, policy.ErrDenied)
	_, err = d.DecidePolicyApproval(ctx, a.ID, policy.Principal{APIKeyID: "other", Scopes: []string{"*:*"}}, true)
	require.ErrorIs(t, err, policy.ErrDenied)
	a, err = d.DecidePolicyApproval(ctx, a.ID, policy.Principal{Master: true}, false)
	require.NoError(t, err)
	require.Equal(t, "rejected", a.Decision)
	_, err = d.DecidePolicyApproval(ctx, a.ID, policy.Principal{Master: true}, true)
	require.Error(t, err)
	require.ErrorIs(t, d.CheckPolicyCommit(ctx, leg.TransactionID), policy.ErrApprovalRequired)
	// Removing a policy does not remove its outstanding approval boundary.
	require.NoError(t, d.DeleteKeyPolicy(ctx, key))
	require.ErrorIs(t, d.CheckPolicyCommit(ctx, leg.TransactionID), policy.ErrApprovalRequired)
	p, err := d.GetKeyPolicy(ctx, key)
	require.NoError(t, err)
	require.Nil(t, p)
}

func TestPolicyDelegatedSharedBudgetsAndRetriesPostgres(t *testing.T) {
	d := openRealTestDB(t)
	ctx := context.Background()
	scopes := []string{"api-keys:write", "transactions:write", "approvals:write"}
	root, err := d.CreateAPIKey(ctx, "root", model.GenerateUUIDWithSuffix("owner"), scopes, time.Now().Add(time.Hour))
	require.NoError(t, err)
	rootCtx := policy.WithPrincipal(ctx, policy.Principal{APIKeyID: root.APIKeyID, Scopes: scopes})
	child, err := d.CreateAPIKey(rootCtx, "child", root.OwnerID, scopes, root.ExpiresAt)
	require.NoError(t, err)
	childCtx := policy.WithPrincipal(ctx, policy.Principal{APIKeyID: child.APIKeyID, Scopes: scopes})
	grandchild, err := d.CreateAPIKey(childCtx, "grandchild", root.OwnerID, scopes, root.ExpiresAt)
	require.NoError(t, err)
	_, err = d.PutKeyPolicy(ctx, model.KeyPolicy{APIKeyID: root.APIKeyID, Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, MaxTransaction: "50", DailyLimit: "100", ApprovalAbove: "40"}}})
	require.NoError(t, err)
	_, err = d.AdmitPolicy(ctx, grandchild.APIKeyID, "denied", []model.PolicyLeg{policyTestLeg(model.GenerateUUIDWithSuffix("ref"), "60")})
	require.ErrorIs(t, err, policy.ErrDenied)
	narrow := model.KeyPolicy{APIKeyID: child.APIKeyID, Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, MaxTransaction: "20", DailyLimit: "100", ApprovalAbove: "10"}}}
	_, err = d.PutKeyPolicy(ctx, narrow)
	require.NoError(t, err)
	narrow.Rules[0].MaxTransaction = "51"
	_, err = d.PutKeyPolicy(ctx, narrow)
	require.ErrorIs(t, err, policy.ErrDenied)
	inherited, err := d.GetKeyPolicy(ctx, grandchild.APIKeyID)
	require.NoError(t, err)
	require.Equal(t, "20", inherited.Rules[0].MaxTransaction)
	require.Len(t, inherited.InheritedFrom, 2)
	firstLeg := policyTestLeg(model.GenerateUUIDWithSuffix("ref"), "11")
	first, err := d.AdmitPolicy(ctx, grandchild.APIKeyID, "first", []model.PolicyLeg{firstLeg})
	require.NoError(t, err)
	require.Equal(t, "pending", first.Decision)
	var accepted atomic.Int32
	start := make(chan struct{})
	failures := make(chan error, 40)
	var wg sync.WaitGroup
	ids := []string{root.APIKeyID, child.APIKeyID, grandchild.APIKeyID}
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ref := model.GenerateUUIDWithSuffix("delegated_ref")
			_, err := d.AdmitPolicy(ctx, ids[i%len(ids)], ref, []model.PolicyLeg{policyTestLeg(ref, "11")})
			if err == nil {
				accepted.Add(1)
			} else if !isPolicyDenied(err) {
				failures <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	require.Equal(t, int32(8), accepted.Load())
	retryIDs := make(chan string, 20)
	retryErrors := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			retry, err := d.AdmitPolicy(ctx, grandchild.APIKeyID, "first", []model.PolicyLeg{firstLeg})
			if err != nil {
				retryErrors <- err
			} else {
				retryIDs <- retry.ID
			}
		}()
	}
	wg.Wait()
	close(retryIDs)
	close(retryErrors)
	for err := range retryErrors {
		require.NoError(t, err)
	}
	require.Len(t, retryIDs, 20)
	for id := range retryIDs {
		require.Equal(t, first.ID, id)
	}
	for _, id := range ids {
		capacity, err := d.PolicyCapacity(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "1", *capacity[0].Remaining)
		var shared string
		for _, budget := range capacity[0].Budgets {
			if budget.APIKeyID == root.APIKeyID {
				shared = budget.Used
			}
		}
		require.Equal(t, "99", shared)
	}
	// Neither deletion nor a new child resets inherited capacity.
	require.NoError(t, d.DeleteKeyPolicy(ctx, child.APIKeyID))
	_, err = d.AdmitPolicy(ctx, grandchild.APIKeyID, "no-reset", []model.PolicyLeg{policyTestLeg(model.GenerateUUIDWithSuffix("ref"), "2")})
	require.ErrorIs(t, err, policy.ErrDenied)
	// Reparenting would evade both shared budgets and independent review.
	_, err = d.Conn.ExecContext(ctx, `UPDATE ledgerforge.api_keys SET parent_api_key_id=NULL WHERE api_key_id=$1`, child.APIKeyID)
	require.Error(t, err)
}

func TestPolicyDelegatedAuthLookupPreservesAncestryPostgres(t *testing.T) {
	d := openRealTestDB(t)
	ctx := context.Background()
	scopes := []string{"transactions:write"}
	root, err := d.CreateAPIKey(ctx, "lookup-root", model.GenerateUUIDWithSuffix("owner"), scopes, time.Now().Add(time.Hour))
	require.NoError(t, err)
	rootCtx := policy.WithPrincipal(ctx, policy.Principal{APIKeyID: root.APIKeyID, Scopes: scopes})
	child, err := d.CreateAPIKey(rootCtx, "lookup-child", root.OwnerID, scopes, root.ExpiresAt)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.api_keys WHERE api_key_id=$1`, child.APIKeyID)
		_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.api_keys WHERE api_key_id=$1`, root.APIKeyID)
	})
	_, err = d.PutKeyPolicy(ctx, model.KeyPolicy{APIKeyID: root.APIKeyID, Rules: []model.SpendingRule{{Currency: "USD", Precision: 100, MaxTransaction: "50", DailyLimit: "100", ApprovalAbove: "40"}}})
	require.NoError(t, err)
	for _, path := range []string{"indexed", "legacy"} {
		t.Run(path, func(t *testing.T) {
			if path == "legacy" {
				_, err := d.Conn.ExecContext(ctx, `UPDATE ledgerforge.api_keys SET key_prefix=NULL WHERE api_key_id=$1`, child.APIKeyID)
				require.NoError(t, err)
			}
			resolved, err := d.GetAPIKey(ctx, child.Key)
			require.NoError(t, err)
			require.Equal(t, root.APIKeyID, resolved.ParentAPIKeyID)
			require.Equal(t, child.APIKeyID, resolved.APIKeyID)
			require.Empty(t, resolved.Key)
			inherited, err := d.GetKeyPolicy(ctx, resolved.APIKeyID)
			require.NoError(t, err)
			require.Equal(t, []string{root.APIKeyID}, inherited.InheritedFrom)
			_, err = d.AdmitPolicy(ctx, resolved.APIKeyID, path+"-denied", []model.PolicyLeg{policyTestLeg(model.GenerateUUIDWithSuffix("ref"), "60")})
			require.ErrorIs(t, err, policy.ErrDenied)
			_, err = d.AdmitPolicy(ctx, resolved.APIKeyID, path+"-allowed", []model.PolicyLeg{policyTestLeg(model.GenerateUUIDWithSuffix("ref"), "10")})
			require.NoError(t, err)
			var prefix, parent string
			require.NoError(t, d.Conn.QueryRowContext(ctx, `SELECT key_prefix,parent_api_key_id FROM ledgerforge.api_keys WHERE api_key_id=$1`, child.APIKeyID).Scan(&prefix, &parent))
			require.Equal(t, getKeyPrefix(child.Key), prefix)
			require.Equal(t, root.APIKeyID, parent, "backfilling the prefix must preserve ancestry")
		})
	}
	capacity, err := d.PolicyCapacity(ctx, child.APIKeyID)
	require.NoError(t, err)
	require.Equal(t, "20", capacity[0].Used)
	require.Equal(t, "80", *capacity[0].Remaining)
}

func TestPolicyFreezeMultiWindowVelocityAndSimulationPostgres(t *testing.T) {
	d, key := policyTestStore(t)
	ctx := context.Background()
	master := policy.Principal{Master: true}

	// Freezing a key with no rules still blocks admission and simulation.
	state, err := d.FreezeKeyPolicy(ctx, key, master, "kill switch test")
	require.NoError(t, err)
	require.True(t, state.Frozen)
	require.Equal(t, "kill switch test", state.Reason)

	gp, err := d.GetKeyPolicy(ctx, key)
	require.NoError(t, err)
	require.NotNil(t, gp)
	require.True(t, gp.Frozen)

	_, err = d.AdmitPolicy(ctx, key, "frozen-admit", []model.PolicyLeg{policyTestLeg(key+"frz", "10")})
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok := policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolFrozen, v.Code)

	proj, err := d.SimulatePolicy(ctx, key, []model.PolicyLeg{policyTestLeg(key+"frz-sim", "10")})
	require.NoError(t, err)
	require.NotNil(t, proj)
	require.Equal(t, "denied", proj.Outcome)
	require.Equal(t, string(apierror.ErrPolFrozen), proj.Code)

	// Unfreezing a key that had no rules restores clean nil policy.
	state, err = d.UnfreezeKeyPolicy(ctx, key, master)
	require.NoError(t, err)
	require.False(t, state.Frozen)
	gp, err = d.GetKeyPolicy(ctx, key)
	require.NoError(t, err)
	require.Nil(t, gp)

	// Configure multi-window limits, velocity caps, directional allowlists, and approval TTL.
	_, err = d.PutKeyPolicy(ctx, model.KeyPolicy{
		APIKeyID:              key,
		SourceBalanceIDs:      []string{"source"},
		DestinationBalanceIDs: []string{"destination"},
		SourceLedgerIDs:       []string{"ledger"},
		DestinationLedgerIDs:  []string{"ledger"},
		Rules: []model.SpendingRule{{
			Currency:           "USD",
			Precision:          100,
			MaxTransaction:     "50",
			HourlyLimit:        "60",
			DailyLimit:         "100",
			LifetimeLimit:      "200",
			MaxTxnsPerHour:     policyIntPtr(3),
			MaxTxnsPerDay:      policyIntPtr(5),
			ApprovalAbove:      "30",
			ApprovalTTLSeconds: policyIntPtr(180),
		}},
	})
	require.NoError(t, err)

	// Directional allowlist denial returns POL_BALANCE_NOT_ALLOWED.
	badDir := policyTestLeg(key+"bad-dir", "10")
	badDir.Source = "destination"
	badDir.Destination = "source"
	_, err = d.AdmitPolicy(ctx, key, "bad-dir", []model.PolicyLeg{badDir})
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok = policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolBalanceNotAllowed, v.Code)

	// SimulatePolicy is read-only and predicts approval_required + TTL.
	proj, err = d.SimulatePolicy(ctx, key, []model.PolicyLeg{policyTestLeg(key+"sim-hold", "35")})
	require.NoError(t, err)
	require.Equal(t, "approval_required", proj.Outcome)
	require.NotNil(t, proj.ApprovalTTLSeconds)
	require.Equal(t, 180, *proj.ApprovalTTLSeconds)
	require.Len(t, proj.RemainingAfter, 1)
	require.Equal(t, "65", *proj.RemainingAfter[0].Remaining)
	require.Equal(t, "25", *proj.RemainingAfter[0].HourlyRemaining)
	require.Equal(t, "165", *proj.RemainingAfter[0].LifetimeRemaining)

	// Split transaction (2 legs of same currency) counts as 2 legs against velocity caps.
	intentCtx := policy.WithIntent(ctx, model.PolicyIntent{
		Rationale: "split payout",
		TaskID:    "task-42",
		TraceID:   "trace-99",
	})
	a1, err := d.AdmitPolicy(intentCtx, key, "split-1", []model.PolicyLeg{
		policyTestLeg(key+"split1a", "15"),
		policyTestLeg(key+"split1b", "20"),
	})
	require.NoError(t, err)
	require.Equal(t, "pending", a1.Decision)
	require.Equal(t, "split payout", a1.Rationale)
	require.Equal(t, "task-42", a1.TaskID)
	require.Equal(t, "trace-99", a1.TraceID)
	require.NotEmpty(t, a1.IntentHash)
	require.NotNil(t, a1.ExpiresAt)

	// Self-approval returns POL_SELF_APPROVAL_DENIED.
	_, err = d.DecidePolicyApproval(ctx, a1.ID, policy.Principal{APIKeyID: key, Scopes: []string{"approvals:write"}}, true)
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok = policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolSelfApprovalDenied, v.Code)

	// Independent approval persists DecisionReason.
	decided, err := d.DecidePolicyApproval(policy.WithDecisionReason(ctx, "approved by ops"), a1.ID, master, true)
	require.NoError(t, err)
	require.Equal(t, "approved", decided.Decision)
	require.Equal(t, "approved by ops", decided.DecisionReason)

	// Second txn within hourly limit (35 + 20 = 55 <= 60) succeeds (txn_count becomes 3).
	_, err = d.AdmitPolicy(ctx, key, "txn-2", []model.PolicyLeg{policyTestLeg(key+"t2", "20")})
	require.NoError(t, err)

	// Third txn hits MaxTxnsPerHour = 3 with POL_VELOCITY_EXCEEDED.
	_, err = d.AdmitPolicy(ctx, key, "txn-3", []model.PolicyLeg{policyTestLeg(key+"t3", "1")})
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok = policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolVelocityExceeded, v.Code)
	require.Equal(t, "hour", v.Details["window"])
	require.Equal(t, 1, v.Details["requested_count"])

	// PolicyCapacity reports all windows and counts.
	capRows, err := d.PolicyCapacity(ctx, key)
	require.NoError(t, err)
	require.Len(t, capRows, 1)
	require.Equal(t, "55", capRows[0].Used)
	require.Equal(t, "45", *capRows[0].Remaining)
	require.Equal(t, "5", *capRows[0].HourlyRemaining)
	require.Equal(t, "145", *capRows[0].LifetimeRemaining)
	require.Equal(t, 3, capRows[0].Budgets[0].HourlyTxnCount)
	require.Equal(t, 3, capRows[0].Budgets[0].DailyTxnCount)

	// KeyDelegationRoot returns key itself for a root key.
	rootID, err := d.KeyDelegationRoot(ctx, key)
	require.NoError(t, err)
	require.Equal(t, key, rootID)
}

func TestPolicyKillSwitchEscalationPreventionPostgres(t *testing.T) {
	d := openRealTestDB(t)
	ctx := context.Background()
	scopes := []string{"api-keys:write", "policies:write", "transactions:write"}
	root, err := d.CreateAPIKey(ctx, "ks-root", model.GenerateUUIDWithSuffix("owner"), scopes, time.Now().Add(time.Hour))
	require.NoError(t, err)
	rootPrincipal := policy.Principal{APIKeyID: root.APIKeyID, Scopes: scopes}
	child, err := d.CreateAPIKey(policy.WithPrincipal(ctx, rootPrincipal), "ks-child", root.OwnerID, scopes, root.ExpiresAt)
	require.NoError(t, err)
	childPrincipal := policy.Principal{APIKeyID: child.APIKeyID, Scopes: scopes}
	grandchild, err := d.CreateAPIKey(policy.WithPrincipal(ctx, childPrincipal), "ks-grandchild", root.OwnerID, scopes, root.ExpiresAt)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, id := range []string{grandchild.APIKeyID, child.APIKeyID, root.APIKeyID} {
			_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.key_policies WHERE api_key_id=$1`, id)
			_, _ = d.Conn.ExecContext(ctx, `DELETE FROM ledgerforge.api_keys WHERE api_key_id=$1`, id)
		}
	})

	master := policy.Principal{Master: true}

	// Master freezes child: neither root nor child may unfreeze or downgrade the freeze.
	_, err = d.FreezeKeyPolicy(ctx, child.APIKeyID, master, "master incident freeze")
	require.NoError(t, err)

	_, err = d.UnfreezeKeyPolicy(ctx, child.APIKeyID, rootPrincipal)
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok := policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolDenied, v.Code)

	_, err = d.FreezeKeyPolicy(ctx, child.APIKeyID, rootPrincipal, "downgrade attempt")
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok = policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolDenied, v.Code)

	// Frozen child cannot unfreeze itself or manage freeze state of its descendants.
	_, err = d.UnfreezeKeyPolicy(ctx, child.APIKeyID, childPrincipal)
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok = policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolFrozen, v.Code)

	_, err = d.FreezeKeyPolicy(ctx, grandchild.APIKeyID, childPrincipal, "frozen actor freeze")
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok = policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolFrozen, v.Code)

	// Master can lift its own freeze.
	_, err = d.UnfreezeKeyPolicy(ctx, child.APIKeyID, master)
	require.NoError(t, err)

	// Child freezes grandchild; root (strict ancestor of freezer) has authority to unfreeze.
	_, err = d.FreezeKeyPolicy(ctx, grandchild.APIKeyID, childPrincipal, "child freeze")
	require.NoError(t, err)
	state, err := d.UnfreezeKeyPolicy(ctx, grandchild.APIKeyID, rootPrincipal)
	require.NoError(t, err)
	require.False(t, state.Frozen)
}

func TestPolicyExpiredApprovalDenialPostgres(t *testing.T) {
	d, key := policyTestStore(t)
	ctx := context.Background()
	master := policy.Principal{Master: true}

	_, err := d.PutKeyPolicy(ctx, model.KeyPolicy{
		APIKeyID: key,
		Rules: []model.SpendingRule{{
			Currency:           "USD",
			Precision:          100,
			ApprovalAbove:      "10",
			ApprovalTTLSeconds: policyIntPtr(60),
		}},
	})
	require.NoError(t, err)

	adm, err := d.AdmitPolicy(ctx, key, "expiring-approval", []model.PolicyLeg{policyTestLeg(key+"exp", "20")})
	require.NoError(t, err)
	require.Equal(t, "pending", adm.Decision)
	require.NotNil(t, adm.ExpiresAt)

	// Backdate expires_at into the past to simulate TTL expiration deterministically.
	_, err = d.Conn.ExecContext(ctx, `UPDATE ledgerforge.policy_admissions SET expires_at = now() - interval '5 seconds' WHERE admission_id = $1`, adm.ID)
	require.NoError(t, err)

	// Approving an expired request is denied with POL_DENIED.
	_, err = d.DecidePolicyApproval(ctx, adm.ID, master, true)
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok := policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolDenied, v.Code)

	// Rejecting an expired request is still allowed.
	decided, err := d.DecidePolicyApproval(ctx, adm.ID, master, false)
	require.NoError(t, err)
	require.Equal(t, "rejected", decided.Decision)
}

func TestPolicyBulkMultiLegVelocityEnforcementPostgres(t *testing.T) {
	d, key := policyTestStore(t)
	ctx := context.Background()

	_, err := d.PutKeyPolicy(ctx, model.KeyPolicy{
		APIKeyID: key,
		Rules: []model.SpendingRule{{
			Currency:       "USD",
			Precision:      100,
			DailyLimit:     "1000",
			MaxTxnsPerHour: policyIntPtr(2),
			MaxTxnsPerDay:  policyIntPtr(4),
		}},
	})
	require.NoError(t, err)

	threeLegs := []model.PolicyLeg{
		policyTestLeg(key+"bulk1", "5"),
		policyTestLeg(key+"bulk2", "5"),
		policyTestLeg(key+"bulk3", "5"),
	}

	// SimulatePolicy denies 3-leg bulk against MaxTxnsPerHour=2 with requested_count=3.
	proj, err := d.SimulatePolicy(ctx, key, threeLegs)
	require.NoError(t, err)
	require.Equal(t, "denied", proj.Outcome)
	require.Equal(t, string(apierror.ErrPolVelocityExceeded), proj.Code)
	require.Equal(t, "hour", proj.Details["window"])
	require.Equal(t, 3, proj.Details["requested_count"])

	// AdmitPolicy enforces the same velocity check.
	_, err = d.AdmitPolicy(ctx, key, "bulk-3", threeLegs)
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok := policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolVelocityExceeded, v.Code)
	require.Equal(t, 3, v.Details["requested_count"])

	// 2-leg bulk succeeds and consumes 2 velocity slots.
	_, err = d.AdmitPolicy(ctx, key, "bulk-2", threeLegs[:2])
	require.NoError(t, err)

	capRows, err := d.PolicyCapacity(ctx, key)
	require.NoError(t, err)
	require.Len(t, capRows, 1)
	require.Equal(t, 2, capRows[0].Budgets[0].HourlyTxnCount)
	require.Equal(t, 2, capRows[0].Budgets[0].DailyTxnCount)

	// Next 1-leg txn is denied because 2+1 > 2.
	_, err = d.AdmitPolicy(ctx, key, "bulk-next", []model.PolicyLeg{policyTestLeg(key+"bulk4", "5")})
	require.ErrorIs(t, err, policy.ErrDenied)
	v, ok = policy.ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolVelocityExceeded, v.Code)
	require.Equal(t, 1, v.Details["requested_count"])
}
