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

package benchmarks

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/internal/integrity"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
)

func BenchmarkParseAmount(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		v, err := model.ParseAmount("123456.78", 100)
		if err != nil || v.Cmp(big.NewInt(12345678)) != 0 {
			b.Fatalf("unexpected parse result: %v, %v", v, err)
		}
	}
}

func BenchmarkCalculateDistributionsPrecise5Way(b *testing.B) {
	ctx := context.Background()
	total := big.NewInt(1000000) // 10,000.00 at precision 100
	dists := []model.Distribution{
		{Identifier: "seller_a", Distribution: "65%"},
		{Identifier: "seller_b", Distribution: "20%"},
		{Identifier: "platform_fee", Distribution: "10%"},
		{Identifier: "tax_reserve", Distribution: "3%"},
		{Identifier: "affiliate", Distribution: "left"},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := model.CalculateDistributionsPrecise(ctx, total, dists, 100)
		if err != nil || len(out) != 5 {
			b.Fatalf("unexpected distribution result: %v, %v", out, err)
		}
	}
}

func BenchmarkCanonicalChainV4Seal(b *testing.B) {
	controls, err := json.Marshal(model.ExecutionControls{
		EconomicVersion: 1,
		AllowOverdraft:  false,
		Inflight:        true,
		Provenance: &model.TransactionProvenance{
			InitiatorKeyID:    "key_agent_01",
			DelegationRootID:  "key_service_root",
			PolicyAdmissionID: "adm_019b2e8a",
			PolicyVersion:     4,
			ApproverKeyID:     "key_human_approver_01",
			IntentHash:        "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			TaskID:            "task_invoice_4821",
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	row := model.ChainRow{
		ID:                "100042",
		TransactionID:     "txn_019b2e8a_001",
		Source:            "bln_treasury_usd",
		Destination:       "bln_vendor_usd",
		Amount:            "42.50",
		PreciseAmount:     "4250",
		Precision:         "100",
		Rate:              "1",
		Currency:          "USD",
		Status:            "APPLIED",
		Reference:         "ref_agent_000100042",
		ExecutionControls: string(controls),
		CreatedAt:         now,
	}
	prev := model.ChainGenesisHash
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h, err := model.ComputeChainHashVersion(model.CurrentChainVersion, prev, row)
		if err != nil || len(h) != 64 {
			b.Fatalf("unexpected chain v4 hash: %q, %v", h, err)
		}
		prev = h
	}
}

func BenchmarkPolicyIntersect4LevelDelegation(b *testing.B) {
	maxHourRoot, maxDayRoot := 1000, 10000
	maxHourMid, maxDayMid := 200, 2000
	maxHourAgent, maxDayAgent := 30, 300
	maxHourSub, maxDaySub := 10, 50
	ttlRoot, ttlSub := 86400, 3600

	chain := []model.KeyPolicy{
		{
			APIKeyID: "key_root",
			Version:  1,
			Rules: []model.SpendingRule{
				{
					Currency: "USD", Precision: 100,
					MaxTransaction: "1000000", DailyLimit: "5000000", HourlyLimit: "1000000", LifetimeLimit: "100000000",
					MaxTxnsPerHour: &maxHourRoot, MaxTxnsPerDay: &maxDayRoot,
					ApprovalAbove: "250000", ApprovalTTLSeconds: &ttlRoot,
				},
			},
			SourceBalanceIDs:      []string{"bln_treasury", "bln_ops", "bln_sandbox"},
			DestinationBalanceIDs: []string{"bln_vendor_a", "bln_vendor_b", "bln_vendor_c", "bln_vendor_d"},
		},
		{
			APIKeyID: "key_team",
			Version:  2,
			Rules: []model.SpendingRule{
				{
					Currency: "USD", Precision: 100,
					MaxTransaction: "500000", DailyLimit: "2000000", HourlyLimit: "500000", LifetimeLimit: "50000000",
					MaxTxnsPerHour: &maxHourMid, MaxTxnsPerDay: &maxDayMid,
					ApprovalAbove: "100000", ApprovalTTLSeconds: &ttlRoot,
				},
			},
			SourceBalanceIDs:      []string{"bln_treasury", "bln_ops"},
			DestinationBalanceIDs: []string{"bln_vendor_a", "bln_vendor_b", "bln_vendor_c"},
		},
		{
			APIKeyID: "key_agent",
			Version:  3,
			Rules: []model.SpendingRule{
				{
					Currency: "USD", Precision: 100,
					MaxTransaction: "100000", DailyLimit: "500000", HourlyLimit: "150000", LifetimeLimit: "10000000",
					MaxTxnsPerHour: &maxHourAgent, MaxTxnsPerDay: &maxDayAgent,
					ApprovalAbove: "25000", ApprovalTTLSeconds: &ttlSub,
				},
			},
			SourceBalanceIDs:      []string{"bln_ops"},
			DestinationBalanceIDs: []string{"bln_vendor_a", "bln_vendor_b"},
		},
		{
			APIKeyID: "key_sub_agent",
			Version:  1,
			Rules: []model.SpendingRule{
				{
					Currency: "USD", Precision: 100,
					MaxTransaction: "25000", DailyLimit: "100000", HourlyLimit: "50000", LifetimeLimit: "2000000",
					MaxTxnsPerHour: &maxHourSub, MaxTxnsPerDay: &maxDaySub,
					ApprovalAbove: "10000", ApprovalTTLSeconds: &ttlSub,
				},
			},
			SourceBalanceIDs:      []string{"bln_ops"},
			DestinationBalanceIDs: []string{"bln_vendor_a"},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eff := policy.Intersect("key_sub_agent", chain)
		if eff == nil || eff.DenyAll || len(eff.Rules) != 1 {
			b.Fatalf("unexpected effective policy: %+v", eff)
		}
	}
}

func BenchmarkPolicyValidateNarrowing(b *testing.B) {
	maxHourParent, maxDayParent := 100, 1000
	maxHourChild, maxDayChild := 20, 200
	ttl := 3600
	parent := &model.KeyPolicy{
		APIKeyID: "key_parent",
		Rules: []model.SpendingRule{
			{
				Currency: "USD", Precision: 100,
				MaxTransaction: "100000", DailyLimit: "500000", HourlyLimit: "200000", LifetimeLimit: "10000000",
				MaxTxnsPerHour: &maxHourParent, MaxTxnsPerDay: &maxDayParent,
				ApprovalAbove: "25000", ApprovalTTLSeconds: &ttl,
			},
		},
		SourceBalanceIDs:      []string{"bln_ops", "bln_treasury"},
		DestinationBalanceIDs: []string{"bln_vendor_a", "bln_vendor_b"},
	}
	child := model.KeyPolicy{
		APIKeyID: "key_child",
		Rules: []model.SpendingRule{
			{
				Currency: "USD", Precision: 100,
				MaxTransaction: "25000", DailyLimit: "100000", HourlyLimit: "50000", LifetimeLimit: "1000000",
				MaxTxnsPerHour: &maxHourChild, MaxTxnsPerDay: &maxDayChild,
				ApprovalAbove: "10000", ApprovalTTLSeconds: &ttl,
			},
		},
		SourceBalanceIDs:      []string{"bln_ops"},
		DestinationBalanceIDs: []string{"bln_vendor_a"},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := policy.ValidateNarrowing(child, parent); err != nil {
			b.Fatalf("unexpected narrowing error: %v", err)
		}
	}
}

func BenchmarkPolicyComputeIntentHash(b *testing.B) {
	intent := model.PolicyIntent{
		Rationale: "Settling monthly cloud compute invoice #INV-2026-1209 within approved vendor allowance",
		TaskID:    "task_ap_settlement_9912",
		TraceID:   "trace_019b2e8a4f21c3",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h := policy.ComputeIntentHash(intent)
		if len(h) != 64 {
			b.Fatalf("unexpected intent hash length: %d", len(h))
		}
	}
}

func BenchmarkIntegrityReplay1000Txns(b *testing.B) {
	const numBalances = 100
	const numTxns = 1000
	const amount = int64(2500)

	credits := make([]int64, numBalances)
	debits := make([]int64, numBalances)
	txns := make([]model.ChainRow, numTxns)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	for i := 0; i < numTxns; i++ {
		srcIdx := i % numBalances
		dstIdx := (i + 1) % numBalances
		debits[srcIdx] += amount
		credits[dstIdx] += amount
		txns[i] = model.ChainRow{
			ID:            fmt.Sprintf("%d", i+1),
			TransactionID: fmt.Sprintf("txn_%06d", i+1),
			Source:        fmt.Sprintf("bln_%03d", srcIdx),
			Destination:   fmt.Sprintf("bln_%03d", dstIdx),
			Amount:        "25.00",
			PreciseAmount: "2500",
			Precision:     "100",
			Rate:          "1",
			Currency:      "USD",
			Status:        "APPLIED",
			Reference:     fmt.Sprintf("ref_%06d", i+1),
			CreatedAt:     now.Add(time.Duration(i) * time.Millisecond),
		}
	}

	balances := make([]integrity.Balance, numBalances)
	for i := 0; i < numBalances; i++ {
		balances[i] = integrity.Balance{
			ID:              fmt.Sprintf("bln_%03d", i),
			Currency:        "USD",
			Balance:         fmt.Sprintf("%d", credits[i]-debits[i]),
			Credit:          fmt.Sprintf("%d", credits[i]),
			Debit:           fmt.Sprintf("%d", debits[i]),
			InflightBalance: "0",
			InflightCredit:  "0",
			InflightDebit:   "0",
		}
	}
	snapshot := integrity.Snapshot{Balances: balances, Transactions: txns}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rep := integrity.Check(snapshot)
		if !rep.Verified || len(rep.Issues) != 0 {
			b.Fatalf("expected clean integrity replay, got %d issues: %+v", len(rep.Issues), rep.Issues)
		}
	}
}
