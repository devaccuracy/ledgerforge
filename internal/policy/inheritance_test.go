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
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/model"
	"github.com/stretchr/testify/require"
)

func TestPolicyIntersectionAndNarrowing(t *testing.T) {
	parent := model.KeyPolicy{
		APIKeyID: "parent",
		Rules: []model.SpendingRule{{
			Currency:           "USD",
			Precision:          100,
			MaxTransaction:     "50",
			DailyLimit:         "100",
			HourlyLimit:        "60",
			LifetimeLimit:      "1000",
			MaxTxnsPerHour:     intPtr(5),
			MaxTxnsPerDay:      intPtr(20),
			ApprovalAbove:      "40",
			ApprovalTTLSeconds: intPtr(600),
		}},
		BalanceIDs:            []string{"a", "b"},
		LedgerIDs:             []string{"ledger", "ledger2"},
		SourceBalanceIDs:      []string{"a", "b"},
		DestinationBalanceIDs: []string{"b"},
		SourceLedgerIDs:       []string{"ledger", "ledger2"},
		DestinationLedgerIDs:  []string{"ledger"},
	}
	child := model.KeyPolicy{
		APIKeyID: "child",
		Rules: []model.SpendingRule{{
			Currency:           "USD",
			Precision:          100,
			MaxTransaction:     "20",
			DailyLimit:         "80",
			HourlyLimit:        "30",
			LifetimeLimit:      "500",
			MaxTxnsPerHour:     intPtr(3),
			MaxTxnsPerDay:      intPtr(10),
			ApprovalAbove:      "10",
			ApprovalTTLSeconds: intPtr(120),
		}},
		BalanceIDs:            []string{"a", "b"},
		LedgerIDs:             []string{"ledger"},
		SourceBalanceIDs:      []string{"a"},
		DestinationBalanceIDs: []string{"b"},
		SourceLedgerIDs:       []string{"ledger"},
		DestinationLedgerIDs:  []string{"ledger"},
	}
	require.NoError(t, ValidateNarrowing(child, &parent))
	effective := Intersect("child", []model.KeyPolicy{child, parent})
	require.Equal(t, child.Rules, effective.Rules)
	require.Equal(t, []string{"parent"}, effective.InheritedFrom)
	require.Equal(t, []string{"a"}, effective.SourceBalanceIDs)
	require.Equal(t, []string{"b"}, effective.DestinationBalanceIDs)
	require.Equal(t, []string{"ledger"}, effective.SourceLedgerIDs)
	require.Equal(t, []string{"ledger"}, effective.DestinationLedgerIDs)
	require.False(t, effective.DenyAll)

	for _, change := range []func(*model.KeyPolicy){
		func(p *model.KeyPolicy) { p.Rules[0].MaxTransaction = "51" },
		func(p *model.KeyPolicy) { p.Rules[0].DailyLimit = "101" },
		func(p *model.KeyPolicy) { p.Rules[0].HourlyLimit = "61" },
		func(p *model.KeyPolicy) { p.Rules[0].HourlyLimit = "" },
		func(p *model.KeyPolicy) { p.Rules[0].LifetimeLimit = "1001" },
		func(p *model.KeyPolicy) { p.Rules[0].LifetimeLimit = "" },
		func(p *model.KeyPolicy) { p.Rules[0].MaxTxnsPerHour = intPtr(6) },
		func(p *model.KeyPolicy) { p.Rules[0].MaxTxnsPerHour = nil },
		func(p *model.KeyPolicy) { p.Rules[0].MaxTxnsPerDay = intPtr(21) },
		func(p *model.KeyPolicy) { p.Rules[0].MaxTxnsPerDay = nil },
		func(p *model.KeyPolicy) { p.Rules[0].ApprovalAbove = "41" },
		func(p *model.KeyPolicy) { p.Rules[0].ApprovalTTLSeconds = intPtr(601) },
		func(p *model.KeyPolicy) { p.Rules[0].ApprovalTTLSeconds = nil },
		func(p *model.KeyPolicy) { p.Rules[0].MaxTransaction = "" },
		func(p *model.KeyPolicy) { p.Rules[0].Currency = "EUR" },
		func(p *model.KeyPolicy) { p.Rules[0].Precision = 1000 },
		func(p *model.KeyPolicy) { p.BalanceIDs = nil; p.SourceBalanceIDs = nil },
		func(p *model.KeyPolicy) { p.LedgerIDs = []string{"other"} },
		func(p *model.KeyPolicy) { p.SourceBalanceIDs = nil },
		func(p *model.KeyPolicy) { p.SourceBalanceIDs = []string{"other"} },
		func(p *model.KeyPolicy) { p.DestinationBalanceIDs = []string{"a"} },
		func(p *model.KeyPolicy) { p.SourceLedgerIDs = nil },
		func(p *model.KeyPolicy) { p.DestinationLedgerIDs = []string{"ledger2"} },
	} {
		p := child
		p.Rules = append([]model.SpendingRule(nil), child.Rules...)
		change(&p)
		err := ValidateNarrowing(p, &parent)
		require.ErrorIs(t, err, ErrDenied)
		v, ok := ExtractViolation(err)
		require.True(t, ok)
		require.Equal(t, apierror.ErrPolDenied, v.Code)
	}

	// Child directional allowlist cannot exceed ancestor legacy allowlist.
	legacyParent := model.KeyPolicy{
		APIKeyID:   "legacy_parent",
		Rules:      []model.SpendingRule{{Currency: "USD", Precision: 100}},
		BalanceIDs: []string{"a", "b"},
		LedgerIDs:  []string{"l1"},
	}
	badDirChild := model.KeyPolicy{
		APIKeyID:         "dir_child",
		Rules:            []model.SpendingRule{{Currency: "USD", Precision: 100}},
		BalanceIDs:       []string{"a"},
		LedgerIDs:        []string{"l1"},
		SourceBalanceIDs: []string{"c"},
	}
	require.ErrorIs(t, ValidateNarrowing(badDirChild, &legacyParent), ErrDenied)

	badDirLedgerChild := model.KeyPolicy{
		APIKeyID:             "dir_ledger_child",
		Rules:                []model.SpendingRule{{Currency: "USD", Precision: 100}},
		BalanceIDs:           []string{"a"},
		LedgerIDs:            []string{"l1"},
		DestinationLedgerIDs: []string{"l2"},
	}
	require.ErrorIs(t, ValidateNarrowing(badDirLedgerChild, &legacyParent), ErrDenied)

	// Disjoint intersections set DenyAll = true.
	disjoint := child
	disjoint.BalanceIDs = []string{"other"}
	require.True(t, Intersect("child", []model.KeyPolicy{parent, disjoint}).DenyAll)

	disjointDir := child
	disjointDir.SourceBalanceIDs = []string{"outside"}
	require.True(t, Intersect("child", []model.KeyPolicy{parent, disjointDir}).DenyAll)

	disjoint = child
	disjoint.Rules = []model.SpendingRule{{Currency: "EUR", Precision: 100}}
	require.True(t, Intersect("child", []model.KeyPolicy{parent, disjoint}).DenyAll)

	// Tightening an ancestor later takes effect without rewriting child policies.
	parent.Rules[0].MaxTransaction = "5"
	parent.Rules[0].HourlyLimit = "15"
	parent.Rules[0].LifetimeLimit = "250"
	parent.Rules[0].MaxTxnsPerHour = intPtr(1)
	parent.Rules[0].MaxTxnsPerDay = intPtr(4)
	parent.Rules[0].ApprovalTTLSeconds = intPtr(60)
	tight := Intersect("child", []model.KeyPolicy{child, parent})
	require.Equal(t, "5", tight.Rules[0].MaxTransaction)
	require.Equal(t, "15", tight.Rules[0].HourlyLimit)
	require.Equal(t, "250", tight.Rules[0].LifetimeLimit)
	require.Equal(t, 1, *tight.Rules[0].MaxTxnsPerHour)
	require.Equal(t, 4, *tight.Rules[0].MaxTxnsPerDay)
	require.Equal(t, 60, *tight.Rules[0].ApprovalTTLSeconds)
}

func TestPolicyFreezeInheritance(t *testing.T) {
	tParent := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	tChild := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)

	parent := model.KeyPolicy{
		APIKeyID:     "parent",
		Frozen:       true,
		FrozenBy:     "master",
		FrozenReason: "incident response",
		FrozenAt:     &tParent,
		Rules:        []model.SpendingRule{{Currency: "USD", Precision: 100, DailyLimit: "100"}},
	}
	child := model.KeyPolicy{
		APIKeyID: "child",
		Rules:    []model.SpendingRule{{Currency: "USD", Precision: 100, DailyLimit: "50"}},
	}

	// Ancestor frozen propagates to unfrozen child.
	eff := Intersect("child", []model.KeyPolicy{child, parent})
	require.True(t, eff.Frozen)
	require.Equal(t, "master", eff.FrozenBy)
	require.Equal(t, "incident response", eff.FrozenReason)
	require.NotNil(t, eff.FrozenAt)
	require.Equal(t, tParent, *eff.FrozenAt)

	// When child is also frozen, closest frozen key's metadata is preserved.
	childFrozen := child
	childFrozen.Frozen = true
	childFrozen.FrozenBy = "ops-key"
	childFrozen.FrozenReason = "child anomaly"
	childFrozen.FrozenAt = &tChild
	effBoth := Intersect("child", []model.KeyPolicy{childFrozen, parent})
	require.True(t, effBoth.Frozen)
	require.Equal(t, "ops-key", effBoth.FrozenBy)
	require.Equal(t, "child anomaly", effBoth.FrozenReason)
	require.NotNil(t, effBoth.FrozenAt)
	require.Equal(t, tChild, *effBoth.FrozenAt)
}

func TestDirectionalNarrowingOfLegacyAllowlistsAndDisjointDenyAll(t *testing.T) {
	legacyParent := model.KeyPolicy{
		APIKeyID:   "parent",
		Rules:      []model.SpendingRule{{Currency: "USD", Precision: 100}},
		BalanceIDs: []string{"a", "b", "c"},
		LedgerIDs:  []string{"l1", "l2"},
	}

	// Child narrows parent's legacy BalanceIDs and LedgerIDs purely via both directional lists.
	validDirChild := model.KeyPolicy{
		APIKeyID:              "child",
		Rules:                 []model.SpendingRule{{Currency: "USD", Precision: 100}},
		SourceBalanceIDs:      []string{"a"},
		DestinationBalanceIDs: []string{"b"},
		SourceLedgerIDs:       []string{"l1"},
		DestinationLedgerIDs:  []string{"l2"},
	}
	require.NoError(t, ValidateNarrowing(validDirChild, &legacyParent))
	eff := Intersect("child", []model.KeyPolicy{validDirChild, legacyParent})
	require.False(t, eff.DenyAll)

	// Missing one directional side when legacy list is empty must be rejected.
	onlySourceBal := validDirChild
	onlySourceBal.DestinationBalanceIDs = nil
	require.ErrorIs(t, ValidateNarrowing(onlySourceBal, &legacyParent), ErrDenied)

	onlyDestLedger := validDirChild
	onlyDestLedger.SourceLedgerIDs = nil
	require.ErrorIs(t, ValidateNarrowing(onlyDestLedger, &legacyParent), ErrDenied)

	// Disjoint legacy + directional lists in Intersect set DenyAll = true.
	for _, tc := range []struct {
		name  string
		child model.KeyPolicy
	}{
		{
			name: "disjoint balance vs source_balance",
			child: model.KeyPolicy{
				APIKeyID:         "c1",
				Rules:            []model.SpendingRule{{Currency: "USD", Precision: 100}},
				SourceBalanceIDs: []string{"z"},
			},
		},
		{
			name: "disjoint balance vs destination_balance",
			child: model.KeyPolicy{
				APIKeyID:              "c2",
				Rules:                 []model.SpendingRule{{Currency: "USD", Precision: 100}},
				DestinationBalanceIDs: []string{"z"},
			},
		},
		{
			name: "disjoint ledger vs source_ledger",
			child: model.KeyPolicy{
				APIKeyID:        "c3",
				Rules:           []model.SpendingRule{{Currency: "USD", Precision: 100}},
				SourceLedgerIDs: []string{"l9"},
			},
		},
		{
			name: "disjoint ledger vs destination_ledger",
			child: model.KeyPolicy{
				APIKeyID:             "c4",
				Rules:                []model.SpendingRule{{Currency: "USD", Precision: 100}},
				DestinationLedgerIDs: []string{"l9"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := Intersect(tc.child.APIKeyID, []model.KeyPolicy{tc.child, legacyParent})
			require.True(t, res.DenyAll)
		})
	}
}
