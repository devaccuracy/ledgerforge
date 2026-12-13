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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
	"github.com/sirupsen/logrus"
)

type policyApproverKey struct{}

func withPolicyApprovalProvenance(ctx context.Context, a *model.PolicyAdmission) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, policyApproverKey{}, a)
}

func policyApprovalFromContext(ctx context.Context) *model.PolicyAdmission {
	a, _ := ctx.Value(policyApproverKey{}).(*model.PolicyAdmission)
	return a
}

func (l *LedgerForge) emitPolicyWebhook(event string, payload any) {
	if l == nil || l.asynqClient == nil || event == "" {
		return
	}
	if err := l.SendWebhook(NewWebhook{Event: event, Payload: payload}); err != nil {
		logrus.WithError(err).WithField("event", event).Warn("failed to enqueue policy webhook")
	}
}

func (l *LedgerForge) stampTransactionProvenance(ctx context.Context, t *model.Transaction, a *model.PolicyAdmission) {
	if t == nil {
		return
	}
	var prov model.TransactionProvenance
	if t.Provenance != nil {
		prov = *t.Provenance
	}

	if a != nil {
		if prov.PolicyAdmissionID == "" && a.ID != "" {
			prov.PolicyAdmissionID = a.ID
		}
		if prov.PolicyVersion == 0 && a.Version != 0 {
			prov.PolicyVersion = a.Version
		}
		if prov.InitiatorKeyID == "" && a.APIKeyID != "" {
			prov.InitiatorKeyID = a.APIKeyID
		}
		if prov.IntentHash == "" && a.IntentHash != "" {
			prov.IntentHash = a.IntentHash
		}
		if prov.TaskID == "" && a.TaskID != "" {
			prov.TaskID = a.TaskID
		}
		if prov.ApproverKeyID == "" && a.DecidedBy != "" {
			prov.ApproverKeyID = a.DecidedBy
		}
	}

	p := policy.FromContext(ctx)
	if prov.InitiatorKeyID == "" {
		if p.APIKeyID != "" {
			prov.InitiatorKeyID = p.APIKeyID
		} else if p.Master {
			prov.InitiatorKeyID = "master"
		}
	}

	if prov.DelegationRootID == "" && prov.InitiatorKeyID != "" && prov.InitiatorKeyID != "master" {
		if store := l.policyStore(); store != nil {
			if root, err := store.KeyDelegationRoot(ctx, prov.InitiatorKeyID); err == nil && root != "" {
				prov.DelegationRootID = root
			} else {
				prov.DelegationRootID = prov.InitiatorKeyID
			}
		} else {
			prov.DelegationRootID = prov.InitiatorKeyID
		}
	}

	intent := policy.IntentFromContext(ctx)
	if prov.IntentHash == "" && intent.IntentHash != "" {
		prov.IntentHash = intent.IntentHash
	}
	if prov.TaskID == "" && intent.TaskID != "" {
		prov.TaskID = intent.TaskID
	}

	if prov.IsEmpty() {
		t.Provenance = nil
		return
	}
	t.Provenance = &prov
}

// SimulatePolicy runs a read-only evaluation of the caller's effective spending
// policy against legs for dry-run previews. It returns nil, nil when no
// API-key spending policy applies (master key, unauthenticated, internal
// fan-out, or unavailable policy store).
func (l *LedgerForge) SimulatePolicy(ctx context.Context, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
	p := policy.FromContext(ctx)
	if p.Master || p.APIKeyID == "" || policy.IsInternal(ctx) {
		return nil, nil
	}
	store := l.policyStore()
	if store == nil {
		return nil, nil
	}
	return store.SimulatePolicy(ctx, p.APIKeyID, legs)
}

func (l *LedgerForge) policyStore() policy.Store {
	store, _ := l.datasource.(policy.Store)
	return store
}

func (l *LedgerForge) effectiveKeyPolicy(ctx context.Context) (*model.KeyPolicy, error) {
	p := policy.FromContext(ctx)
	if p.Master || p.APIKeyID == "" || policy.IsInternal(ctx) {
		return nil, nil
	}
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage is unavailable for authenticated transactions")
	}
	return store.GetKeyPolicy(ctx, p.APIKeyID)
}

func (l *LedgerForge) policyLeg(ctx context.Context, t *model.Transaction) (model.PolicyLeg, error) {
	source, destination, err := l.getSourceAndDestination(ctx, t)
	if err != nil {
		return model.PolicyLeg{}, err
	}
	t.Source = source.BalanceID
	t.Destination = destination.BalanceID
	if t.PreciseAmount == nil {
		t.PreciseAmount = model.ApplyPrecision(t)
	}
	if t.PreciseAmount == nil || t.PreciseAmount.Sign() < 0 {
		return model.PolicyLeg{}, policy.ErrDenied
	}
	return model.PolicyLeg{TransactionID: t.TransactionID, Reference: t.Reference, Source: t.Source, Destination: t.Destination, SourceLedger: source.LedgerID, DestinationLedger: destination.LedgerID, Currency: t.Currency, Precision: t.Precision, Amount: t.PreciseAmount.String()}, nil
}

func (l *LedgerForge) denyIfPolicyFrozen(ctx context.Context, p *model.KeyPolicy, identity string) error {
	if p == nil || !p.Frozen {
		return nil
	}
	details := map[string]any{
		"frozen_by": p.FrozenBy,
		"reason":    p.FrozenReason,
	}
	err := policy.Deny(apierror.ErrPolFrozen, "agent spending policy is frozen", details)
	l.emitPolicyWebhook(WebhookEventPolicyDenied, map[string]any{
		"api_key_id": p.APIKeyID,
		"identity":   identity,
		"code":       string(apierror.ErrPolFrozen),
		"reason":     "agent spending policy is frozen",
		"details":    details,
	})
	return err
}

func (l *LedgerForge) admitPolicyTransactions(ctx context.Context, identity string, txns []*model.Transaction) (*model.PolicyAdmission, error) {
	legs := make([]model.PolicyLeg, 0, len(txns))
	for _, t := range txns {
		leg, err := l.policyLeg(ctx, t)
		if err != nil {
			return nil, err
		}
		legs = append(legs, leg)
	}
	a, err := (policy.Engine{Store: l.policyStore()}).Admit(ctx, identity, legs)
	if err != nil {
		v, hasViolation := policy.ExtractViolation(err)
		if hasViolation || errors.Is(err, policy.ErrDenied) || errors.Is(err, policy.ErrIdentityConflict) {
			p := policy.FromContext(ctx)
			code := string(apierror.ErrPolDenied)
			reason := err.Error()
			var details map[string]any
			if hasViolation {
				if v.Code != "" {
					code = string(v.Code)
				}
				if v.Message != "" {
					reason = v.Message
				}
				details = v.Details
			}
			l.emitPolicyWebhook(WebhookEventPolicyDenied, map[string]any{
				"api_key_id": p.APIKeyID,
				"identity":   identity,
				"code":       code,
				"reason":     reason,
				"details":    details,
				"legs":       legs,
			})
		}
		return nil, err
	}
	if a != nil {
		// A retry reuses the original transaction identities and reservation.
		ids := map[string]string{}
		for _, leg := range a.Legs {
			ids[leg.Reference] = leg.TransactionID
		}
		for _, t := range txns {
			t.TransactionID = ids[t.Reference]
			policy.Apply(a, t)
			l.stampTransactionProvenance(ctx, t, a)
		}
		if a.Decision == "pending" {
			l.emitPolicyWebhook(WebhookEventPolicyApprovalRequired, a)
		}
	}
	return a, nil
}

func (l *LedgerForge) admitQueuedPolicy(ctx context.Context, t *model.Transaction, split []*model.Transaction) (context.Context, error) {
	clearCallerPolicyMetadata(ctx, t)
	for _, leg := range split {
		clearCallerPolicyMetadata(ctx, leg)
	}
	if refund, ok := ctx.Value(policyRefundKey{}).(policyRefundAdmission); ok && refund.admission != nil {
		policy.Apply(refund.admission, t)
		l.stampTransactionProvenance(ctx, t, refund.admission)
	}
	p, err := l.effectiveKeyPolicy(ctx)
	if err != nil {
		return ctx, err
	}
	if p == nil {
		l.stampTransactionProvenance(ctx, t, nil)
		for _, leg := range split {
			l.stampTransactionProvenance(ctx, leg, nil)
		}
		if policyMarked(t) {
			legs := split
			if len(legs) == 0 {
				legs = []*model.Transaction{t}
			} else {
				updateSplitTransactions(legs, t.TransactionID, t.Reference)
			}
			for _, leg := range legs {
				if err := l.verifyPolicyExecution(ctx, leg); err != nil {
					return ctx, err
				}
			}
		}
		return ctx, nil
	}
	if err := l.denyIfPolicyFrozen(ctx, p, t.Reference); err != nil {
		return ctx, err
	}
	legs := split
	if len(legs) == 0 {
		legs = []*model.Transaction{t}
	} else {
		updateSplitTransactions(legs, t.TransactionID, t.Reference)
	}
	a, err := l.admitPolicyTransactions(ctx, t.Reference, legs)
	if err != nil {
		return ctx, err
	}
	policy.Apply(a, t)
	l.stampTransactionProvenance(ctx, t, a)
	return policy.Internal(ctx), nil
}

func (l *LedgerForge) admitBulkPolicy(ctx context.Context, req *model.BulkTransactionRequest) (context.Context, error) {
	for _, t := range req.Transactions {
		if t != nil {
			clearCallerPolicyMetadata(ctx, t)
		}
	}
	p, err := l.effectiveKeyPolicy(ctx)
	if err != nil {
		return ctx, err
	}
	if p == nil {
		for _, t := range req.Transactions {
			if t != nil {
				l.stampTransactionProvenance(ctx, t, nil)
			}
		}
		return ctx, nil
	}
	if err := l.denyIfPolicyFrozen(ctx, p, "bulk"); err != nil {
		return ctx, err
	}
	legs := []*model.Transaction{}
	refs := []string{}
	for _, t := range req.Transactions {
		if t == nil {
			return ctx, fmt.Errorf("nil bulk transaction")
		}
		if err = t.ValidateAmount(); err != nil {
			return ctx, err
		}
		setTransactionMetadata(t)
		refs = append(refs, t.Reference)
		if len(t.Sources) > 0 || len(t.Destinations) > 0 {
			split, e := l.handleSplitTransactions(ctx, t)
			if e != nil {
				return ctx, e
			}
			updateSplitTransactions(split, t.TransactionID, t.Reference)
			legs = append(legs, split...)
		} else {
			legs = append(legs, t)
		}
	}
	raw, _ := json.Marshal(refs)
	sum := sha256.Sum256(raw)
	a, err := l.admitPolicyTransactions(ctx, "bulk:"+hex.EncodeToString(sum[:]), legs)
	if err != nil {
		return ctx, err
	}
	for _, t := range req.Transactions {
		policy.Apply(a, t)
		l.stampTransactionProvenance(ctx, t, a)
	}
	if a != nil && a.Decision != "not_required" {
		req.Inflight = true
	}
	return policy.Internal(ctx), nil
}

func policyMarked(t *model.Transaction) bool {
	_, ok := t.MetaData["policy_admission_id"]
	return ok
}

func (l *LedgerForge) verifyPolicyExecution(ctx context.Context, t *model.Transaction) error {
	if !policyMarked(t) {
		return nil
	}
	if t.Status == StatusCommit {
		return l.checkPolicyCommit(ctx, t.ParentTransaction)
	}
	if t.Status == StatusVoid {
		return nil
	}
	store := l.policyStore()
	if store == nil {
		return fmt.Errorf("policy storage unavailable")
	}
	a, err := store.VerifyPolicyLeg(ctx, t)
	if err != nil {
		return err
	}
	if a == nil {
		return policy.ErrDenied
	}
	policy.Apply(a, t)
	for _, leg := range a.Legs {
		if leg.Reference == t.Reference {
			t.TransactionID = leg.TransactionID
		}
	}
	return nil
}

func (l *LedgerForge) admitDirectPolicy(ctx context.Context, t *model.Transaction) (context.Context, error) {
	clearCallerPolicyMetadata(ctx, t)
	p, err := l.effectiveKeyPolicy(ctx)
	if err != nil {
		return ctx, err
	}
	if p == nil {
		l.stampTransactionProvenance(ctx, t, nil)
		return ctx, nil
	}
	if err := l.denyIfPolicyFrozen(ctx, p, t.Reference); err != nil {
		return ctx, err
	}
	if err := t.ValidateAmount(); err != nil {
		return ctx, err
	}
	setTransactionMetadata(t)
	setTransactionStatus(t)
	if len(t.Sources) > 0 || len(t.Destinations) > 0 {
		return ctx, fmt.Errorf("direct policy recording requires resolved legs; use QueueTransaction for splits")
	}
	_, err = l.admitPolicyTransactions(ctx, t.Reference, []*model.Transaction{t})
	return policy.Internal(ctx), err
}

func (l *LedgerForge) checkPolicyCommit(ctx context.Context, id string) error {
	if store := l.policyStore(); store != nil {
		return store.CheckPolicyCommit(ctx, id)
	}
	return nil
}

func (l *LedgerForge) releasePolicyCapacity(ctx context.Context, id string) {
	if store := l.policyStore(); store != nil {
		if err := store.ReleasePolicyLeg(ctx, id); err != nil {
			logrus.WithError(err).WithField("transaction_id", id).Error("release policy reservation")
		}
	}
}

func (l *LedgerForge) GetKeyPolicy(ctx context.Context, key string) (*model.KeyPolicy, error) {
	p := policy.FromContext(ctx)
	if !p.CanManagePolicies() && p.APIKeyID != key {
		return nil, policy.ErrDenied
	}
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage unavailable")
	}
	return store.GetKeyPolicy(ctx, key)
}

func (l *LedgerForge) PutKeyPolicy(ctx context.Context, p model.KeyPolicy) (*model.KeyPolicy, error) {
	if !policy.FromContext(ctx).CanManagePolicies() {
		return nil, policy.ErrDenied
	}
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage unavailable")
	}
	return store.PutKeyPolicy(ctx, p)
}

func (l *LedgerForge) DeleteKeyPolicy(ctx context.Context, key string) error {
	if !policy.FromContext(ctx).CanManagePolicies() {
		return policy.ErrDenied
	}
	store := l.policyStore()
	if store == nil {
		return fmt.Errorf("policy storage unavailable")
	}
	return store.DeleteKeyPolicy(ctx, key)
}

func (l *LedgerForge) FreezeKeyPolicy(ctx context.Context, keyID, reason string) (*model.PolicyFreezeState, error) {
	p := policy.FromContext(ctx)
	if !p.CanManagePolicies() {
		return nil, policy.Deny(apierror.ErrPolDenied, "insufficient permissions to freeze key policy", nil)
	}
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage unavailable")
	}
	state, err := store.FreezeKeyPolicy(ctx, keyID, p, reason)
	if err != nil {
		return nil, err
	}
	l.emitPolicyWebhook(WebhookEventPolicyFrozen, state)
	return state, nil
}

func (l *LedgerForge) UnfreezeKeyPolicy(ctx context.Context, keyID string) (*model.PolicyFreezeState, error) {
	p := policy.FromContext(ctx)
	if !p.CanManagePolicies() {
		return nil, policy.Deny(apierror.ErrPolDenied, "insufficient permissions to unfreeze key policy", nil)
	}
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage unavailable")
	}
	state, err := store.UnfreezeKeyPolicy(ctx, keyID, p)
	if err != nil {
		return nil, err
	}
	l.emitPolicyWebhook(WebhookEventPolicyUnfrozen, state)
	return state, nil
}

func (l *LedgerForge) PolicyCapacity(ctx context.Context, key string) ([]model.PolicyCapacity, error) {
	p := policy.FromContext(ctx)
	if !p.CanManagePolicies() && p.APIKeyID != key {
		return nil, policy.ErrDenied
	}
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage unavailable")
	}
	return store.PolicyCapacity(ctx, key)
}

func (l *LedgerForge) ListPolicyApprovals(ctx context.Context) ([]model.PolicyAdmission, error) {
	p := policy.FromContext(ctx)
	if !p.CanApprove() && p.APIKeyID == "" {
		return nil, policy.ErrDenied
	}
	key := p.APIKeyID
	if p.CanApprove() {
		key = ""
	}
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage unavailable")
	}
	return store.ListPolicyApprovals(ctx, key)
}

func (l *LedgerForge) DecidePolicyApprovalWithReason(ctx context.Context, id string, approve bool, reason string) (*model.PolicyAdmission, error) {
	if reason != "" {
		ctx = policy.WithDecisionReason(ctx, reason)
	}
	return l.DecidePolicyApproval(ctx, id, approve)
}

func (l *LedgerForge) DecidePolicyApproval(ctx context.Context, id string, approve bool) (*model.PolicyAdmission, error) {
	store := l.policyStore()
	if store == nil {
		return nil, fmt.Errorf("policy storage unavailable")
	}
	a, err := store.DecidePolicyApproval(ctx, id, policy.FromContext(ctx), approve)
	if err != nil {
		return nil, err
	}
	holds, err := store.PolicyHoldIDs(ctx, id)
	if err != nil {
		return a, err
	}
	if len(holds) == 0 {
		return a, fmt.Errorf("approval hold has not been recorded yet; retry this decision")
	}
	commitCtx := policy.Internal(ctx)
	if approve {
		commitCtx = withPolicyApprovalProvenance(commitCtx, a)
	}
	for _, hold := range holds {
		if approve {
			_, err = l.CommitInflightTransactionWithRef(commitCtx, hold, big.NewInt(0), "policy_approve_"+id+"_"+hold)
		} else {
			_, err = l.VoidInflightTransactionWithRef(policy.Internal(ctx), hold, "policy_reject_"+id+"_"+hold)
		}
		if err != nil {
			// A completed child makes decision retries idempotent.
			if approve && classifyInflightError(err) == "ALREADY_VOIDED" {
				return a, err
			}
			if l.isTerminalInflightError(err) {
				continue
			}
			return a, err
		}
	}
	if approve {
		l.emitPolicyWebhook(WebhookEventPolicyApproved, a)
	} else {
		l.emitPolicyWebhook(WebhookEventPolicyRejected, a)
	}
	return a, nil
}

func clearCallerPolicyMetadata(ctx context.Context, t *model.Transaction) {
	if t == nil || policy.IsInternal(ctx) {
		return
	}
	if t.MetaData != nil {
		for k := range t.MetaData {
			lower := strings.ToLower(k)
			if strings.HasPrefix(lower, "policy_") || lower == "provenance" || lower == "__execution_controls" {
				delete(t.MetaData, k)
			}
		}
	}
	if p := policy.FromContext(ctx); !p.Master && p.APIKeyID != "" {
		if t.MetaData == nil {
			t.MetaData = make(map[string]interface{})
		}
		t.MetaData["LEDGERFORGE_GENERATED_BY"] = p.APIKeyID
	}
}

func (l *LedgerForge) verifyQueuedPolicy(ctx context.Context, t *model.Transaction) error {
	if t.Status == StatusCommit || t.QueueAction == StatusCommit {
		return l.checkPolicyCommit(ctx, t.ParentTransaction)
	}
	store := l.policyStore()
	if store == nil {
		return nil
	}
	a, err := store.VerifyPolicyLeg(ctx, t)
	if err != nil {
		return err
	}
	policy.Apply(a, t)
	return nil
}

func (l *LedgerForge) failPolicyTransactions(ctx context.Context, txns []*model.Transaction) {
	for _, t := range txns {
		if !policyMarked(t) {
			continue
		}
		// A terminal row consumes the unique posting reference before capacity is
		// released, preventing a concurrent retry from posting after the release.
		rejected := cloneTransactionForAsync(t)
		rejected.Status = StatusRejected
		rejected.Atomic = false
		model.ApplyPrecision(rejected)
		if _, err := l.datasource.RecordTransaction(ctx, rejected); err != nil {
			if !IsDuplicateReferenceError(err) {
				logrus.WithError(err).Error("persist failed policy admission")
			}
			continue
		}
		l.releasePolicyCapacity(ctx, t.TransactionID)
	}
}

func (l *LedgerForge) failPolicyBulk(ctx context.Context, txns []*model.Transaction) {
	for _, t := range txns {
		if t == nil || !policyMarked(t) {
			continue
		}
		if len(t.Sources) == 0 && len(t.Destinations) == 0 {
			l.failPolicyTransactions(ctx, []*model.Transaction{t})
			continue
		}
		split, err := l.handleSplitTransactions(ctx, t)
		if err != nil {
			continue
		}
		updateSplitTransactions(split, t.TransactionID, t.Reference)
		for _, leg := range split {
			if err := l.verifyPolicyExecution(ctx, leg); err == nil {
				l.failPolicyTransactions(ctx, []*model.Transaction{leg})
			}
		}
	}
}

type policyRefundKey struct{}
type policyRefundAdmission struct {
	admission    *model.PolicyAdmission
	transactions []*model.Transaction
}

func (l *LedgerForge) admitRefundPolicy(ctx context.Context, parent string, opts RefundOptions) (context.Context, error) {
	p, err := l.effectiveKeyPolicy(ctx)
	if err != nil || p == nil {
		return ctx, err
	}
	if err := l.denyIfPolicyFrozen(ctx, p, "refund:"+parent); err != nil {
		return ctx, err
	}
	txns := []*model.Transaction{}
	for offset := int64(0); ; offset += 100 {
		originals, err := l.datasource.GetRefundableTransactionsByParentID(ctx, parent, 100, offset)
		if err != nil {
			return ctx, err
		}
		for _, original := range originals {
			if err = l.validateTransactionForRefund(ctx, original); err != nil {
				if isTransactionAlreadyRefundedError(err) {
					continue
				}
				return ctx, err
			}
			refund := prepareRefundTransaction(cloneTransactionForAsync(original), opts)
			clearCallerPolicyMetadata(ctx, refund)
			setTransactionMetadata(refund)
			txns = append(txns, refund)
		}
		if len(originals) < 100 {
			break
		}
	}
	if len(txns) == 0 {
		return ctx, nil
	}
	sort.Slice(txns, func(i, j int) bool { return txns[i].Reference < txns[j].Reference })
	refs := []string{}
	for _, t := range txns {
		refs = append(refs, t.Reference)
	}
	raw, _ := json.Marshal(refs)
	sum := sha256.Sum256(raw)
	a, err := l.admitPolicyTransactions(ctx, "refund:"+parent+":"+hex.EncodeToString(sum[:]), txns)
	if err != nil {
		return ctx, err
	}
	ctx = context.WithValue(ctx, policyRefundKey{}, policyRefundAdmission{admission: a, transactions: txns})
	return policy.Internal(ctx), nil
}

func (l *LedgerForge) failPolicyRefund(ctx context.Context) {
	if refund, ok := ctx.Value(policyRefundKey{}).(policyRefundAdmission); ok {
		l.failPolicyTransactions(ctx, refund.transactions)
	}
}
