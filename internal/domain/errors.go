package domain

import (
	"errors"
	"fmt"
	"net/http"
)

// Code is a stable, machine-readable error identifier. Clients branch on codes, not messages.
type Code string

const (
	CodeInvalidRequest  Code = "invalid_request"
	CodeUnauthenticated Code = "unauthenticated"
	CodeForbidden       Code = "forbidden"
	CodeNotFound        Code = "not_found"
	CodeConflict        Code = "conflict"
	CodeRateLimited     Code = "rate_limited"
	CodePayloadTooLarge Code = "payload_too_large"
	CodeInternal        Code = "internal"
	CodeUnavailable     Code = "unavailable"

	CodeInsufficientFunds     Code = "insufficient_funds"
	CodeAssetMismatch         Code = "asset_mismatch"
	CodeAccountNotOpen        Code = "account_not_open"
	CodeReferenceConflict     Code = "reference_conflict"
	CodeVersionConflict       Code = "version_conflict"
	CodeInvalidState          Code = "invalid_state"
	CodeCaptureExceedsHold    Code = "capture_exceeds_hold"
	CodeReversalExceedsPosted Code = "reversal_exceeds_posted"

	CodePolicyDenied            Code = "policy_denied"
	CodePolicyFrozen            Code = "policy_frozen"
	CodePolicyWorkspaceHalted   Code = "policy_workspace_halted"
	CodePolicyAssetNotAllowed   Code = "policy_asset_not_allowed"
	CodePolicyAccountNotAllowed Code = "policy_account_not_allowed"
	CodePolicyIntentRequired    Code = "policy_intent_required"
	CodePolicyMaxTransfer       Code = "policy_max_transfer_exceeded"
	CodePolicyHourlyLimit       Code = "policy_hourly_limit_exceeded"
	CodePolicyDailyLimit        Code = "policy_daily_limit_exceeded"
	CodePolicyLifetimeLimit     Code = "policy_lifetime_limit_exceeded"
	CodePolicyVelocity          Code = "policy_velocity_exceeded"
	CodePolicyApprovalPending   Code = "policy_approval_pending"
	CodePolicySelfApproval      Code = "policy_self_approval"
	CodePolicyExceedsParent     Code = "policy_exceeds_parent"
	CodeScopeExceedsParent      Code = "scope_exceeds_parent"
)

// Error is safe to return to a client. Wrap internal causes with Internal so they are
// logged but never sent.
type Error struct {
	Code    Code           `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	Status  int            `json:"-"`
	cause   error
}

func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.cause }

// With returns a copy carrying one more detail.
func (e *Error) With(key string, value any) *Error {
	out := *e
	out.Details = make(map[string]any, len(e.Details)+1)
	for k, v := range e.Details {
		out.Details[k] = v
	}
	out.Details[key] = value
	return &out
}

func E(status int, code Code, format string, args ...any) *Error {
	return &Error{Code: code, Status: status, Message: fmt.Sprintf(format, args...)}
}

func Invalid(format string, args ...any) *Error {
	return E(http.StatusBadRequest, CodeInvalidRequest, format, args...)
}

func NotFound(what, id string) *Error {
	return E(http.StatusNotFound, CodeNotFound, "%s %s was not found", what, id)
}

func Forbidden(format string, args ...any) *Error {
	return E(http.StatusForbidden, CodeForbidden, format, args...)
}

// Denied is a policy refusal. All policy_* codes are 403 and recorded as admissions.
func Denied(code Code, format string, args ...any) *Error {
	return E(http.StatusForbidden, code, format, args...)
}

func Internal(cause error) *Error {
	return &Error{Code: CodeInternal, Status: http.StatusInternalServerError, Message: "an internal error occurred", cause: cause}
}

// AsError returns err as a client-safe *Error, hiding anything unrecognised.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Internal(err)
}

func IsCode(err error, code Code) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}
