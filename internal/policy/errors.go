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
	"errors"
	"fmt"

	"github.com/devaccuracy/ledgerforge/internal/apierror"
)

// ViolationError carries a canonical POL_* error code and structured numeric
// details while wrapping the underlying policy sentinel error so errors.Is
// checks against ErrDenied, ErrApprovalRequired, and ErrIdentityConflict stay
// backward compatible.
type ViolationError struct {
	Code    apierror.ErrorCode
	Message string
	Details map[string]any
	Cause   error
}

func (e *ViolationError) Error() string {
	if e.Cause != nil && e.Message != "" {
		return fmt.Sprintf("%s: %s", e.Cause.Error(), e.Message)
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return string(e.Code)
}

func (e *ViolationError) Unwrap() error {
	return e.Cause
}

// NewViolation creates a structured policy error wrapping cause.
func NewViolation(cause error, code apierror.ErrorCode, message string, details map[string]any) *ViolationError {
	return &ViolationError{
		Code:    code,
		Message: message,
		Details: details,
		Cause:   cause,
	}
}

// Deny builds a ViolationError wrapping ErrDenied.
func Deny(code apierror.ErrorCode, message string, details map[string]any) *ViolationError {
	if code == "" {
		code = apierror.ErrPolDenied
	}
	return NewViolation(ErrDenied, code, message, details)
}

// ExtractViolation unwraps a ViolationError from err if present.
func ExtractViolation(err error) (*ViolationError, bool) {
	var v *ViolationError
	if errors.As(err, &v) {
		return v, true
	}
	return nil, false
}
