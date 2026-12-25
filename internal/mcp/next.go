package mcp

import (
	"fmt"
	"slices"
	"strings"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const askPolicy = " Do not try to work around it; if the payment is needed, ask the person who manages your policy."

// nextSteps tells an agent what it can usefully do after each refusal.
var nextSteps = map[domain.Code]string{
	domain.CodeInvalidRequest:  "Correct the arguments named in the message and call the tool again.",
	domain.CodeUnauthenticated: "Your credential is not valid any more; ask the person who runs you for a new key.",
	domain.CodeForbidden:       "Your credential lacks the scope named in details; ask the person who manages it, and do not retry until it has changed.",
	domain.CodeNotFound:        "Check the ID; use find_accounts or list_transfers to look up the right one.",
	domain.CodeConflict:        "Read the current state, then decide whether the change is still needed.",
	domain.CodeRateLimited:     "Wait a few seconds, then repeat the same call.",
	domain.CodePayloadTooLarge: "Send less data in one call.",

	domain.CodeInsufficientFunds:     "Use an amount up to what is available, choose another source account, or ask for the account to be funded.",
	domain.CodeAssetMismatch:         "Use get_account to see each account's asset, and pay between accounts that share one.",
	domain.CodeAccountNotOpen:        "This account accepts no payments now; choose another account or ask a person.",
	domain.CodeReferenceConflict:     "This reference already belongs to a different payment; look it up with get_transfer and ref:<reference>, and use a new reference only for a new payment.",
	domain.CodeVersionConflict:       "Someone changed this in the meantime; read the current version, then decide whether your change is still needed.",
	domain.CodeInvalidState:          "Call get_transfer to see the current status, because this action is no longer possible in it.",
	domain.CodeCaptureExceedsHold:    "Capture at most what is still held: the leg's amount minus captured and released.",
	domain.CodeReversalExceedsPosted: "Reverse at most what is left: the leg's captured minus reversed.",

	domain.CodePolicyDenied:            "You are not allowed to move money." + askPolicy,
	domain.CodePolicyFrozen:            "You or an agent above you is frozen; stop making payments and tell a person.",
	domain.CodePolicyWorkspaceHalted:   "All payments are stopped in this workspace; wait for a person to resume it.",
	domain.CodePolicyAssetNotAllowed:   "Use an asset that whoami shows in your policy." + askPolicy,
	domain.CodePolicyAccountNotAllowed: "Use an account that whoami shows in your policy." + askPolicy,
	domain.CodePolicyIntentRequired:    "Call again with a rationale that says why this payment is needed.",
	domain.CodePolicyMaxTransfer:       "One payment may not exceed the limit in details, and it must not be split to avoid that." + askPolicy,
	domain.CodePolicyHourlyLimit:       "Pay at most the remaining amount in details, or wait for the next UTC hour." + askPolicy,
	domain.CodePolicyDailyLimit:        "Pay at most the remaining amount in details, or wait for the next UTC day." + askPolicy,
	domain.CodePolicyLifetimeLimit:     "This budget does not reset." + askPolicy,
	domain.CodePolicyVelocity:          "You have made too many payments in this window; wait until it resets, as whoami shows.",
	domain.CodePolicyApprovalPending:   "A person has not decided yet; check later with get_transfer and do not create the payment again.",
	domain.CodePolicySelfApproval:      "Someone outside your delegation tree must decide.",
}

// Whether a call may be repeated after an unclear failure depends on what stops it from taking
// effect twice, so each tool that writes says so itself.
const (
	retryRead      = "This tool changes nothing, so wait a few seconds and repeat the call once; if it fails again, tell a person."
	retryReference = "It is not known whether this took effect. Wait a few seconds, then repeat exactly the same call with the same reference, which cannot take effect twice; if it fails again, tell a person."
	retryRelease   = "It is not known whether the transfer was released. Check its status with get_transfer first, and call release_transfer again only if it is still open."

	captureConflict = "This capture reference was already used on this transfer with different amounts. Use get_transfer to see what was captured, and use a new reference only for a further capture."
)

// next returns the advice for a refusal of this tool.
func (t tool) next(code domain.Code) string {
	switch {
	case code == domain.CodeInternal || code == domain.CodeUnavailable:
		if t.retry == "" {
			return retryRead
		}
		return t.retry
	case code == domain.CodeReferenceConflict && t.def.Name == "capture_transfer":
		return captureConflict
	}
	return advice(code)
}

func advice(code domain.Code) string {
	if next, ok := nextSteps[code]; ok {
		return next
	}
	return "Read the message, and ask a person if you cannot resolve it."
}

// partlyPaid describes a hold that was captured in part and is still open, per asset.
// It returns "" for any other transfer.
func partlyPaid(t domain.Transfer) string {
	type sums struct{ paid, reserved domain.Amount }
	totals := map[string]sums{}
	var assets []string
	paid := false
	for _, l := range t.Legs {
		s, seen := totals[l.Asset]
		if !seen {
			assets = append(assets, l.Asset)
		}
		s.paid = s.paid.Add(l.Captured)
		s.reserved = s.reserved.Add(l.Amount.Sub(l.Captured).Sub(l.Released))
		totals[l.Asset] = s
		paid = paid || l.Captured.Sign() > 0
	}
	if t.Status != domain.StatusHeld || !paid {
		return ""
	}
	slices.Sort(assets)
	parts := make([]string, len(assets))
	for i, asset := range assets {
		parts[i] = fmt.Sprintf("%s: %s paid, %s still reserved", asset, totals[asset].paid, totals[asset].reserved)
	}
	return strings.Join(parts, "; ")
}

// statusNext explains a transfer's status to the agent that just acted on it.
func statusNext(t domain.Transfer) string {
	switch t.Status {
	case domain.StatusAwaitingApproval:
		return "No money has moved. The funds are reserved until a person approves or rejects this payment. Do not create it again and do not split it. " +
			"Check later with get_transfer, or cancel it with release_transfer."
	case domain.StatusHeld:
		if sums := partlyPaid(t); sums != "" {
			return "Partly paid, in minor units: " + sums + ". Use capture_transfer with a new reference to pay more, or release_transfer to cancel only what is still reserved."
		}
		return "The funds are reserved, not paid. Use capture_transfer to pay or release_transfer to cancel."
	case domain.StatusScheduled:
		return "Nothing is reserved. The payment runs at execute_at and your policy is checked then; look at get_transfer afterwards."
	case domain.StatusPosted:
		return "The payment is complete. Use reverse_transfer if it must be returned."
	case domain.StatusFailed:
		return "The payment failed and no money moved. failure_code says why."
	}
	return "No money moved, and this transfer is final."
}
