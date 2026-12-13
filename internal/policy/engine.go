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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devaccuracy/ledgerforge/model"
)

const (
	MaxIntentRationaleBytes = 1024
	MaxIntentIDBytes        = 256
)

var ErrDenied = errors.New("spending policy denied transaction")
var ErrApprovalRequired = errors.New("transaction requires an independent approval decision")
var ErrIdentityConflict = errors.New("policy idempotency identity already has different transaction details")

type intentKey struct{}
type decisionReasonKey struct{}

// SanitizeUTF8Clamp trims whitespace, strips NUL bytes, removes invalid UTF-8
// sequences, and truncates s at a valid UTF-8 rune boundary of at most maxBytes.
func SanitizeUTF8Clamp(s string, maxBytes int) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ToValidUTF8(s, "")
	s = strings.TrimSpace(s)
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i, r := range s {
		rl := utf8.RuneLen(r)
		if i+rl > maxBytes {
			break
		}
		n = i + rl
	}
	return s[:n]
}

// IsValidIntentHash reports whether s is a 64-character lowercase hexadecimal SHA-256 digest.
func IsValidIntentHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// WithIntent attaches structured agent intent to ctx for policy admission and
// KYA provenance sealing.
func WithIntent(ctx context.Context, intent model.PolicyIntent) context.Context {
	intent.Rationale = SanitizeUTF8Clamp(intent.Rationale, MaxIntentRationaleBytes)
	intent.TaskID = SanitizeUTF8Clamp(intent.TaskID, MaxIntentIDBytes)
	intent.TraceID = SanitizeUTF8Clamp(intent.TraceID, MaxIntentIDBytes)
	if intent.Rationale != "" || intent.TaskID != "" || intent.TraceID != "" {
		intent.IntentHash = ComputeIntentHash(intent)
	} else if intent.IntentHash != "" {
		h := strings.ToLower(strings.TrimSpace(intent.IntentHash))
		if IsValidIntentHash(h) {
			intent.IntentHash = h
		} else {
			intent.IntentHash = ""
		}
	}
	return context.WithValue(ctx, intentKey{}, intent)
}

// IntentFromContext retrieves structured agent intent from ctx if present.
func IntentFromContext(ctx context.Context) model.PolicyIntent {
	v, _ := ctx.Value(intentKey{}).(model.PolicyIntent)
	return v
}

// ComputeIntentHash produces a deterministic SHA-256 commitment over intent fields.
func ComputeIntentHash(intent model.PolicyIntent) string {
	raw, _ := json.Marshal(struct {
		Rationale string `json:"rationale,omitempty"`
		TaskID    string `json:"task_id,omitempty"`
		TraceID   string `json:"trace_id,omitempty"`
	}{
		Rationale: strings.TrimSpace(intent.Rationale),
		TaskID:    strings.TrimSpace(intent.TaskID),
		TraceID:   strings.TrimSpace(intent.TraceID),
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// WithDecisionReason attaches an approver's decision reason to ctx.
func WithDecisionReason(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, decisionReasonKey{}, strings.TrimSpace(reason))
}

// DecisionReasonFromContext retrieves an approver's decision reason from ctx.
func DecisionReasonFromContext(ctx context.Context) string {
	v, _ := ctx.Value(decisionReasonKey{}).(string)
	return v
}

type Store interface {
	GetKeyPolicy(context.Context, string) (*model.KeyPolicy, error)
	PutKeyPolicy(context.Context, model.KeyPolicy) (*model.KeyPolicy, error)
	DeleteKeyPolicy(context.Context, string) error
	FreezeKeyPolicy(context.Context, string, Principal, string) (*model.PolicyFreezeState, error)
	UnfreezeKeyPolicy(context.Context, string, Principal) (*model.PolicyFreezeState, error)
	KeyDelegationRoot(context.Context, string) (string, error)
	SimulatePolicy(context.Context, string, []model.PolicyLeg) (*model.PolicyProjection, error)
	AdmitPolicy(context.Context, string, string, []model.PolicyLeg) (*model.PolicyAdmission, error)
	VerifyPolicyLeg(context.Context, *model.Transaction) (*model.PolicyAdmission, error)
	CheckPolicyCommit(context.Context, string) error
	ReleasePolicyLeg(context.Context, string) error
	ListPolicyApprovals(context.Context, string) ([]model.PolicyAdmission, error)
	DecidePolicyApproval(context.Context, string, Principal, bool) (*model.PolicyAdmission, error)
	PolicyCapacity(context.Context, string) ([]model.PolicyCapacity, error)
	PolicyHoldIDs(context.Context, string) ([]string, error)
}

type Engine struct{ Store Store }

func (e Engine) Admit(ctx context.Context, identity string, legs []model.PolicyLeg) (*model.PolicyAdmission, error) {
	p := FromContext(ctx)
	if p.Master || p.APIKeyID == "" || IsInternal(ctx) {
		return nil, nil
	}
	if identity == "" {
		return nil, fmt.Errorf("policy admission requires an idempotency reference")
	}
	return e.Store.AdmitPolicy(ctx, p.APIKeyID, identity, legs)
}

func Apply(a *model.PolicyAdmission, t *model.Transaction) {
	if a == nil {
		return
	}
	if t.MetaData == nil {
		t.MetaData = map[string]interface{}{}
	}
	t.MetaData["policy_admission_id"] = a.ID
	t.MetaData["policy_approval"] = a.Decision
	if a.Decision != "not_required" {
		t.Inflight = true
		t.MetaData["inflight"] = true
		// Settlement schedules never supply independent approval authority.
		t.InflightCommitDate = time.Time{}
		// Enforce approval hold TTL when configured and stricter than caller expiry.
		if a.ExpiresAt != nil && !a.ExpiresAt.IsZero() {
			if t.InflightExpiryDate.IsZero() || a.ExpiresAt.Before(t.InflightExpiryDate) {
				t.InflightExpiryDate = a.ExpiresAt.UTC()
			}
		}
	}
}
