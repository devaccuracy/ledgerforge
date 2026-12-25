package policy

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const (
	maxRules     = 200
	maxListItems = 1000
)

// checkDocument validates everything that needs no database.
func checkDocument(doc domain.PolicyDocument) error {
	if len(doc.Rules) == 0 && !doc.DenyAll {
		return domain.Invalid("a policy needs at least one rule, or deny_all").With("field", "rules")
	}
	if len(doc.Rules) > maxRules {
		return domain.Invalid("a policy can have at most %d rules", maxRules).With("field", "rules")
	}
	seen := map[string]bool{}
	for _, r := range doc.Rules {
		if seen[r.Asset] {
			return domain.Invalid("asset %q has more than one rule", r.Asset).With("field", "rules")
		}
		seen[r.Asset] = true
		for _, f := range amountFields(&r) {
			if f.limit != nil && f.limit.Sign() < 0 {
				return domain.Invalid("%s for %s cannot be negative", f.name, r.Asset).With("field", f.name)
			}
		}
		for _, f := range countFields(&r) {
			if f.limit != nil && *f.limit < 0 {
				return domain.Invalid("%s for %s cannot be negative", f.name, r.Asset).With("field", f.name)
			}
		}
		if ttl := r.ApprovalTTLSeconds; ttl != nil && (*ttl <= 0 || *ttl > int64(maxApprovalTTL/time.Second)) {
			return domain.Invalid("approval_ttl_seconds for %s must be between 1 and %d", r.Asset, int64(maxApprovalTTL/time.Second)).
				With("field", "approval_ttl_seconds")
		}
	}
	for _, l := range lists(&doc) {
		if len(*l.items) > maxListItems {
			return domain.Invalid("%s can have at most %d entries", l.name, maxListItems).With("field", l.name)
		}
	}
	return nil
}

type amountField struct {
	name  string
	limit *domain.Amount
}

func amountFields(r *domain.Rule) []amountField {
	return []amountField{
		{"max_transfer", r.MaxTransfer}, {"hourly_limit", r.HourlyLimit}, {"daily_limit", r.DailyLimit},
		{"lifetime_limit", r.LifetimeLimit}, {"approval_above", r.ApprovalAbove},
	}
}

type countField struct {
	name  string
	limit *int64
}

func countFields(r *domain.Rule) []countField {
	return []countField{{"max_transfers_per_hour", r.MaxTransfersPerHour}, {"max_transfers_per_day", r.MaxTransfersPerDay}}
}

type listField struct {
	name  string
	items *[]string
}

func lists(doc *domain.PolicyDocument) []listField {
	return []listField{
		{"source_accounts", &doc.SourceAccounts}, {"destination_accounts", &doc.DestinationAccounts},
		{"source_ledgers", &doc.SourceLedgers}, {"destination_ledgers", &doc.DestinationLedgers},
	}
}

func exceeds(ancestor, field, format string, args ...any) *domain.Error {
	return domain.E(http.StatusUnprocessableEntity, domain.CodePolicyExceedsParent, format, args...).
		With("field", field).With("principal_id", ancestor)
}

// checkNarrows refuses a child document that claims more than any ancestor allows. Leaving out
// a limit or list that an ancestor sets claims "no limit", so it is refused too. ledgers maps
// account IDs to their ledgers, because an account narrows a ledger that contains it.
func checkNarrows(doc domain.PolicyDocument, ancestors []node, ledgers map[string]string, amounts scales) error {
	if doc.DenyAll {
		return nil
	}
	if err := readable(ancestors); err != nil {
		return err
	}
	if n := uncoveredAgent(ancestors); n != nil {
		return exceeds(n.Principal.ID, "rules", "%s has no policy, so it has nothing to delegate; give it a policy first", label(n.Principal))
	}
	for _, n := range ancestors {
		if n.Policy == nil {
			continue
		}
		id, name, parent := n.Principal.ID, label(n.Principal), n.Policy.Document
		if parent.DenyAll {
			return exceeds(id, "deny_all", "the policy of %s denies every transfer", name)
		}
		for _, r := range doc.Rules {
			pr := ruleFor(parent, r.Asset)
			if pr == nil {
				return exceeds(id, "rules", "the policy of %s has no rule for %s", name, r.Asset).With("asset", r.Asset)
			}
			theirs := amountFields(pr)
			for i, f := range amountFields(&r) {
				if limit := theirs[i].limit; limit != nil && (f.limit == nil || f.limit.Cmp(*limit) > 0) {
					return exceeds(id, f.name, "%s for %s must be set and at most %s, the limit of %s", f.name, r.Asset, amounts.money(*limit, r.Asset), name).
						With("asset", r.Asset).With("limit", limit.String())
				}
			}
			counts := countFields(pr)
			for i, f := range countFields(&r) {
				if limit := counts[i].limit; limit != nil && (f.limit == nil || *f.limit > *limit) {
					return exceeds(id, f.name, "%s for %s must be set and at most %d, the limit of %s", f.name, r.Asset, *limit, name).
						With("asset", r.Asset).With("limit", *limit)
				}
			}
			// An omitted lifetime claims nothing: the smallest on the path applies.
			if r.ApprovalTTLSeconds != nil && ruleTTL(&r) > ruleTTL(pr) {
				limit := int64(ruleTTL(pr) / time.Second)
				return exceeds(id, "approval_ttl_seconds", "approval_ttl_seconds for %s must be at most %d, the limit of %s", r.Asset, limit, name).
					With("asset", r.Asset).With("limit", limit)
			}
		}
		for _, side := range [2]struct {
			name                     string
			accounts, ledgers        []string
			parentAccts, parentLedgs []string
		}{
			{"source", doc.SourceAccounts, doc.SourceLedgers, parent.SourceAccounts, parent.SourceLedgers},
			{"destination", doc.DestinationAccounts, doc.DestinationLedgers, parent.DestinationAccounts, parent.DestinationLedgers},
		} {
			if len(side.parentAccts)+len(side.parentLedgs) == 0 {
				continue
			}
			field := side.name + "_accounts"
			if len(side.accounts)+len(side.ledgers) == 0 {
				if len(side.parentAccts) == 0 {
					field = side.name + "_ledgers"
				}
				return exceeds(id, field, "%s restricts %s accounts, so this policy must list the ones it allows", name, side.name)
			}
			for _, acc := range side.accounts {
				if !listed(side.parentAccts, side.parentLedgs, acc, ledgers[acc]) {
					return exceeds(id, field, "the policy of %s does not allow %s account %s", name, side.name, acc).With("value", acc)
				}
			}
			for _, led := range side.ledgers {
				if !slices.Contains(side.parentLedgs, led) {
					return exceeds(id, side.name+"_ledgers", "the policy of %s does not allow %s ledger %s", name, side.name, led).With("value", led)
				}
			}
		}
	}
	return nil
}

// intersect combines every policy on the path for display. Decisions never use it: evaluate
// applies each document on its own. A side with nothing in common becomes deny_all, because an
// empty list would read as unrestricted.
func intersect(path []node, ledgers map[string]string) domain.PolicyDocument {
	out := domain.PolicyDocument{Rules: []domain.Rule{}}
	first := true
	for _, n := range path {
		if n.Policy == nil {
			continue
		}
		doc := n.Policy.Document
		out.DenyAll = out.DenyAll || doc.DenyAll
		out.RequireIntent = out.RequireIntent || doc.RequireIntent
		if first {
			first = false
			out.Rules = append(out.Rules, doc.Rules...)
		} else {
			out.Rules = intersectRules(out.Rules, doc.Rules)
		}
		var empty bool
		out.SourceAccounts, out.SourceLedgers, empty = intersectSide(
			out.SourceAccounts, out.SourceLedgers, doc.SourceAccounts, doc.SourceLedgers, ledgers)
		out.DenyAll = out.DenyAll || empty
		out.DestinationAccounts, out.DestinationLedgers, empty = intersectSide(
			out.DestinationAccounts, out.DestinationLedgers, doc.DestinationAccounts, doc.DestinationLedgers, ledgers)
		out.DenyAll = out.DenyAll || empty
	}
	return out
}

func intersectRules(a, b []domain.Rule) []domain.Rule {
	out := []domain.Rule{}
	for _, x := range a {
		y := ruleFor(domain.PolicyDocument{Rules: b}, x.Asset)
		if y == nil {
			continue
		}
		r := domain.Rule{
			Asset:               x.Asset,
			MaxTransfer:         minAmount(x.MaxTransfer, y.MaxTransfer),
			HourlyLimit:         minAmount(x.HourlyLimit, y.HourlyLimit),
			DailyLimit:          minAmount(x.DailyLimit, y.DailyLimit),
			LifetimeLimit:       minAmount(x.LifetimeLimit, y.LifetimeLimit),
			MaxTransfersPerHour: minCount(x.MaxTransfersPerHour, y.MaxTransfersPerHour),
			MaxTransfersPerDay:  minCount(x.MaxTransfersPerDay, y.MaxTransfersPerDay),
			ApprovalAbove:       minAmount(x.ApprovalAbove, y.ApprovalAbove),
		}
		if x.ApprovalTTLSeconds != nil || y.ApprovalTTLSeconds != nil {
			ttl := int64(min(ruleTTL(&x), ruleTTL(y)) / time.Second)
			r.ApprovalTTLSeconds = &ttl
		}
		out = append(out, r)
	}
	return out
}

func intersectSide(accA, ledA, accB, ledB []string, ledgers map[string]string) (accounts, leds []string, empty bool) {
	switch {
	case len(accB)+len(ledB) == 0:
		return accA, ledA, false
	case len(accA)+len(ledA) == 0:
		return slices.Clone(accB), slices.Clone(ledB), false
	}
	for _, l := range ledA {
		if slices.Contains(ledB, l) {
			leds = append(leds, l)
		}
	}
	for _, acc := range slices.Concat(accA, accB) {
		if !slices.Contains(accounts, acc) && listed(accA, ledA, acc, ledgers[acc]) && listed(accB, ledB, acc, ledgers[acc]) {
			accounts = append(accounts, acc)
		}
	}
	return accounts, leds, len(accounts)+len(leds) == 0
}

func minAmount(a, b *domain.Amount) *domain.Amount {
	if a == nil || b != nil && b.Cmp(*a) < 0 {
		return b
	}
	return a
}

func minCount(a, b *int64) *int64 {
	if a == nil || b != nil && *b < *a {
		return b
	}
	return a
}

// budgets lists every limited window on the path with what is used and what is left.
func budgets(path []node, usage map[usageKey]usageValue, now time.Time) []domain.BudgetWindow {
	out := []domain.BudgetWindow{}
	for _, n := range path {
		if n.Policy == nil {
			continue
		}
		for _, r := range n.Policy.Document.Rules {
			counts := map[string]*int64{windowHour: r.MaxTransfersPerHour, windowDay: r.MaxTransfersPerDay}
			for _, w := range amountWindows(&r) {
				if w.limit == nil && counts[w.kind] == nil {
					continue
				}
				u := usage[usageKey{n.Principal.ID, r.Asset, w.kind}]
				b := domain.BudgetWindow{
					PrincipalID: n.Principal.ID, Asset: r.Asset, Window: w.kind, Limit: w.limit, Used: u.Used,
					TransferLimit: counts[w.kind], TransfersUsed: u.Transfers, ResetsAt: resetsAt(w.kind, now),
				}
				if w.limit != nil {
					left := remaining(*w.limit, u.Used)
					b.Remaining = &left
				}
				out = append(out, b)
			}
		}
	}
	return out
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }
