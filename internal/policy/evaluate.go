package policy

import (
	"fmt"
	"slices"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const (
	windowHour     = "hour"
	windowDay      = "day"
	windowLifetime = "lifetime"

	defaultApprovalTTL = 24 * time.Hour
	maxApprovalTTL     = 30 * 24 * time.Hour
)

// node is one principal on a delegation path with its own policy, if it has one.
type node struct {
	Principal domain.Principal
	Policy    *domain.Policy
	// Unreadable is set if the stored document cannot be parsed. Policy then has no rules, which
	// allows nothing, and whatever applies or shows rules returns this error through readable.
	Unreadable error
}

// readable must pass before the rules on paths are used. Managing a principal does not need it,
// so that a policy that cannot be read can be replaced.
func readable(paths ...[]node) error {
	for _, n := range slices.Concat(paths...) {
		if n.Unreadable != nil {
			return n.Unreadable
		}
	}
	return nil
}

type usageKey struct{ Principal, Asset, Window string }

type usageValue struct {
	Used      domain.Amount
	Transfers int64
}

// evaluation is everything a decision depends on. evaluate reads nothing else.
type evaluation struct {
	Workspace domain.Workspace
	Operator  bool
	Path      []node            // root first, requester last
	Ledgers   map[string]string // account ID -> ledger ID, for the accounts in Legs
	Usage     map[usageKey]usageValue
	Scales    scales // only for messages; decisions never depend on it
	Legs      []domain.Leg
	Intent    *domain.Intent
	Now       time.Time
	// Recheck repeats only the rules that must still hold when an approval is decided:
	// the budget is already charged, the intent was given and approval is being granted.
	Recheck bool
}

type assetTotal struct {
	Asset string
	Total domain.Amount
}

// totals sums the legs per asset, sorted by asset so that decisions are deterministic.
func totals(legs []domain.Leg) []assetTotal {
	var out []assetTotal
	for _, leg := range legs {
		i, found := slices.BinarySearchFunc(out, leg.Asset, func(t assetTotal, asset string) int {
			switch {
			case t.Asset < asset:
				return -1
			case t.Asset > asset:
				return 1
			}
			return 0
		})
		if !found {
			out = slices.Insert(out, i, assetTotal{Asset: leg.Asset})
		}
		out[i].Total = out[i].Total.Add(leg.Amount)
	}
	return out
}

func ruleFor(doc domain.PolicyDocument, asset string) *domain.Rule {
	for i := range doc.Rules {
		if doc.Rules[i].Asset == asset {
			return &doc.Rules[i]
		}
	}
	return nil
}

func hasPolicy(path []node) bool {
	return slices.ContainsFunc(path, func(n node) bool { return n.Policy != nil })
}

// uncoveredAgent returns the agent nearest the root with no policy at or above it. Checking
// every agent, not only the requester, stops an agent that may not spend from delegating to a
// service or to a child with its own policy.
func uncoveredAgent(path []node) *node {
	for i := range path {
		if path[i].Policy != nil {
			return nil
		}
		if path[i].Principal.Kind == domain.PrincipalAgent {
			return &path[i]
		}
	}
	return nil
}

func deny(code domain.Code, principalID, rule string, details map[string]any, format string, args ...any) domain.PolicyOutcome {
	if details == nil {
		details = map[string]any{}
	}
	if principalID != "" {
		details["principal_id"] = principalID
	}
	details["rule"] = rule
	return domain.PolicyOutcome{Decision: domain.DecisionDenied, Code: code, Message: fmt.Sprintf(format, args...), Details: details}
}

// blocked covers halt, revocation and freeze, the rules that also apply to captures and decisions.
func blocked(ws domain.Workspace, path []node) *domain.PolicyOutcome {
	if ws.HaltedAt != nil {
		out := deny(domain.CodePolicyWorkspaceHalted, "", "workspace_halted",
			map[string]any{"halted_by": ws.HaltedBy, "reason": ws.HaltReason},
			"the workspace is halted: no money can move until it is resumed")
		return &out
	}
	return pathBlocked(path)
}

func pathBlocked(path []node) *domain.PolicyOutcome {
	for _, n := range path {
		switch n.Principal.Status {
		case domain.PrincipalFrozen:
			out := deny(domain.CodePolicyFrozen, n.Principal.ID, "frozen",
				map[string]any{"frozen_by": n.Principal.FrozenBy, "reason": n.Principal.FrozenReason},
				"%s is frozen, which stops it and everything it delegated to", label(n.Principal))
			return &out
		case domain.PrincipalRevoked:
			out := revokedOutcome(n.Principal)
			return &out
		}
	}
	return nil
}

func revokedOutcome(p domain.Principal) domain.PolicyOutcome {
	return deny(domain.CodePolicyDenied, p.ID, "revoked", nil, "%s is permanently revoked", label(p))
}

// evaluate decides one transfer. It is pure: the same input always gives the same outcome.
// Steps run in the order fixed by docs/spec.md. Within a step the path is walked from the root,
// so the ancestor nearest the root is the one reported.
func evaluate(in evaluation) domain.PolicyOutcome {
	if in.Operator {
		in.Path = nil
	}
	if out := blocked(in.Workspace, in.Path); out != nil { // 1, 2
		return *out
	}
	allowed := domain.PolicyOutcome{Decision: domain.DecisionAllowed}
	if in.Operator {
		return allowed
	}

	uncovered := uncoveredAgent(in.Path)
	for i, n := range in.Path { // 3
		if n.Policy != nil && n.Policy.Document.DenyAll {
			return deny(domain.CodePolicyDenied, n.Principal.ID, "deny_all", nil,
				"the policy of %s denies every transfer", label(n.Principal))
		}
		if uncovered == &in.Path[i] {
			return deny(domain.CodePolicyDenied, n.Principal.ID, "policy_required", nil,
				"%s has no spending policy, and agents are denied by default", label(n.Principal))
		}
	}
	governed := slices.DeleteFunc(slices.Clone(in.Path), func(n node) bool { return n.Policy == nil })

	if !in.Recheck { // 4
		for _, n := range governed {
			if n.Policy.Document.RequireIntent && (in.Intent == nil || blank(in.Intent.Rationale)) {
				return deny(domain.CodePolicyIntentRequired, n.Principal.ID, "require_intent", nil,
					"the policy of %s requires a rationale in intent.rationale", label(n.Principal))
			}
		}
	}

	sums := totals(in.Legs)
	for _, n := range governed { // 5
		for _, t := range sums {
			if ruleFor(n.Policy.Document, t.Asset) == nil {
				return deny(domain.CodePolicyAssetNotAllowed, n.Principal.ID, "asset",
					map[string]any{"asset": t.Asset, "requested": t.Total.String()},
					"the policy of %s has no rule for %s", label(n.Principal), t.Asset)
			}
		}
	}

	for _, n := range governed { // 6
		doc := n.Policy.Document
		for i, leg := range in.Legs {
			for _, side := range [2]struct {
				name, account     string
				accounts, ledgers []string
			}{
				{"source", leg.Source, doc.SourceAccounts, doc.SourceLedgers},
				{"destination", leg.Destination, doc.DestinationAccounts, doc.DestinationLedgers},
			} {
				if listed(side.accounts, side.ledgers, side.account, in.Ledgers[side.account]) {
					continue
				}
				rule := side.name + "_accounts"
				if len(side.accounts) == 0 {
					rule = side.name + "_ledgers"
				}
				return deny(domain.CodePolicyAccountNotAllowed, n.Principal.ID, rule,
					map[string]any{"account_id": side.account, "leg": i, "asset": leg.Asset, "requested": leg.Amount.String()},
					"the policy of %s does not allow %s account %s", label(n.Principal), side.name, side.account)
			}
		}
	}

	for _, n := range governed { // 7
		for _, t := range sums {
			limit := ruleFor(n.Policy.Document, t.Asset).MaxTransfer
			if limit != nil && t.Total.Cmp(*limit) > 0 {
				return deny(domain.CodePolicyMaxTransfer, n.Principal.ID, "max_transfer",
					limitDetails(t.Asset, *limit, domain.Amount{}, t.Total),
					"%s is over the limit of %s per transfer set by the policy of %s", in.Scales.money(t.Total, t.Asset), in.Scales.money(*limit, t.Asset), label(n.Principal))
			}
		}
	}
	if in.Recheck {
		return allowed
	}

	for _, n := range governed { // 8
		for _, t := range sums {
			for _, w := range amountWindows(ruleFor(n.Policy.Document, t.Asset)) {
				used := in.Usage[usageKey{n.Principal.ID, t.Asset, w.kind}].Used
				if w.limit == nil || used.Add(t.Total).Cmp(*w.limit) <= 0 {
					continue
				}
				d := limitDetails(t.Asset, *w.limit, used, t.Total)
				addReset(d, w.kind, in.Now)
				return deny(w.code, n.Principal.ID, w.rule, d,
					"%s would pass the %s limit of %s set by the policy of %s: %s is used and %s remains",
					in.Scales.money(t.Total, t.Asset), w.word, in.Scales.money(*w.limit, t.Asset), label(n.Principal),
					in.Scales.money(used, t.Asset), in.Scales.money(remaining(*w.limit, used), t.Asset))
			}
		}
	}

	for _, n := range governed { // 9
		for _, t := range sums {
			for _, w := range countWindows(ruleFor(n.Policy.Document, t.Asset)) {
				used := in.Usage[usageKey{n.Principal.ID, t.Asset, w.kind}].Transfers
				if w.limit == nil || used < *w.limit {
					continue
				}
				d := map[string]any{"asset": t.Asset, "limit": *w.limit, "used": used, "requested": int64(1), "remaining": int64(0)}
				addReset(d, w.kind, in.Now)
				return deny(domain.CodePolicyVelocity, n.Principal.ID, w.rule, d,
					"%s already made %d of %d %s transfers allowed per %s", label(n.Principal), used, *w.limit, t.Asset, w.kind)
			}
		}
	}

	for _, n := range governed { // 10
		for _, t := range sums {
			limit := ruleFor(n.Policy.Document, t.Asset).ApprovalAbove
			if limit == nil || t.Total.Cmp(*limit) <= 0 {
				continue
			}
			out := deny("approval_required", n.Principal.ID, "approval_above",
				limitDetails(t.Asset, *limit, domain.Amount{}, t.Total),
				"%s is over %s, so the policy of %s requires independent approval", in.Scales.money(t.Total, t.Asset), in.Scales.money(*limit, t.Asset), label(n.Principal))
			out.Decision = domain.DecisionApprovalRequired
			out.Details["approval_ttl_seconds"] = int64(approvalTTL(governed, sums) / time.Second)
			return out
		}
	}
	return allowed
}

type amountWindow struct {
	kind, rule, word string
	code             domain.Code
	limit            *domain.Amount
}

func amountWindows(r *domain.Rule) [3]amountWindow {
	return [3]amountWindow{
		{windowHour, "hourly_limit", "hourly", domain.CodePolicyHourlyLimit, r.HourlyLimit},
		{windowDay, "daily_limit", "daily", domain.CodePolicyDailyLimit, r.DailyLimit},
		{windowLifetime, "lifetime_limit", "lifetime", domain.CodePolicyLifetimeLimit, r.LifetimeLimit},
	}
}

type countWindow struct {
	kind, rule string
	limit      *int64
}

func countWindows(r *domain.Rule) [2]countWindow {
	return [2]countWindow{
		{windowHour, "max_transfers_per_hour", r.MaxTransfersPerHour},
		{windowDay, "max_transfers_per_day", r.MaxTransfersPerDay},
	}
}

func limitDetails(asset string, limit, used, requested domain.Amount) map[string]any {
	return map[string]any{
		"asset": asset, "limit": limit.String(), "used": used.String(),
		"requested": requested.String(), "remaining": remaining(limit, used).String(),
	}
}

func remaining(limit, used domain.Amount) domain.Amount {
	if left := limit.Sub(used); left.Sign() > 0 {
		return left
	}
	return domain.Amount{}
}

func addReset(details map[string]any, window string, now time.Time) {
	if at := resetsAt(window, now); at != nil {
		details["resets_at"] = at.Format(time.RFC3339)
	}
}

// listed reports whether an account passes one side's allowlists, which are alternatives.
func listed(accounts, ledgers []string, account, ledger string) bool {
	return len(accounts) == 0 && len(ledgers) == 0 ||
		slices.Contains(accounts, account) ||
		ledger != "" && slices.Contains(ledgers, ledger)
}

// approvalTTL is the smallest approval lifetime on the path for the assets being moved.
func approvalTTL(governed []node, sums []assetTotal) time.Duration {
	ttl := maxApprovalTTL
	for _, n := range governed {
		for _, t := range sums {
			if r := ruleFor(n.Policy.Document, t.Asset); r != nil {
				ttl = min(ttl, ruleTTL(r))
			}
		}
	}
	return ttl
}

func ruleTTL(r *domain.Rule) time.Duration {
	if r.ApprovalTTLSeconds == nil {
		return defaultApprovalTTL
	}
	// Clamp before multiplying, so that a huge value cannot overflow.
	seconds := min(max(*r.ApprovalTTLSeconds, 0), int64(maxApprovalTTL/time.Second))
	return time.Duration(seconds) * time.Second
}

// Windows are UTC clock hours and days. The lifetime window starts at the Unix epoch.
func windowStart(kind string, now time.Time) time.Time {
	now = now.UTC()
	switch kind {
	case windowHour:
		return now.Truncate(time.Hour)
	case windowDay:
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}
	return time.Unix(0, 0).UTC()
}

func resetsAt(kind string, now time.Time) *time.Time {
	var at time.Time
	switch kind {
	case windowHour:
		at = windowStart(kind, now).Add(time.Hour)
	case windowDay:
		at = windowStart(kind, now).AddDate(0, 0, 1)
	default:
		return nil
	}
	return &at
}
