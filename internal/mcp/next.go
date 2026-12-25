package mcp

import "github.com/devaccuracy/ledgerforge/v2/internal/domain"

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
	domain.CodeInternal:        "Repeat the same call once with the same reference, which cannot pay twice; if it fails again, tell a person.",
	domain.CodeUnavailable:     "Wait a few seconds and repeat the same call with the same reference.",

	domain.CodeInsufficientFunds:     "Use an amount up to what is available, choose another source account, or ask for the account to be funded.",
	domain.CodeAssetMismatch:         "Use get_account to see each account's asset, and pay between accounts that share one.",
	domain.CodeAccountNotOpen:        "This account accepts no payments now; choose another account or ask a person.",
	domain.CodeReferenceConflict:     "This reference already belongs to a different payment; look it up with get_transfer and ref:<reference>, and use a new reference only for a new payment.",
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

// statusNext explains a transfer's status to the agent that just acted on it.
func statusNext(t domain.Transfer) string {
	switch t.Status {
	case domain.StatusAwaitingApproval:
		return "No money has moved. The funds are reserved until a person approves or rejects this payment. Do not create it again and do not split it. " +
			"Check later with get_transfer, or cancel it with release_transfer."
	case domain.StatusHeld:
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
