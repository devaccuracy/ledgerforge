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

package model

import "time"

// Policy amounts are exact integer minor units encoded as decimal strings.
// A currency is authorised only at the specified minor-unit multiplier.
type SpendingRule struct {
	Currency           string  `json:"currency"`
	Precision          float64 `json:"precision"`
	MaxTransaction     string  `json:"max_transaction,omitempty"`
	DailyLimit         string  `json:"daily_limit,omitempty"`
	HourlyLimit        string  `json:"hourly_limit,omitempty"`
	LifetimeLimit      string  `json:"lifetime_limit,omitempty"`
	MaxTxnsPerHour     *int    `json:"max_txns_per_hour,omitempty"`
	MaxTxnsPerDay      *int    `json:"max_txns_per_day,omitempty"`
	ApprovalAbove      string  `json:"approval_above,omitempty"`
	ApprovalTTLSeconds *int    `json:"approval_ttl_seconds,omitempty"`
}

type KeyPolicy struct {
	DenyAll               bool           `json:"deny_all,omitempty"`
	Frozen                bool           `json:"frozen,omitempty"`
	FrozenBy              string         `json:"frozen_by,omitempty"`
	FrozenReason          string         `json:"frozen_reason,omitempty"`
	FrozenAt              *time.Time     `json:"frozen_at,omitempty"`
	InheritedFrom         []string       `json:"inherited_from,omitempty"`
	APIKeyID              string         `json:"api_key_id"`
	Version               int64          `json:"version"`
	Rules                 []SpendingRule `json:"rules"`
	LedgerIDs             []string       `json:"ledger_ids,omitempty"`
	BalanceIDs            []string       `json:"balance_ids,omitempty"`
	SourceLedgerIDs       []string       `json:"source_ledger_ids,omitempty"`
	DestinationLedgerIDs  []string       `json:"destination_ledger_ids,omitempty"`
	SourceBalanceIDs      []string       `json:"source_balance_ids,omitempty"`
	DestinationBalanceIDs []string       `json:"destination_balance_ids,omitempty"`
}

// PolicyIntent captures structured agent intent attached to a policy-controlled
// request so human approvers and the hash chain have durable context.
type PolicyIntent struct {
	Rationale  string `json:"rationale,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	TraceID    string `json:"trace_id,omitempty"`
	IntentHash string `json:"intent_hash,omitempty"`
}

type PolicyFreezeState struct {
	APIKeyID string     `json:"api_key_id"`
	Frozen   bool       `json:"frozen"`
	Reason   string     `json:"reason,omitempty"`
	FrozenBy string     `json:"frozen_by,omitempty"`
	FrozenAt *time.Time `json:"frozen_at,omitempty"`
}

type PolicyLeg struct {
	TransactionID     string  `json:"transaction_id"`
	Reference         string  `json:"reference"`
	Source            string  `json:"source"`
	Destination       string  `json:"destination"`
	SourceLedger      string  `json:"source_ledger"`
	DestinationLedger string  `json:"destination_ledger"`
	Currency          string  `json:"currency"`
	Precision         float64 `json:"precision"`
	Amount            string  `json:"amount"`
}

type PolicyAdmission struct {
	ID             string      `json:"admission_id"`
	APIKeyID       string      `json:"api_key_id"`
	Identity       string      `json:"identity"`
	Version        int64       `json:"policy_version"`
	Day            time.Time   `json:"day"`
	Decision       string      `json:"decision"`
	DecidedBy      string      `json:"decided_by,omitempty"`
	DecisionReason string      `json:"decision_reason,omitempty"`
	Rationale      string      `json:"rationale,omitempty"`
	TaskID         string      `json:"task_id,omitempty"`
	TraceID        string      `json:"trace_id,omitempty"`
	IntentHash     string      `json:"intent_hash,omitempty"`
	ExpiresAt      *time.Time  `json:"expires_at,omitempty"`
	Legs           []PolicyLeg `json:"legs"`
}

type PolicyBudgetCapacity struct {
	APIKeyID       string `json:"api_key_id"`
	Used           string `json:"used_minor"`
	Limit          string `json:"daily_limit,omitempty"`
	HourlyUsed     string `json:"hourly_used_minor,omitempty"`
	HourlyLimit    string `json:"hourly_limit,omitempty"`
	LifetimeUsed   string `json:"lifetime_used_minor,omitempty"`
	LifetimeLimit  string `json:"lifetime_limit,omitempty"`
	HourlyTxnCount int    `json:"hourly_txn_count,omitempty"`
	DailyTxnCount  int    `json:"daily_txn_count,omitempty"`
	MaxTxnsPerHour *int   `json:"max_txns_per_hour,omitempty"`
	MaxTxnsPerDay  *int   `json:"max_txns_per_day,omitempty"`
}

// Used reports the narrowest declared daily budget. Remaining is the minimum
// available capacity across all charged budgets, whose usage is shown in Budgets.
type PolicyCapacity struct {
	Budgets           []PolicyBudgetCapacity `json:"budgets,omitempty"`
	Currency          string                 `json:"currency"`
	Precision         float64                `json:"precision"`
	Day               time.Time              `json:"day"`
	Used              string                 `json:"used_minor"`
	Remaining         *string                `json:"remaining_minor,omitempty"`
	HourlyRemaining   *string                `json:"hourly_remaining_minor,omitempty"`
	LifetimeRemaining *string                `json:"lifetime_remaining_minor,omitempty"`
}

// PolicyProjection reports the advisory read-only result of evaluating a
// key's effective spending policy during dry-run simulation.
type PolicyProjection struct {
	Evaluated          bool             `json:"evaluated"`
	Outcome            string           `json:"outcome"` // "allowed", "approval_required", "denied"
	PolicyVersion      int64            `json:"policy_version,omitempty"`
	Code               string           `json:"code,omitempty"`
	Reason             string           `json:"reason,omitempty"`
	Details            map[string]any   `json:"details,omitempty"`
	ApprovalTTLSeconds *int             `json:"approval_ttl_seconds,omitempty"`
	RemainingAfter     []PolicyCapacity `json:"remaining_after,omitempty"`
}
