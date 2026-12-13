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
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"time"

	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
)

var _ policy.Store = (*Datasource)(nil)

func (d *Datasource) GetKeyPolicy(ctx context.Context, id string) (*model.KeyPolicy, error) {
	ids, err := keyAncestry(ctx, d.Conn, id)
	if err != nil {
		return nil, err
	}
	frozen, err := checkAncestryFrozen(ctx, d.Conn, ids)
	if err != nil {
		return nil, err
	}
	policies, err := ancestorPolicies(ctx, d.Conn, ids)
	if err != nil {
		return nil, err
	}
	eff := policy.Intersect(id, policies)
	if frozen != nil {
		if eff == nil {
			eff = &model.KeyPolicy{APIKeyID: id}
		}
		eff.Frozen = true
		eff.FrozenBy = frozen.FrozenBy
		eff.FrozenReason = frozen.Reason
		eff.FrozenAt = frozen.FrozenAt
	}
	return eff, nil
}

func (d *Datasource) PutKeyPolicy(ctx context.Context, p model.KeyPolicy) (*model.KeyPolicy, error) {
	if p.APIKeyID == "" {
		return nil, fmt.Errorf("api_key_id is required")
	}
	if err := policy.Validate(p); err != nil {
		return nil, err
	}
	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := lockPolicyAncestry(ctx, tx, p.APIKeyID)
	if err != nil {
		return nil, err
	}
	if err = checkPolicyManagementTarget(ctx, tx, p.APIKeyID); err != nil {
		return nil, err
	}
	ancestors, err := ancestorPolicies(ctx, tx, ids[1:])
	if err != nil {
		return nil, err
	}
	if err = policy.ValidateNarrowing(p, policy.Intersect(p.APIKeyID, ancestors)); err != nil {
		return nil, err
	}
	p.InheritedFrom = nil
	p.Frozen = false
	p.FrozenBy = ""
	p.FrozenReason = ""
	p.FrozenAt = nil
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	var frozenAt sql.NullTime
	err = tx.QueryRowContext(ctx, `INSERT INTO ledgerforge.key_policies(api_key_id,document) VALUES($1,$2)
 ON CONFLICT(api_key_id) DO UPDATE SET document=EXCLUDED.document,version=key_policies.version+1,enabled=TRUE
 RETURNING version,frozen,frozen_reason,frozen_by,frozen_at`, p.APIKeyID, string(raw)).Scan(&p.Version, &p.Frozen, &p.FrozenReason, &p.FrozenBy, &frozenAt)
	if err != nil {
		return nil, err
	}
	if frozenAt.Valid {
		t := frozenAt.Time.UTC()
		p.FrozenAt = &t
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM ledgerforge.policy_rules WHERE api_key_id=$1`, p.APIKeyID); err != nil {
		return nil, err
	}
	for _, r := range p.Rules {
		_, err = tx.ExecContext(ctx, `INSERT INTO ledgerforge.policy_rules(
 api_key_id,currency,precision,max_transaction,daily_limit,hourly_limit,lifetime_limit,max_txns_per_hour,max_txns_per_day,approval_above,approval_ttl_seconds
) VALUES($1,$2,$3,NULLIF($4,'')::numeric,NULLIF($5,'')::numeric,NULLIF($6,'')::numeric,NULLIF($7,'')::numeric,$8,$9,NULLIF($10,'')::numeric,$11)`,
			p.APIKeyID, r.Currency, r.Precision,
			r.MaxTransaction, r.DailyLimit, r.HourlyLimit, r.LifetimeLimit,
			r.MaxTxnsPerHour, r.MaxTxnsPerDay,
			r.ApprovalAbove, r.ApprovalTTLSeconds)
		if err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &p, nil
}

func (d *Datasource) DeleteKeyPolicy(ctx context.Context, id string) error {
	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = lockPolicyAncestry(ctx, tx, id); err != nil {
		return err
	}
	if err = checkPolicyManagementTarget(ctx, tx, id); err != nil {
		return err
	}
	// Disabling a local policy never disables any inherited restriction.
	if _, err = tx.ExecContext(ctx, `UPDATE ledgerforge.key_policies SET enabled=FALSE,version=version+1 WHERE api_key_id=$1`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *Datasource) FreezeKeyPolicy(ctx context.Context, targetKeyID string, actor policy.Principal, reason string) (*model.PolicyFreezeState, error) {
	if !actor.CanManagePolicies() {
		return nil, policy.Deny(apierror.ErrPolDenied, "insufficient permissions to manage policies", nil)
	}
	if targetKeyID == "" {
		return nil, fmt.Errorf("api_key_id is required")
	}
	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = lockPolicyAncestry(ctx, tx, targetKeyID); err != nil {
		return nil, err
	}
	if err = checkPolicyManagementTarget(policy.WithPrincipal(ctx, actor), tx, targetKeyID); err != nil {
		return nil, err
	}
	if !actor.Master {
		actorAncestry, err := keyAncestry(ctx, tx, actor.APIKeyID)
		if err != nil {
			return nil, err
		}
		if f, err := checkAncestryFrozen(ctx, tx, actorAncestry); err != nil {
			return nil, err
		} else if f != nil {
			return nil, policy.Deny(apierror.ErrPolFrozen, "frozen key cannot manage freeze state", map[string]any{
				"frozen_by_key_id": f.APIKeyID,
			})
		}
	}
	var existingFrozen bool
	var existingFrozenBy string
	err = tx.QueryRowContext(ctx, `SELECT frozen,frozen_by FROM ledgerforge.key_policies WHERE api_key_id=$1 FOR UPDATE`, targetKeyID).Scan(&existingFrozen, &existingFrozenBy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil && existingFrozen {
		ok, err := actorControlsFreezer(ctx, tx, actor, existingFrozenBy)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, policy.Deny(apierror.ErrPolDenied, "insufficient authority to modify existing freeze", map[string]any{
				"frozen_by": existingFrozenBy,
			})
		}
	}
	actorID := actor.APIKeyID
	if actor.Master {
		actorID = "master"
	}
	var state model.PolicyFreezeState
	var frozenAt sql.NullTime
	err = tx.QueryRowContext(ctx, `INSERT INTO ledgerforge.key_policies(api_key_id,document,enabled,frozen,frozen_reason,frozen_by,frozen_at)
 VALUES($1,'{}',FALSE,TRUE,$2,$3,now())
 ON CONFLICT(api_key_id) DO UPDATE SET frozen=TRUE,frozen_reason=EXCLUDED.frozen_reason,frozen_by=EXCLUDED.frozen_by,frozen_at=now(),version=key_policies.version+1
 RETURNING api_key_id,frozen,frozen_reason,frozen_by,frozen_at`, targetKeyID, reason, actorID).Scan(&state.APIKeyID, &state.Frozen, &state.Reason, &state.FrozenBy, &frozenAt)
	if err != nil {
		return nil, err
	}
	if frozenAt.Valid {
		t := frozenAt.Time.UTC()
		state.FrozenAt = &t
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &state, nil
}

func (d *Datasource) UnfreezeKeyPolicy(ctx context.Context, targetKeyID string, actor policy.Principal) (*model.PolicyFreezeState, error) {
	if !actor.CanManagePolicies() {
		return nil, policy.Deny(apierror.ErrPolDenied, "insufficient permissions to manage policies", nil)
	}
	if targetKeyID == "" {
		return nil, fmt.Errorf("api_key_id is required")
	}
	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = lockPolicyAncestry(ctx, tx, targetKeyID); err != nil {
		return nil, err
	}
	if err = checkPolicyManagementTarget(policy.WithPrincipal(ctx, actor), tx, targetKeyID); err != nil {
		return nil, err
	}
	if !actor.Master {
		actorAncestry, err := keyAncestry(ctx, tx, actor.APIKeyID)
		if err != nil {
			return nil, err
		}
		if f, err := checkAncestryFrozen(ctx, tx, actorAncestry); err != nil {
			return nil, err
		} else if f != nil {
			return nil, policy.Deny(apierror.ErrPolFrozen, "frozen key cannot manage freeze state", map[string]any{
				"frozen_by_key_id": f.APIKeyID,
			})
		}
	}
	var existingFrozen bool
	var existingFrozenBy string
	err = tx.QueryRowContext(ctx, `SELECT frozen,frozen_by FROM ledgerforge.key_policies WHERE api_key_id=$1 FOR UPDATE`, targetKeyID).Scan(&existingFrozen, &existingFrozenBy)
	if errors.Is(err, sql.ErrNoRows) {
		return &model.PolicyFreezeState{APIKeyID: targetKeyID, Frozen: false}, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if existingFrozen && !actor.Master && existingFrozenBy != "" {
		if targetKeyID == actor.APIKeyID && existingFrozenBy != actor.APIKeyID {
			return nil, policy.Deny(apierror.ErrPolDenied, "key cannot unfreeze itself after external freeze", map[string]any{
				"frozen_by": existingFrozenBy,
			})
		}
		ok, err := actorControlsFreezer(ctx, tx, actor, existingFrozenBy)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, policy.Deny(apierror.ErrPolDenied, "insufficient authority to unfreeze policy frozen by higher or external authority", map[string]any{
				"frozen_by": existingFrozenBy,
			})
		}
	}
	var state model.PolicyFreezeState
	var frozenAt sql.NullTime
	err = tx.QueryRowContext(ctx, `UPDATE ledgerforge.key_policies
 SET frozen=FALSE,frozen_reason='',frozen_by='',frozen_at=NULL,version=version+1
 WHERE api_key_id=$1
 RETURNING api_key_id,frozen,frozen_reason,frozen_by,frozen_at`, targetKeyID).Scan(&state.APIKeyID, &state.Frozen, &state.Reason, &state.FrozenBy, &frozenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return &model.PolicyFreezeState{APIKeyID: targetKeyID, Frozen: false}, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if frozenAt.Valid {
		t := frozenAt.Time.UTC()
		state.FrozenAt = &t
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &state, nil
}

func policyFingerprint(legs []model.PolicyLeg) (string, []byte, error) {
	canonical := append([]model.PolicyLeg(nil), legs...)
	for i := range canonical {
		canonical[i].TransactionID = ""
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(raw)
	stored, err := json.Marshal(legs)
	return hex.EncodeToString(sum[:]), stored, err
}

func scanAdmission(row interface{ Scan(...interface{}) error }) (*model.PolicyAdmission, error) {
	var a model.PolicyAdmission
	var raw []byte
	var expiresAt sql.NullTime
	err := row.Scan(
		&a.ID, &a.APIKeyID, &a.Identity, &a.Version, &a.Day,
		&a.Decision, &a.DecidedBy, &a.DecisionReason,
		&a.Rationale, &a.TaskID, &a.TraceID, &a.IntentHash,
		&expiresAt, &raw,
	)
	if err != nil {
		return nil, err
	}
	if expiresAt.Valid {
		t := expiresAt.Time.UTC()
		a.ExpiresAt = &t
	}
	err = json.Unmarshal(raw, &a.Legs)
	return &a, err
}

const admissionColumns = `admission_id,api_key_id,identity,version,day,decision,decided_by,decision_reason,rationale,task_id,trace_id,intent_hash,expires_at,legs`

func remainingMinor(limit, used *big.Int) *big.Int {
	rem := new(big.Int).Sub(limit, used)
	if rem.Sign() < 0 {
		rem.SetInt64(0)
	}
	return rem
}

func minRemaining(current *string, limitStr string, used *big.Int) *string {
	if limitStr == "" {
		return current
	}
	limit, _ := policy.Integer(limitStr)
	rem := remainingMinor(limit, used)
	if current == nil {
		v := rem.String()
		return &v
	}
	prior, _ := policy.Integer(*current)
	if rem.Cmp(prior) < 0 {
		v := rem.String()
		return &v
	}
	return current
}

func (d *Datasource) AdmitPolicy(ctx context.Context, key, identity string, legs []model.PolicyLeg) (*model.PolicyAdmission, error) {
	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := lockPolicyAncestry(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	if frozen, err := checkAncestryFrozen(ctx, tx, ids); err != nil {
		return nil, err
	} else if frozen != nil {
		return nil, policy.Deny(apierror.ErrPolFrozen, "agent spending policy is frozen", map[string]any{
			"frozen_by_key_id": frozen.APIKeyID,
			"reason":           frozen.Reason,
		})
	}
	policies, err := ancestorPolicies(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	fingerprint, stored, err := policyFingerprint(legs)
	if err != nil {
		return nil, err
	}
	var oldFingerprint string
	err = tx.QueryRowContext(ctx, `SELECT fingerprint FROM ledgerforge.policy_admissions WHERE api_key_id=$1 AND identity=$2`, key, identity).Scan(&oldFingerprint)
	if err == nil {
		if fingerprint != oldFingerprint {
			return nil, policy.NewViolation(policy.ErrIdentityConflict, apierror.ErrPolIdentityConflict, "policy idempotency identity already has different transaction details", map[string]any{
				"identity": identity,
			})
		}
		a, e := scanAdmission(tx.QueryRowContext(ctx, `SELECT `+admissionColumns+` FROM ledgerforge.policy_admissions WHERE api_key_id=$1 AND identity=$2`, key, identity))
		if e != nil {
			return nil, e
		}
		if a.Decision == "rejected" {
			return nil, policy.Deny(apierror.ErrPolDenied, "policy admission was rejected", map[string]any{"admission_id": a.ID})
		}
		var released bool
		e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ledgerforge.policy_bindings WHERE admission_id=$1 AND released>0)`, a.ID).Scan(&released)
		if e != nil {
			return nil, e
		}
		if released {
			return nil, policy.Deny(apierror.ErrPolDenied, "policy admission capacity was already released", map[string]any{"admission_id": a.ID})
		}
		return a, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	p := policy.Intersect(key, policies)
	if p == nil {
		return nil, nil
	}
	if p.DenyAll {
		return nil, policy.Deny(apierror.ErrPolDenied, "spending policy denies all transactions", nil)
	}
	if len(legs) == 0 {
		return nil, fmt.Errorf("policy admission requires transaction legs")
	}
	version := p.Version
	rules := map[string]model.SpendingRule{}
	for _, r := range p.Rules {
		rules[policy.RuleKey(r.Currency, r.Precision)] = r
	}
	totals := map[string]*big.Int{}
	legCounts := map[string]int{}
	for _, leg := range legs {
		n, e := policy.Integer(leg.Amount)
		if e != nil {
			return nil, e
		}
		k := policy.RuleKey(leg.Currency, leg.Precision)
		if _, ok := rules[k]; !ok {
			return nil, policy.Deny(apierror.ErrPolCurrencyNotAllowed, "currency or precision is not allowed", map[string]any{
				"currency":  leg.Currency,
				"precision": leg.Precision,
			})
		}
		if !policy.AllowedDirectional(p.BalanceIDs, p.SourceBalanceIDs, leg.Source) ||
			!policy.AllowedDirectional(p.BalanceIDs, p.DestinationBalanceIDs, leg.Destination) ||
			!policy.AllowedDirectional(p.LedgerIDs, p.SourceLedgerIDs, leg.SourceLedger) ||
			!policy.AllowedDirectional(p.LedgerIDs, p.DestinationLedgerIDs, leg.DestinationLedger) {
			return nil, policy.Deny(apierror.ErrPolBalanceNotAllowed, "balance or ledger is not allowed", map[string]any{
				"source":             leg.Source,
				"destination":        leg.Destination,
				"source_ledger":      leg.SourceLedger,
				"destination_ledger": leg.DestinationLedger,
			})
		}
		if totals[k] == nil {
			totals[k] = new(big.Int)
		}
		totals[k].Add(totals[k], n)
		legCounts[k]++
	}
	keys := make([]string, 0, len(totals))
	for k := range totals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	hourBucket := now.Truncate(time.Hour)
	decision := "not_required"
	var minTTL *int
	for _, k := range keys {
		r, n := rules[k], totals[k]
		if r.MaxTransaction != "" {
			limit, _ := policy.Integer(r.MaxTransaction)
			if n.Cmp(limit) > 0 {
				return nil, policy.Deny(apierror.ErrPolMaxTxnExceeded, "aggregate exceeds max_transaction", map[string]any{
					"currency":        r.Currency,
					"precision":       r.Precision,
					"requested_minor": n.String(),
					"limit_minor":     limit.String(),
				})
			}
		}
		if r.ApprovalAbove != "" {
			limit, _ := policy.Integer(r.ApprovalAbove)
			if n.Cmp(limit) > 0 {
				decision = "pending"
			}
		}
		if r.ApprovalTTLSeconds != nil {
			if minTTL == nil || *r.ApprovalTTLSeconds < *minTTL {
				v := *r.ApprovalTTLSeconds
				minTTL = &v
			}
		}
	}
	var expiresAt *time.Time
	if decision == "pending" && minTTL != nil {
		t := now.Add(time.Duration(*minTTL) * time.Second)
		expiresAt = &t
	}
	sort.Slice(policies, func(i, j int) bool { return policies[i].APIKeyID < policies[j].APIKeyID })
	for _, ancestor := range policies {
		ancestorRules := map[string]model.SpendingRule{}
		for _, r := range ancestor.Rules {
			ancestorRules[policy.RuleKey(r.Currency, r.Precision)] = r
		}
		for _, k := range keys {
			r, n, count := ancestorRules[k], totals[k], legCounts[k]

			// Daily budget + velocity lock
			_, err = tx.ExecContext(ctx, `INSERT INTO ledgerforge.policy_usage(api_key_id,currency,precision,day) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, ancestor.APIKeyID, r.Currency, r.Precision, day)
			if err != nil {
				return nil, err
			}
			var dailyUsedStr string
			var dailyTxnCount int
			err = tx.QueryRowContext(ctx, `SELECT used::text,txn_count FROM ledgerforge.policy_usage WHERE api_key_id=$1 AND currency=$2 AND precision=$3 AND day=$4 FOR UPDATE`, ancestor.APIKeyID, r.Currency, r.Precision, day).Scan(&dailyUsedStr, &dailyTxnCount)
			if err != nil {
				return nil, err
			}
			dailyUsed, _ := policy.Integer(dailyUsedStr)
			dailyNext := new(big.Int).Add(dailyUsed, n)
			if r.DailyLimit != "" {
				limit, _ := policy.Integer(r.DailyLimit)
				if dailyNext.Cmp(limit) > 0 {
					return nil, policy.Deny(apierror.ErrPolDailyLimitExceeded, "daily spending limit exceeded", map[string]any{
						"currency":        r.Currency,
						"precision":       r.Precision,
						"requested_minor": n.String(),
						"used_minor":      dailyUsed.String(),
						"limit_minor":     limit.String(),
						"remaining_minor": remainingMinor(limit, dailyUsed).String(),
						"charged_key_id":  ancestor.APIKeyID,
					})
				}
			}
			if r.MaxTxnsPerDay != nil && dailyTxnCount+count > *r.MaxTxnsPerDay {
				return nil, policy.Deny(apierror.ErrPolVelocityExceeded, "daily transaction velocity limit exceeded", map[string]any{
					"currency":        r.Currency,
					"precision":       r.Precision,
					"window":          "day",
					"used_count":      dailyTxnCount,
					"requested_count": count,
					"limit_count":     *r.MaxTxnsPerDay,
					"charged_key_id":  ancestor.APIKeyID,
				})
			}

			// Hourly budget + velocity lock
			_, err = tx.ExecContext(ctx, `INSERT INTO ledgerforge.policy_usage_hourly(api_key_id,currency,precision,hour_bucket) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, ancestor.APIKeyID, r.Currency, r.Precision, hourBucket)
			if err != nil {
				return nil, err
			}
			var hourlyUsedStr string
			var hourlyTxnCount int
			err = tx.QueryRowContext(ctx, `SELECT used::text,txn_count FROM ledgerforge.policy_usage_hourly WHERE api_key_id=$1 AND currency=$2 AND precision=$3 AND hour_bucket=$4 FOR UPDATE`, ancestor.APIKeyID, r.Currency, r.Precision, hourBucket).Scan(&hourlyUsedStr, &hourlyTxnCount)
			if err != nil {
				return nil, err
			}
			hourlyUsed, _ := policy.Integer(hourlyUsedStr)
			hourlyNext := new(big.Int).Add(hourlyUsed, n)
			if r.HourlyLimit != "" {
				limit, _ := policy.Integer(r.HourlyLimit)
				if hourlyNext.Cmp(limit) > 0 {
					return nil, policy.Deny(apierror.ErrPolHourlyLimitExceeded, "hourly spending limit exceeded", map[string]any{
						"currency":        r.Currency,
						"precision":       r.Precision,
						"requested_minor": n.String(),
						"used_minor":      hourlyUsed.String(),
						"limit_minor":     limit.String(),
						"remaining_minor": remainingMinor(limit, hourlyUsed).String(),
						"charged_key_id":  ancestor.APIKeyID,
					})
				}
			}
			if r.MaxTxnsPerHour != nil && hourlyTxnCount+count > *r.MaxTxnsPerHour {
				return nil, policy.Deny(apierror.ErrPolVelocityExceeded, "hourly transaction velocity limit exceeded", map[string]any{
					"currency":        r.Currency,
					"precision":       r.Precision,
					"window":          "hour",
					"used_count":      hourlyTxnCount,
					"requested_count": count,
					"limit_count":     *r.MaxTxnsPerHour,
					"charged_key_id":  ancestor.APIKeyID,
				})
			}

			// Lifetime budget lock
			_, err = tx.ExecContext(ctx, `INSERT INTO ledgerforge.policy_usage_lifetime(api_key_id,currency,precision) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, ancestor.APIKeyID, r.Currency, r.Precision)
			if err != nil {
				return nil, err
			}
			var lifetimeUsedStr string
			var lifetimeTxnCount int
			err = tx.QueryRowContext(ctx, `SELECT used::text,txn_count FROM ledgerforge.policy_usage_lifetime WHERE api_key_id=$1 AND currency=$2 AND precision=$3 FOR UPDATE`, ancestor.APIKeyID, r.Currency, r.Precision).Scan(&lifetimeUsedStr, &lifetimeTxnCount)
			if err != nil {
				return nil, err
			}
			lifetimeUsed, _ := policy.Integer(lifetimeUsedStr)
			lifetimeNext := new(big.Int).Add(lifetimeUsed, n)
			if r.LifetimeLimit != "" {
				limit, _ := policy.Integer(r.LifetimeLimit)
				if lifetimeNext.Cmp(limit) > 0 {
					return nil, policy.Deny(apierror.ErrPolLifetimeLimitExceeded, "lifetime spending limit exceeded", map[string]any{
						"currency":        r.Currency,
						"precision":       r.Precision,
						"requested_minor": n.String(),
						"used_minor":      lifetimeUsed.String(),
						"limit_minor":     limit.String(),
						"remaining_minor": remainingMinor(limit, lifetimeUsed).String(),
						"charged_key_id":  ancestor.APIKeyID,
					})
				}
			}

			// Persist updated usage across all windows (counting each leg per currency/precision)
			_, err = tx.ExecContext(ctx, `UPDATE ledgerforge.policy_usage SET used=$5,txn_count=txn_count+$6 WHERE api_key_id=$1 AND currency=$2 AND precision=$3 AND day=$4`, ancestor.APIKeyID, r.Currency, r.Precision, day, dailyNext.String(), count)
			if err != nil {
				return nil, err
			}
			_, err = tx.ExecContext(ctx, `UPDATE ledgerforge.policy_usage_hourly SET used=$5,txn_count=txn_count+$6 WHERE api_key_id=$1 AND currency=$2 AND precision=$3 AND hour_bucket=$4`, ancestor.APIKeyID, r.Currency, r.Precision, hourBucket, hourlyNext.String(), count)
			if err != nil {
				return nil, err
			}
			_, err = tx.ExecContext(ctx, `UPDATE ledgerforge.policy_usage_lifetime SET used=$4,txn_count=txn_count+$5 WHERE api_key_id=$1 AND currency=$2 AND precision=$3`, ancestor.APIKeyID, r.Currency, r.Precision, lifetimeNext.String(), count)
			if err != nil {
				return nil, err
			}
		}
	}
	intent := policy.IntentFromContext(ctx)
	a := &model.PolicyAdmission{
		ID:         model.GenerateUUIDWithSuffix("adm"),
		APIKeyID:   key,
		Identity:   identity,
		Version:    version,
		Day:        day,
		Decision:   decision,
		Rationale:  intent.Rationale,
		TaskID:     intent.TaskID,
		TraceID:    intent.TraceID,
		IntentHash: intent.IntentHash,
		ExpiresAt:  expiresAt,
		Legs:       legs,
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO ledgerforge.policy_admissions(admission_id,api_key_id,identity,version,day,fingerprint,decision,rationale,task_id,trace_id,intent_hash,expires_at,legs) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`,
		a.ID, key, identity, version, day, fingerprint, decision,
		intent.Rationale, intent.TaskID, intent.TraceID, intent.IntentHash, expiresAt, string(stored))
	if err != nil {
		return nil, err
	}
	for _, ancestor := range policies {
		for _, k := range keys {
			r := rules[k]
			_, err = tx.ExecContext(ctx, `INSERT INTO ledgerforge.policy_admission_budgets(admission_id,api_key_id,currency,precision,day,hour_bucket,amount) VALUES($1,$2,$3,$4,$5,$6,$7)`,
				a.ID, ancestor.APIKeyID, r.Currency, r.Precision, day, hourBucket, totals[k].String())
			if err != nil {
				return nil, err
			}
		}
	}
	for _, leg := range legs {
		_, err = tx.ExecContext(ctx, `INSERT INTO ledgerforge.policy_bindings(reference,transaction_id,admission_id,source,destination,currency,precision,amount) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, leg.Reference, leg.TransactionID, a.ID, leg.Source, leg.Destination, leg.Currency, leg.Precision, leg.Amount)
		if err != nil {
			return nil, fmt.Errorf("policy reference is already admitted: %w", err)
		}
	}
	return a, tx.Commit()
}

// SimulatePolicy performs a completely read-only evaluation of key's effective
// spending policy against legs, returning nil when no policy applies and the
// key ancestry is not frozen. Policy denials are returned as projected outcomes
// rather than Go errors.
func (d *Datasource) SimulatePolicy(ctx context.Context, key string, legs []model.PolicyLeg) (*model.PolicyProjection, error) {
	ids, err := keyAncestry(ctx, d.Conn, key)
	if err != nil {
		return nil, err
	}
	if frozen, err := checkAncestryFrozen(ctx, d.Conn, ids); err != nil {
		return nil, err
	} else if frozen != nil {
		return &model.PolicyProjection{
			Evaluated: true,
			Outcome:   "denied",
			Code:      string(apierror.ErrPolFrozen),
			Reason:    "agent spending policy is frozen",
			Details: map[string]any{
				"frozen_by_key_id": frozen.APIKeyID,
				"reason":           frozen.Reason,
			},
		}, nil
	}
	policies, err := ancestorPolicies(ctx, d.Conn, ids)
	if err != nil {
		return nil, err
	}
	p := policy.Intersect(key, policies)
	if p == nil {
		return nil, nil
	}
	denyProj := func(v *policy.ViolationError) *model.PolicyProjection {
		return &model.PolicyProjection{
			Evaluated:     true,
			Outcome:       "denied",
			PolicyVersion: p.Version,
			Code:          string(v.Code),
			Reason:        v.Message,
			Details:       v.Details,
		}
	}
	if p.DenyAll {
		return denyProj(policy.Deny(apierror.ErrPolDenied, "spending policy denies all transactions", nil)), nil
	}
	if len(legs) == 0 {
		return nil, fmt.Errorf("policy simulation requires transaction legs")
	}
	rules := map[string]model.SpendingRule{}
	for _, r := range p.Rules {
		rules[policy.RuleKey(r.Currency, r.Precision)] = r
	}
	totals := map[string]*big.Int{}
	legCounts := map[string]int{}
	for _, leg := range legs {
		n, e := policy.Integer(leg.Amount)
		if e != nil {
			return nil, e
		}
		k := policy.RuleKey(leg.Currency, leg.Precision)
		if _, ok := rules[k]; !ok {
			return denyProj(policy.Deny(apierror.ErrPolCurrencyNotAllowed, "currency or precision is not allowed", map[string]any{
				"currency":  leg.Currency,
				"precision": leg.Precision,
			})), nil
		}
		if !policy.AllowedDirectional(p.BalanceIDs, p.SourceBalanceIDs, leg.Source) ||
			!policy.AllowedDirectional(p.BalanceIDs, p.DestinationBalanceIDs, leg.Destination) ||
			!policy.AllowedDirectional(p.LedgerIDs, p.SourceLedgerIDs, leg.SourceLedger) ||
			!policy.AllowedDirectional(p.LedgerIDs, p.DestinationLedgerIDs, leg.DestinationLedger) {
			return denyProj(policy.Deny(apierror.ErrPolBalanceNotAllowed, "balance or ledger is not allowed", map[string]any{
				"source":             leg.Source,
				"destination":        leg.Destination,
				"source_ledger":      leg.SourceLedger,
				"destination_ledger": leg.DestinationLedger,
			})), nil
		}
		if totals[k] == nil {
			totals[k] = new(big.Int)
		}
		totals[k].Add(totals[k], n)
		legCounts[k]++
	}
	keys := make([]string, 0, len(totals))
	for k := range totals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	outcome := "allowed"
	var minTTL *int
	for _, k := range keys {
		r, n := rules[k], totals[k]
		if r.MaxTransaction != "" {
			limit, _ := policy.Integer(r.MaxTransaction)
			if n.Cmp(limit) > 0 {
				return denyProj(policy.Deny(apierror.ErrPolMaxTxnExceeded, "aggregate exceeds max_transaction", map[string]any{
					"currency":        r.Currency,
					"precision":       r.Precision,
					"requested_minor": n.String(),
					"limit_minor":     limit.String(),
				})), nil
			}
		}
		if r.ApprovalAbove != "" {
			limit, _ := policy.Integer(r.ApprovalAbove)
			if n.Cmp(limit) > 0 {
				outcome = "approval_required"
			}
		}
		if r.ApprovalTTLSeconds != nil {
			if minTTL == nil || *r.ApprovalTTLSeconds < *minTTL {
				v := *r.ApprovalTTLSeconds
				minTTL = &v
			}
		}
	}

	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	hourBucket := now.Truncate(time.Hour)

	type simBudgetEntry struct {
		ancestorID   string
		own          model.SpendingRule
		dailyNext    *big.Int
		hourlyNext   *big.Int
		lifetimeNext *big.Int
		dailyCount   int
		hourlyCount  int
	}
	evaluated := make(map[string][]simBudgetEntry, len(keys))

	// Evaluate in identical (sorted ancestor.APIKeyID, sorted currency/precision key) order
	// as AdmitPolicy so multi-violation scenarios return the exact same code and charged_key_id.
	sort.Slice(policies, func(i, j int) bool { return policies[i].APIKeyID < policies[j].APIKeyID })
	for _, ancestor := range policies {
		ancestorRules := map[string]model.SpendingRule{}
		for _, r := range ancestor.Rules {
			ancestorRules[policy.RuleKey(r.Currency, r.Precision)] = r
		}
		for _, k := range keys {
			own := ancestorRules[k]
			rule, n, count := rules[k], totals[k], legCounts[k]
			dailyUsedStr, dailyTxnCount, err := d.readDailyUsage(ctx, ancestor.APIKeyID, rule.Currency, rule.Precision, day)
			if err != nil {
				return nil, err
			}
			dailyUsed, _ := policy.Integer(dailyUsedStr)
			dailyNext := new(big.Int).Add(dailyUsed, n)
			if own.DailyLimit != "" {
				limit, _ := policy.Integer(own.DailyLimit)
				if dailyNext.Cmp(limit) > 0 {
					return denyProj(policy.Deny(apierror.ErrPolDailyLimitExceeded, "daily spending limit exceeded", map[string]any{
						"currency":        rule.Currency,
						"precision":       rule.Precision,
						"requested_minor": n.String(),
						"used_minor":      dailyUsed.String(),
						"limit_minor":     limit.String(),
						"remaining_minor": remainingMinor(limit, dailyUsed).String(),
						"charged_key_id":  ancestor.APIKeyID,
					})), nil
				}
			}
			if own.MaxTxnsPerDay != nil && dailyTxnCount+count > *own.MaxTxnsPerDay {
				return denyProj(policy.Deny(apierror.ErrPolVelocityExceeded, "daily transaction velocity limit exceeded", map[string]any{
					"currency":        rule.Currency,
					"precision":       rule.Precision,
					"window":          "day",
					"used_count":      dailyTxnCount,
					"requested_count": count,
					"limit_count":     *own.MaxTxnsPerDay,
					"charged_key_id":  ancestor.APIKeyID,
				})), nil
			}

			hourlyUsedStr, hourlyTxnCount, err := d.readHourlyUsage(ctx, ancestor.APIKeyID, rule.Currency, rule.Precision, hourBucket)
			if err != nil {
				return nil, err
			}
			hourlyUsed, _ := policy.Integer(hourlyUsedStr)
			hourlyNext := new(big.Int).Add(hourlyUsed, n)
			if own.HourlyLimit != "" {
				limit, _ := policy.Integer(own.HourlyLimit)
				if hourlyNext.Cmp(limit) > 0 {
					return denyProj(policy.Deny(apierror.ErrPolHourlyLimitExceeded, "hourly spending limit exceeded", map[string]any{
						"currency":        rule.Currency,
						"precision":       rule.Precision,
						"requested_minor": n.String(),
						"used_minor":      hourlyUsed.String(),
						"limit_minor":     limit.String(),
						"remaining_minor": remainingMinor(limit, hourlyUsed).String(),
						"charged_key_id":  ancestor.APIKeyID,
					})), nil
				}
			}
			if own.MaxTxnsPerHour != nil && hourlyTxnCount+count > *own.MaxTxnsPerHour {
				return denyProj(policy.Deny(apierror.ErrPolVelocityExceeded, "hourly transaction velocity limit exceeded", map[string]any{
					"currency":        rule.Currency,
					"precision":       rule.Precision,
					"window":          "hour",
					"used_count":      hourlyTxnCount,
					"requested_count": count,
					"limit_count":     *own.MaxTxnsPerHour,
					"charged_key_id":  ancestor.APIKeyID,
				})), nil
			}

			lifetimeUsedStr, err := d.readLifetimeUsage(ctx, ancestor.APIKeyID, rule.Currency, rule.Precision)
			if err != nil {
				return nil, err
			}
			lifetimeUsed, _ := policy.Integer(lifetimeUsedStr)
			lifetimeNext := new(big.Int).Add(lifetimeUsed, n)
			if own.LifetimeLimit != "" {
				limit, _ := policy.Integer(own.LifetimeLimit)
				if lifetimeNext.Cmp(limit) > 0 {
					return denyProj(policy.Deny(apierror.ErrPolLifetimeLimitExceeded, "lifetime spending limit exceeded", map[string]any{
						"currency":        rule.Currency,
						"precision":       rule.Precision,
						"requested_minor": n.String(),
						"used_minor":      lifetimeUsed.String(),
						"limit_minor":     limit.String(),
						"remaining_minor": remainingMinor(limit, lifetimeUsed).String(),
						"charged_key_id":  ancestor.APIKeyID,
					})), nil
				}
			}

			evaluated[k] = append(evaluated[k], simBudgetEntry{
				ancestorID:   ancestor.APIKeyID,
				own:          own,
				dailyNext:    dailyNext,
				hourlyNext:   hourlyNext,
				lifetimeNext: lifetimeNext,
				dailyCount:   dailyTxnCount + count,
				hourlyCount:  hourlyTxnCount + count,
			})
		}
	}

	remainingAfter := make([]model.PolicyCapacity, 0, len(keys))
	for _, k := range keys {
		rule := rules[k]
		capRow := model.PolicyCapacity{Currency: rule.Currency, Precision: rule.Precision, Day: day, Used: "0"}
		var primaryLimit *big.Int
		for _, entry := range evaluated[k] {
			capRow.Budgets = append(capRow.Budgets, model.PolicyBudgetCapacity{
				APIKeyID:       entry.ancestorID,
				Used:           entry.dailyNext.String(),
				Limit:          entry.own.DailyLimit,
				HourlyUsed:     entry.hourlyNext.String(),
				HourlyLimit:    entry.own.HourlyLimit,
				LifetimeUsed:   entry.lifetimeNext.String(),
				LifetimeLimit:  entry.own.LifetimeLimit,
				HourlyTxnCount: entry.hourlyCount,
				DailyTxnCount:  entry.dailyCount,
				MaxTxnsPerHour: entry.own.MaxTxnsPerHour,
				MaxTxnsPerDay:  entry.own.MaxTxnsPerDay,
			})
			if primaryLimit == nil {
				capRow.Used = entry.dailyNext.String()
			}
			if entry.own.DailyLimit != "" {
				limit, _ := policy.Integer(entry.own.DailyLimit)
				if primaryLimit == nil || limit.Cmp(primaryLimit) < 0 {
					capRow.Used = entry.dailyNext.String()
					primaryLimit = new(big.Int).Set(limit)
				}
			}
			capRow.Remaining = minRemaining(capRow.Remaining, entry.own.DailyLimit, entry.dailyNext)
			capRow.HourlyRemaining = minRemaining(capRow.HourlyRemaining, entry.own.HourlyLimit, entry.hourlyNext)
			capRow.LifetimeRemaining = minRemaining(capRow.LifetimeRemaining, entry.own.LifetimeLimit, entry.lifetimeNext)
		}
		remainingAfter = append(remainingAfter, capRow)
	}

	proj := &model.PolicyProjection{
		Evaluated:      true,
		Outcome:        outcome,
		PolicyVersion:  p.Version,
		RemainingAfter: remainingAfter,
	}
	if outcome == "approval_required" {
		proj.ApprovalTTLSeconds = minTTL
	}
	return proj, nil
}

func (d *Datasource) readDailyUsage(ctx context.Context, apiKeyID, currency string, precision float64, day time.Time) (string, int, error) {
	used := "0"
	var txnCount int
	err := d.Conn.QueryRowContext(ctx, `SELECT used::text,txn_count FROM ledgerforge.policy_usage WHERE api_key_id=$1 AND currency=$2 AND precision=$3 AND day=$4`, apiKeyID, currency, precision, day).Scan(&used, &txnCount)
	if errors.Is(err, sql.ErrNoRows) {
		return "0", 0, nil
	}
	return used, txnCount, err
}

func (d *Datasource) readHourlyUsage(ctx context.Context, apiKeyID, currency string, precision float64, hourBucket time.Time) (string, int, error) {
	used := "0"
	var txnCount int
	err := d.Conn.QueryRowContext(ctx, `SELECT used::text,txn_count FROM ledgerforge.policy_usage_hourly WHERE api_key_id=$1 AND currency=$2 AND precision=$3 AND hour_bucket=$4`, apiKeyID, currency, precision, hourBucket).Scan(&used, &txnCount)
	if errors.Is(err, sql.ErrNoRows) {
		return "0", 0, nil
	}
	return used, txnCount, err
}

func (d *Datasource) readLifetimeUsage(ctx context.Context, apiKeyID, currency string, precision float64) (string, error) {
	used := "0"
	err := d.Conn.QueryRowContext(ctx, `SELECT used::text FROM ledgerforge.policy_usage_lifetime WHERE api_key_id=$1 AND currency=$2 AND precision=$3`, apiKeyID, currency, precision).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return "0", nil
	}
	return used, err
}

// Bindings use immutable database identities, never the generated-by metadata.
const bindingByID = `WITH RECURSIVE ancestors AS (
 SELECT $1::text AS transaction_id,0 AS depth
 UNION ALL SELECT t.parent_transaction,a.depth+1 FROM ledgerforge.transactions t JOIN ancestors a ON t.transaction_id=a.transaction_id WHERE t.parent_transaction<>'' AND t.parent_transaction<>t.transaction_id AND a.depth<16
) SELECT b.reference FROM ledgerforge.policy_bindings b JOIN ancestors a ON a.transaction_id=b.transaction_id ORDER BY a.depth LIMIT 1`

func (d *Datasource) policyReference(ctx context.Context, id string) (string, error) {
	var ref string
	err := d.Conn.QueryRowContext(ctx, bindingByID, id).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return ref, err
}

func (d *Datasource) VerifyPolicyLeg(ctx context.Context, t *model.Transaction) (*model.PolicyAdmission, error) {
	var id, source, destination, currency, amount, released string
	var precision float64
	err := d.Conn.QueryRowContext(ctx, `SELECT admission_id,source,destination,currency,precision,amount::text,released::text FROM ledgerforge.policy_bindings WHERE reference=$1 OR reference||'_q'=$1`, t.Reference).Scan(&id, &source, &destination, &currency, &precision, &amount, &released)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.PreciseAmount == nil || source != t.Source || destination != t.Destination || currency != t.Currency || precision != t.Precision || amount != t.PreciseAmount.String() || released != "0" {
		return nil, policy.NewViolation(policy.ErrIdentityConflict, apierror.ErrPolIdentityConflict, "transaction leg does not match policy binding", map[string]any{
			"reference": t.Reference,
		})
	}
	a, err := scanAdmission(d.Conn.QueryRowContext(ctx, `SELECT `+admissionColumns+` FROM ledgerforge.policy_admissions WHERE admission_id=$1`, id))
	if err != nil {
		return nil, err
	}
	if a.Decision == "rejected" {
		return nil, policy.Deny(apierror.ErrPolDenied, "policy admission was rejected", map[string]any{"admission_id": a.ID})
	}
	return a, nil
}

func (d *Datasource) CheckPolicyCommit(ctx context.Context, id string) error {
	ref, err := d.policyReference(ctx, id)
	if err != nil || ref == "" {
		return err
	}
	var decision string
	err = d.Conn.QueryRowContext(ctx, `SELECT a.decision FROM ledgerforge.policy_admissions a JOIN ledgerforge.policy_bindings b USING(admission_id) WHERE b.reference=$1`, ref).Scan(&decision)
	if err != nil {
		return err
	}
	if decision != "approved" && decision != "not_required" {
		return policy.NewViolation(policy.ErrApprovalRequired, apierror.ErrPolApprovalRequired, "transaction requires an independent approval decision", nil)
	}
	return nil
}

func (d *Datasource) ListPolicyApprovals(ctx context.Context, key string) ([]model.PolicyAdmission, error) {
	rows, err := d.Conn.QueryContext(ctx, `SELECT `+admissionColumns+` FROM ledgerforge.policy_admissions WHERE decision='pending' AND ($1='' OR api_key_id=$1) ORDER BY day,admission_id LIMIT 100`, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []model.PolicyAdmission{}
	for rows.Next() {
		a, e := scanAdmission(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (d *Datasource) DecidePolicyApproval(ctx context.Context, id string, p policy.Principal, approve bool) (*model.PolicyAdmission, error) {
	if !p.CanApprove() {
		return nil, policy.Deny(apierror.ErrPolDenied, "caller lacks approvals:write scope", nil)
	}
	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	a, err := scanAdmission(tx.QueryRowContext(ctx, `SELECT `+admissionColumns+` FROM ledgerforge.policy_admissions WHERE admission_id=$1 FOR UPDATE`, id))
	if err != nil {
		return nil, err
	}
	if err = independentApprover(ctx, tx, a.APIKeyID, p); err != nil {
		return nil, err
	}
	decision := "rejected"
	if approve {
		decision = "approved"
	}
	if a.Decision == decision {
		return a, tx.Commit()
	}
	if a.Decision != "pending" {
		return nil, fmt.Errorf("approval decision is final")
	}
	if approve && a.ExpiresAt != nil && !time.Now().UTC().Before(*a.ExpiresAt) {
		return nil, policy.Deny(apierror.ErrPolDenied, "policy approval request has expired", map[string]any{
			"admission_id": a.ID,
			"expires_at":   a.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	actor := p.APIKeyID
	if p.Master {
		actor = "master"
	}
	reason := policy.DecisionReasonFromContext(ctx)
	_, err = tx.ExecContext(ctx, `UPDATE ledgerforge.policy_admissions SET decision=$2,decided_by=$3,decision_reason=$4,decided_at=now() WHERE admission_id=$1`, id, decision, actor, reason)
	if err != nil {
		return nil, err
	}
	a.Decision = decision
	a.DecidedBy = actor
	a.DecisionReason = reason
	return a, tx.Commit()
}

func (d *Datasource) PolicyHoldIDs(ctx context.Context, id string) ([]string, error) {
	rows, err := d.Conn.QueryContext(ctx, `SELECT t.transaction_id FROM ledgerforge.transactions t JOIN ledgerforge.policy_bindings b ON t.reference=b.reference OR t.reference=b.reference||'_q' WHERE b.admission_id=$1 AND t.status='INFLIGHT' ORDER BY t.transaction_id`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (d *Datasource) ReleasePolicyLeg(ctx context.Context, id string) error {
	ref, err := d.policyReference(ctx, id)
	if err != nil || ref == "" {
		return err
	}
	tx, err := d.Conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var currency, released, admission string
	var precision float64
	err = tx.QueryRowContext(ctx, `SELECT b.admission_id,b.currency,b.precision,b.released::text FROM ledgerforge.policy_bindings b JOIN ledgerforge.policy_admissions a USING(admission_id) WHERE b.reference=$1 FOR UPDATE OF b`, ref).Scan(&admission, &currency, &precision, &released)
	if err != nil {
		return err
	}
	// The database trigger and fallback use the same lifecycle-aware amount.
	// Failed commit attempts retain the original hold's daily reservation.
	var releasable string
	err = tx.QueryRowContext(ctx, `SELECT ledgerforge.policy_releasable_capacity($1)::text`, ref).Scan(&releasable)
	if err != nil {
		return err
	}
	unused, err := policy.Integer(releasable)
	if err != nil {
		return fmt.Errorf("invalid persisted policy release: %w", err)
	}
	prior, _ := policy.Integer(released)
	delta := new(big.Int).Sub(unused, prior)
	if delta.Sign() <= 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, `SELECT ledgerforge.release_policy_budgets($1,$2,$3,$4::numeric)`, admission, currency, precision, delta.String())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE ledgerforge.policy_bindings SET released=$2 WHERE reference=$1`, ref, unused.String())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE ledgerforge.policy_admissions a SET decision='rejected',decided_by='system:void-or-failure',decided_at=now() WHERE admission_id=$1 AND decision='pending' AND NOT EXISTS(SELECT 1 FROM ledgerforge.policy_bindings b WHERE b.admission_id=a.admission_id AND b.released<b.amount)`, admission)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (d *Datasource) PolicyCapacity(ctx context.Context, key string) ([]model.PolicyCapacity, error) {
	ids, err := keyAncestry(ctx, d.Conn, key)
	if err != nil {
		return nil, err
	}
	policies, err := ancestorPolicies(ctx, d.Conn, ids)
	if err != nil {
		return nil, err
	}
	p := policy.Intersect(key, policies)
	if p == nil {
		return nil, nil
	}
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	hourBucket := now.Truncate(time.Hour)
	out := []model.PolicyCapacity{}
	for _, rule := range p.Rules {
		c := model.PolicyCapacity{Currency: rule.Currency, Precision: rule.Precision, Day: day, Used: "0"}
		var primaryLimit *big.Int
		for _, ancestor := range policies {
			var own model.SpendingRule
			for _, r := range ancestor.Rules {
				if policy.RuleKey(r.Currency, r.Precision) == policy.RuleKey(rule.Currency, rule.Precision) {
					own = r
					break
				}
			}
			dailyUsedStr, dailyTxnCount, err := d.readDailyUsage(ctx, ancestor.APIKeyID, rule.Currency, rule.Precision, day)
			if err != nil {
				return nil, err
			}
			hourlyUsedStr, hourlyTxnCount, err := d.readHourlyUsage(ctx, ancestor.APIKeyID, rule.Currency, rule.Precision, hourBucket)
			if err != nil {
				return nil, err
			}
			lifetimeUsedStr, err := d.readLifetimeUsage(ctx, ancestor.APIKeyID, rule.Currency, rule.Precision)
			if err != nil {
				return nil, err
			}
			c.Budgets = append(c.Budgets, model.PolicyBudgetCapacity{
				APIKeyID:       ancestor.APIKeyID,
				Used:           dailyUsedStr,
				Limit:          own.DailyLimit,
				HourlyUsed:     hourlyUsedStr,
				HourlyLimit:    own.HourlyLimit,
				LifetimeUsed:   lifetimeUsedStr,
				LifetimeLimit:  own.LifetimeLimit,
				HourlyTxnCount: hourlyTxnCount,
				DailyTxnCount:  dailyTxnCount,
				MaxTxnsPerHour: own.MaxTxnsPerHour,
				MaxTxnsPerDay:  own.MaxTxnsPerDay,
			})
			if primaryLimit == nil {
				c.Used = dailyUsedStr
			}
			if own.DailyLimit != "" {
				limit, _ := policy.Integer(own.DailyLimit)
				if primaryLimit == nil || limit.Cmp(primaryLimit) < 0 {
					c.Used = dailyUsedStr
					primaryLimit = new(big.Int).Set(limit)
				}
			}
			dailyUsed, _ := policy.Integer(dailyUsedStr)
			hourlyUsed, _ := policy.Integer(hourlyUsedStr)
			lifetimeUsed, _ := policy.Integer(lifetimeUsedStr)
			c.Remaining = minRemaining(c.Remaining, own.DailyLimit, dailyUsed)
			c.HourlyRemaining = minRemaining(c.HourlyRemaining, own.HourlyLimit, hourlyUsed)
			c.LifetimeRemaining = minRemaining(c.LifetimeRemaining, own.LifetimeLimit, lifetimeUsed)
		}
		out = append(out, c)
	}
	return out, nil
}
