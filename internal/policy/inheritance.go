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

package policy

import (
	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/model"
)

func minimum(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	x, _ := Integer(a)
	y, _ := Integer(b)
	if x.Cmp(y) <= 0 {
		return a
	}
	return b
}

func minimumIntPtr(a, b *int) *int {
	if a == nil && b == nil {
		return nil
	}
	var v int
	switch {
	case a == nil:
		v = *b
	case b == nil:
		v = *a
	case *a <= *b:
		v = *a
	default:
		v = *b
	}
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneRule(r model.SpendingRule) model.SpendingRule {
	r.MaxTxnsPerHour = cloneIntPtr(r.MaxTxnsPerHour)
	r.MaxTxnsPerDay = cloneIntPtr(r.MaxTxnsPerDay)
	r.ApprovalTTLSeconds = cloneIntPtr(r.ApprovalTTLSeconds)
	return r
}

func intersectIDs(a, b []string) ([]string, bool) {
	if len(a) == 0 {
		return append([]string(nil), b...), false
	}
	if len(b) == 0 {
		return append([]string(nil), a...), false
	}
	out := []string{}
	for _, id := range a {
		if Allowed(b, id) {
			out = append(out, id)
		}
	}
	return out, len(out) == 0
}

// Intersect keeps only currencies and destinations permitted by every ancestor.
// Empty configured allowlists mean unrestricted; an empty intersection denies all.
func Intersect(key string, policies []model.KeyPolicy) *model.KeyPolicy {
	if len(policies) == 0 {
		return nil
	}
	result := policies[0]
	result.APIKeyID = key
	if result.FrozenAt != nil {
		t := *result.FrozenAt
		result.FrozenAt = &t
	}
	result.Rules = make([]model.SpendingRule, len(policies[0].Rules))
	for i, r := range policies[0].Rules {
		result.Rules[i] = cloneRule(r)
	}
	result.LedgerIDs = append([]string(nil), result.LedgerIDs...)
	result.BalanceIDs = append([]string(nil), result.BalanceIDs...)
	result.SourceLedgerIDs = append([]string(nil), result.SourceLedgerIDs...)
	result.DestinationLedgerIDs = append([]string(nil), result.DestinationLedgerIDs...)
	result.SourceBalanceIDs = append([]string(nil), result.SourceBalanceIDs...)
	result.DestinationBalanceIDs = append([]string(nil), result.DestinationBalanceIDs...)
	result.Version = 0
	result.InheritedFrom = nil
	for i, p := range policies {
		result.Version += p.Version
		if p.APIKeyID != key {
			result.InheritedFrom = append(result.InheritedFrom, p.APIKeyID)
		}
		result.DenyAll = result.DenyAll || p.DenyAll
		if p.Frozen && !result.Frozen {
			result.Frozen = true
			result.FrozenBy = p.FrozenBy
			result.FrozenReason = p.FrozenReason
			if p.FrozenAt != nil {
				t := *p.FrozenAt
				result.FrozenAt = &t
			}
		}
		if i == 0 {
			continue
		}
		rules := []model.SpendingRule{}
		for _, a := range result.Rules {
			for _, b := range p.Rules {
				if RuleKey(a.Currency, a.Precision) != RuleKey(b.Currency, b.Precision) {
					continue
				}
				a.MaxTransaction = minimum(a.MaxTransaction, b.MaxTransaction)
				a.DailyLimit = minimum(a.DailyLimit, b.DailyLimit)
				a.HourlyLimit = minimum(a.HourlyLimit, b.HourlyLimit)
				a.LifetimeLimit = minimum(a.LifetimeLimit, b.LifetimeLimit)
				a.MaxTxnsPerHour = minimumIntPtr(a.MaxTxnsPerHour, b.MaxTxnsPerHour)
				a.MaxTxnsPerDay = minimumIntPtr(a.MaxTxnsPerDay, b.MaxTxnsPerDay)
				a.ApprovalAbove = minimum(a.ApprovalAbove, b.ApprovalAbove)
				a.ApprovalTTLSeconds = minimumIntPtr(a.ApprovalTTLSeconds, b.ApprovalTTLSeconds)
				rules = append(rules, a)
			}
		}
		result.Rules = rules
		var empty bool
		result.LedgerIDs, empty = intersectIDs(result.LedgerIDs, p.LedgerIDs)
		result.DenyAll = result.DenyAll || empty
		result.BalanceIDs, empty = intersectIDs(result.BalanceIDs, p.BalanceIDs)
		result.DenyAll = result.DenyAll || empty
		result.SourceLedgerIDs, empty = intersectIDs(result.SourceLedgerIDs, p.SourceLedgerIDs)
		result.DenyAll = result.DenyAll || empty
		result.DestinationLedgerIDs, empty = intersectIDs(result.DestinationLedgerIDs, p.DestinationLedgerIDs)
		result.DenyAll = result.DenyAll || empty
		result.SourceBalanceIDs, empty = intersectIDs(result.SourceBalanceIDs, p.SourceBalanceIDs)
		result.DenyAll = result.DenyAll || empty
		result.DestinationBalanceIDs, empty = intersectIDs(result.DestinationBalanceIDs, p.DestinationBalanceIDs)
		result.DenyAll = result.DenyAll || empty
	}
	if len(result.Rules) == 0 {
		result.DenyAll = true
	}
	for _, pair := range [][2][]string{
		{result.BalanceIDs, result.SourceBalanceIDs},
		{result.BalanceIDs, result.DestinationBalanceIDs},
		{result.LedgerIDs, result.SourceLedgerIDs},
		{result.LedgerIDs, result.DestinationLedgerIDs},
	} {
		if _, empty := intersectIDs(pair[0], pair[1]); empty {
			result.DenyAll = true
		}
	}
	return &result
}

func isSubset(sub, sup []string) bool {
	for _, id := range sub {
		if !Allowed(sup, id) {
			return false
		}
	}
	return true
}

// ValidateNarrowing rejects a local child policy that claims any permission
// broader than its ancestors. An absent child policy inherits them unchanged.
func ValidateNarrowing(child model.KeyPolicy, parent *model.KeyPolicy) error {
	if parent == nil || child.DenyAll {
		return nil
	}
	if parent.DenyAll {
		return Deny(apierror.ErrPolDenied, "ancestor denies all spending", nil)
	}
	for _, ids := range [][2][]string{
		{child.SourceLedgerIDs, parent.SourceLedgerIDs},
		{child.DestinationLedgerIDs, parent.DestinationLedgerIDs},
		{child.SourceBalanceIDs, parent.SourceBalanceIDs},
		{child.DestinationBalanceIDs, parent.DestinationBalanceIDs},
	} {
		if len(ids[1]) == 0 {
			continue
		}
		if len(ids[0]) == 0 {
			return Deny(apierror.ErrPolDenied, "child allowlist must narrow its ancestors", nil)
		}
		if !isSubset(ids[0], ids[1]) {
			return Deny(apierror.ErrPolDenied, "child allowlist exceeds its ancestors", nil)
		}
	}
	if len(parent.BalanceIDs) > 0 {
		if len(child.BalanceIDs) > 0 && !isSubset(child.BalanceIDs, parent.BalanceIDs) {
			return Deny(apierror.ErrPolDenied, "child allowlist exceeds its ancestors", nil)
		}
		if len(child.SourceBalanceIDs) > 0 && !isSubset(child.SourceBalanceIDs, parent.BalanceIDs) {
			return Deny(apierror.ErrPolDenied, "child directional balance allowlist exceeds ancestor balance allowlist", nil)
		}
		if len(child.DestinationBalanceIDs) > 0 && !isSubset(child.DestinationBalanceIDs, parent.BalanceIDs) {
			return Deny(apierror.ErrPolDenied, "child directional balance allowlist exceeds ancestor balance allowlist", nil)
		}
		narrowedByLegacy := len(child.BalanceIDs) > 0
		narrowedByDirectional := len(child.SourceBalanceIDs) > 0 && len(child.DestinationBalanceIDs) > 0
		if !narrowedByLegacy && !narrowedByDirectional {
			return Deny(apierror.ErrPolDenied, "child allowlist must narrow its ancestors", nil)
		}
	}
	if len(parent.LedgerIDs) > 0 {
		if len(child.LedgerIDs) > 0 && !isSubset(child.LedgerIDs, parent.LedgerIDs) {
			return Deny(apierror.ErrPolDenied, "child allowlist exceeds its ancestors", nil)
		}
		if len(child.SourceLedgerIDs) > 0 && !isSubset(child.SourceLedgerIDs, parent.LedgerIDs) {
			return Deny(apierror.ErrPolDenied, "child directional ledger allowlist exceeds ancestor ledger allowlist", nil)
		}
		if len(child.DestinationLedgerIDs) > 0 && !isSubset(child.DestinationLedgerIDs, parent.LedgerIDs) {
			return Deny(apierror.ErrPolDenied, "child directional ledger allowlist exceeds ancestor ledger allowlist", nil)
		}
		narrowedByLegacy := len(child.LedgerIDs) > 0
		narrowedByDirectional := len(child.SourceLedgerIDs) > 0 && len(child.DestinationLedgerIDs) > 0
		if !narrowedByLegacy && !narrowedByDirectional {
			return Deny(apierror.ErrPolDenied, "child allowlist must narrow its ancestors", nil)
		}
	}
	for _, c := range child.Rules {
		var ancestor *model.SpendingRule
		for _, p := range parent.Rules {
			if RuleKey(c.Currency, c.Precision) == RuleKey(p.Currency, p.Precision) {
				copy := p
				ancestor = &copy
				break
			}
		}
		if ancestor == nil {
			return Deny(apierror.ErrPolDenied, "child currency exceeds its ancestors", nil)
		}
		for _, limits := range [][2]string{
			{c.MaxTransaction, ancestor.MaxTransaction},
			{c.DailyLimit, ancestor.DailyLimit},
			{c.HourlyLimit, ancestor.HourlyLimit},
			{c.LifetimeLimit, ancestor.LifetimeLimit},
			{c.ApprovalAbove, ancestor.ApprovalAbove},
		} {
			if limits[1] == "" {
				continue
			}
			if limits[0] == "" || minimum(limits[0], limits[1]) != limits[0] {
				return Deny(apierror.ErrPolDenied, "child limit exceeds its ancestors", nil)
			}
		}
		for _, caps := range [][2]*int{
			{c.MaxTxnsPerHour, ancestor.MaxTxnsPerHour},
			{c.MaxTxnsPerDay, ancestor.MaxTxnsPerDay},
			{c.ApprovalTTLSeconds, ancestor.ApprovalTTLSeconds},
		} {
			if caps[1] == nil {
				continue
			}
			if caps[0] == nil || *caps[0] > *caps[1] {
				return Deny(apierror.ErrPolDenied, "child limit exceeds its ancestors", nil)
			}
		}
	}
	return nil
}
