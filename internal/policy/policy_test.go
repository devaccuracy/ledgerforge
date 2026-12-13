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
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/model"
	"github.com/stretchr/testify/require"
)

func intPtr(v int) *int { return &v }

func TestPolicyValidation(t *testing.T) {
	valid := model.KeyPolicy{
		Rules: []model.SpendingRule{{
			Currency:           "USD",
			Precision:          100,
			MaxTransaction:     "9007199254740993",
			DailyLimit:         "0",
			HourlyLimit:        "500",
			LifetimeLimit:      "10000",
			MaxTxnsPerHour:     intPtr(0),
			MaxTxnsPerDay:      intPtr(10),
			ApprovalAbove:      "10",
			ApprovalTTLSeconds: intPtr(300),
		}},
	}
	require.NoError(t, Validate(valid))

	for _, bad := range []string{"-1", "1.5", "01", "1e3", "+1", " 1"} {
		for _, setter := range []func(*model.SpendingRule, string){
			func(r *model.SpendingRule, v string) { r.DailyLimit = v },
			func(r *model.SpendingRule, v string) { r.HourlyLimit = v },
			func(r *model.SpendingRule, v string) { r.LifetimeLimit = v },
			func(r *model.SpendingRule, v string) { r.MaxTransaction = v },
			func(r *model.SpendingRule, v string) { r.ApprovalAbove = v },
		} {
			p := valid
			p.Rules = append([]model.SpendingRule(nil), valid.Rules...)
			setter(&p.Rules[0], bad)
			require.Error(t, Validate(p))
		}
	}

	for _, precision := range []float64{0, 0.5, math.NaN(), math.Inf(1)} {
		p := valid
		p.Rules = append([]model.SpendingRule(nil), valid.Rules...)
		p.Rules[0].Precision = precision
		require.Error(t, Validate(p))
	}

	neg := valid
	neg.Rules = append([]model.SpendingRule(nil), valid.Rules...)
	neg.Rules[0].MaxTxnsPerHour = intPtr(-1)
	require.Error(t, Validate(neg))

	negDay := valid
	negDay.Rules = append([]model.SpendingRule(nil), valid.Rules...)
	negDay.Rules[0].MaxTxnsPerDay = intPtr(-1)
	require.Error(t, Validate(negDay))

	for _, badTTL := range []int{0, -1, -60} {
		p := valid
		p.Rules = append([]model.SpendingRule(nil), valid.Rules...)
		p.Rules[0].ApprovalTTLSeconds = intPtr(badTTL)
		require.Error(t, Validate(p))
	}
}

func TestAllowedDirectional(t *testing.T) {
	require.True(t, AllowedDirectional(nil, nil, "any"))
	require.True(t, AllowedDirectional([]string{"a", "b"}, nil, "a"))
	require.False(t, AllowedDirectional([]string{"a", "b"}, nil, "c"))
	require.True(t, AllowedDirectional(nil, []string{"b", "c"}, "b"))
	require.False(t, AllowedDirectional(nil, []string{"b", "c"}, "a"))
	// Must satisfy BOTH legacy and directional when both are non-empty.
	require.True(t, AllowedDirectional([]string{"a", "b"}, []string{"b", "c"}, "b"))
	require.False(t, AllowedDirectional([]string{"a", "b"}, []string{"b", "c"}, "a"))
	require.False(t, AllowedDirectional([]string{"a", "b"}, []string{"b", "c"}, "c"))
}

func TestViolationErrorWrapping(t *testing.T) {
	err := Deny(apierror.ErrPolHourlyLimitExceeded, "hourly limit reached", map[string]any{"limit_minor": "100"})
	require.ErrorIs(t, err, ErrDenied)
	v, ok := ExtractViolation(err)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolHourlyLimitExceeded, v.Code)
	require.Equal(t, "hourly limit reached", v.Message)
	require.Equal(t, "100", v.Details["limit_minor"])

	approvalErr := NewViolation(ErrApprovalRequired, apierror.ErrPolApprovalRequired, "approval needed", nil)
	require.ErrorIs(t, approvalErr, ErrApprovalRequired)
	v, ok = ExtractViolation(approvalErr)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolApprovalRequired, v.Code)

	conflictErr := NewViolation(ErrIdentityConflict, apierror.ErrPolIdentityConflict, "conflict", nil)
	require.ErrorIs(t, conflictErr, ErrIdentityConflict)
	v, ok = ExtractViolation(conflictErr)
	require.True(t, ok)
	require.Equal(t, apierror.ErrPolIdentityConflict, v.Code)
}

func TestApplyApprovalTTLAndContextHelpers(t *testing.T) {
	ctx := WithIntent(context.Background(), model.PolicyIntent{
		Rationale: "  pay vendor  ",
		TaskID:    " task-1 ",
		TraceID:   " trace-1 ",
	})
	intent := IntentFromContext(ctx)
	require.Equal(t, "pay vendor", intent.Rationale)
	require.Equal(t, "task-1", intent.TaskID)
	require.Equal(t, "trace-1", intent.TraceID)
	require.NotEmpty(t, intent.IntentHash)
	require.Equal(t, ComputeIntentHash(intent), intent.IntentHash)

	ctx = WithDecisionReason(ctx, "  verified invoice  ")
	require.Equal(t, "verified invoice", DecisionReasonFromContext(ctx))

	exp := time.Now().UTC().Add(5 * time.Minute)
	adm := &model.PolicyAdmission{ID: "adm_1", Decision: "pending", ExpiresAt: &exp}
	txn := &model.Transaction{}
	Apply(adm, txn)
	require.True(t, txn.Inflight)
	require.Equal(t, exp, txn.InflightExpiryDate)

	// Caller's stricter expiry is preserved.
	earlier := time.Now().UTC().Add(1 * time.Minute)
	txn2 := &model.Transaction{InflightExpiryDate: earlier}
	Apply(adm, txn2)
	require.Equal(t, earlier, txn2.InflightExpiryDate)
}

func TestApprovalRequiresExplicitIndependentAuthority(t *testing.T) {
	require.False(t, Principal{APIKeyID: "agent", Scopes: []string{"*:*", "transactions:write", "approvals:*"}}.CanApprove())
	require.True(t, Principal{APIKeyID: "reviewer", Scopes: []string{"approvals:write"}}.CanApprove())
	require.True(t, Principal{Master: true}.CanApprove())
	scopes := []string{"transactions:write"}
	ctx := WithPrincipal(context.Background(), Principal{APIKeyID: "trusted", Scopes: scopes})
	scopes[0] = "approvals:write"
	require.False(t, FromContext(ctx).CanApprove())
	require.Equal(t, "trusted", FromContext(ctx).APIKeyID)
}

func TestSanitizeUTF8ClampAndIntentHashIntegrity(t *testing.T) {
	// NUL stripping, invalid UTF-8 removal, trimming, and rune-boundary clamping.
	require.Equal(t, "hello", SanitizeUTF8Clamp(" \x00he\x00llo\xff ", 32))
	// Multi-byte UTF-8: '€' is 3 bytes, 'é' is 2 bytes, '😀' is 4 bytes.
	s := "a€b" // 1 + 3 + 1 = 5 bytes
	clamped := SanitizeUTF8Clamp(s, 3)
	require.True(t, utf8.ValidString(clamped))
	require.Equal(t, "a", clamped)

	clamped4 := SanitizeUTF8Clamp(s, 4)
	require.True(t, utf8.ValidString(clamped4))
	require.Equal(t, "a€", clamped4)

	emoji := "😀😀" // 8 bytes
	clampedEmoji := SanitizeUTF8Clamp(emoji, 5)
	require.True(t, utf8.ValidString(clampedEmoji))
	require.Equal(t, "😀", clampedEmoji)
	require.Equal(t, "", SanitizeUTF8Clamp(emoji, 3))
	require.Equal(t, "", SanitizeUTF8Clamp("abc", 0))

	// IsValidIntentHash validation.
	validHash := strings.Repeat("a", 32) + strings.Repeat("0", 32)
	require.True(t, IsValidIntentHash(validHash))
	require.False(t, IsValidIntentHash(strings.ToUpper(validHash)))
	require.False(t, IsValidIntentHash(validHash[:63]))
	require.False(t, IsValidIntentHash(validHash+"a"))
	require.False(t, IsValidIntentHash(strings.Repeat("g", 64)))

	// WithIntent prevents forging a mismatched hash when intent fields are present.
	forged := strings.Repeat("f", 64)
	longRationale := strings.Repeat("€", 400) // 1200 bytes > 1024
	ctx := WithIntent(context.Background(), model.PolicyIntent{
		Rationale:  " \x00" + longRationale,
		TaskID:     "task\x00-" + strings.Repeat("x", 300),
		TraceID:    "trace-1",
		IntentHash: forged,
	})
	got := IntentFromContext(ctx)
	require.True(t, utf8.ValidString(got.Rationale))
	require.LessOrEqual(t, len(got.Rationale), MaxIntentRationaleBytes)
	require.NotContains(t, got.Rationale, "\x00")
	require.LessOrEqual(t, len(got.TaskID), MaxIntentIDBytes)
	require.NotContains(t, got.TaskID, "\x00")
	require.NotEqual(t, forged, got.IntentHash)
	require.Equal(t, ComputeIntentHash(got), got.IntentHash)

	// Hash-only intent: valid uppercase hex is normalized to lowercase.
	ctxHashOnly := WithIntent(context.Background(), model.PolicyIntent{
		IntentHash: "  " + strings.ToUpper(validHash) + "  ",
	})
	require.Equal(t, validHash, IntentFromContext(ctxHashOnly).IntentHash)

	// Hash-only intent: malformed non-hex value is cleared.
	ctxBadHash := WithIntent(context.Background(), model.PolicyIntent{
		IntentHash: "not-a-valid-sha256-hash",
	})
	require.Empty(t, IntentFromContext(ctxBadHash).IntentHash)
}
