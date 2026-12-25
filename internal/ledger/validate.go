package ledger

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

const (
	maxLegs          = 100
	maxBatch         = 500
	maxMetadataBytes = 16 << 10
	maxName          = 200
	maxCode          = 100
	maxReference     = 200
	maxDescription   = 1000
	maxRationale     = 4000
	maxIntentID      = 200
	maxScale         = 18

	// clockSkew tolerates an effective_at taken from a slightly fast client clock.
	clockSkew = time.Minute
	// maxAhead keeps scheduled times inside the range every JSON client can represent.
	maxAhead = 10 * 366 * 24 * time.Hour
)

var assetCode = regexp.MustCompile(`^[A-Z][A-Z0-9_.]{1,23}$`)

func checkText(field, value string, minLen, maxLen int) error {
	switch n := utf8.RuneCountInString(value); {
	case n < minLen:
		return domain.Invalid("%s is required", field)
	case n > maxLen:
		return domain.Invalid("%s has %d characters; the limit is %d", field, n, maxLen)
	}
	return nil
}

func checkAsset(code string) error {
	if !assetCode.MatchString(code) {
		return domain.Invalid("asset %q must be 2 to 24 characters: A-Z first, then A-Z, 0-9, _ or .", code)
	}
	return nil
}

func checkAccountCode(code string) error {
	if err := checkText("code", code, 0, maxCode); err != nil {
		return err
	}
	if strings.HasPrefix(code, "@") || strings.ContainsFunc(code, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return domain.Invalid("code %q must not start with @ or contain spaces", code)
	}
	return nil
}

func checkDigits(field string, a domain.Amount) error {
	if len(strings.TrimPrefix(a.String(), "-")) > domain.MaxAmountDigits {
		return domain.Invalid("%s has more than %d digits", field, domain.MaxAmountDigits)
	}
	return nil
}

func checkPositive(field string, a domain.Amount) error {
	if a.Sign() <= 0 {
		return domain.Invalid("%s must be greater than zero", field)
	}
	return checkDigits(field, a)
}

// checkMetadata returns m, or an empty object for nil, so metadata is never null.
func checkMetadata(m domain.Metadata) (domain.Metadata, error) {
	if m == nil {
		return domain.Metadata{}, nil
	}
	body, err := json.Marshal(m)
	if err != nil {
		return nil, domain.Invalid("metadata is not valid JSON")
	}
	if len(body) > maxMetadataBytes {
		return nil, domain.Invalid("metadata is %d bytes; the limit is %d", len(body), maxMetadataBytes)
	}
	return m, nil
}

func checkIntent(i *domain.Intent) (*domain.Intent, error) {
	if i.Empty() {
		return nil, nil
	}
	if err := checkText("intent.rationale", i.Rationale, 0, maxRationale); err != nil {
		return nil, err
	}
	if err := checkText("intent.task_id", i.TaskID, 0, maxIntentID); err != nil {
		return nil, err
	}
	if err := checkText("intent.trace_id", i.TraceID, 0, maxIntentID); err != nil {
		return nil, err
	}
	return i, nil
}

// normalize checks everything about a request that needs neither the database nor the clock,
// and returns it with defaults applied and the shorthand fields expanded into Legs.
func normalize(in domain.CreateTransfer) (domain.CreateTransfer, error) {
	fail := func(err error) (domain.CreateTransfer, error) { return domain.CreateTransfer{}, err }
	if err := checkText("reference", in.Reference, 1, maxReference); err != nil {
		return fail(err)
	}
	if err := checkText("description", in.Description, 0, maxDescription); err != nil {
		return fail(err)
	}
	switch in.Mode {
	case "":
		in.Mode = domain.ModePost
	case domain.ModePost, domain.ModeHold:
	default:
		return fail(domain.Invalid("mode %q must be post or hold", in.Mode))
	}

	shorthand := in.Source != "" || in.Destination != "" || in.Asset != "" || in.Amount != nil
	switch {
	case shorthand && len(in.Legs) > 0:
		return fail(domain.Invalid("use either legs or source, destination, asset and amount, not both"))
	case shorthand:
		if in.Amount == nil {
			return fail(domain.Invalid("amount is required"))
		}
		in.Legs = []domain.LegInput{{Source: in.Source, Destination: in.Destination, Asset: in.Asset, Amount: *in.Amount}}
	case len(in.Legs) == 0:
		return fail(domain.Invalid("a transfer needs at least one leg"))
	case len(in.Legs) > maxLegs:
		return fail(domain.Invalid("a transfer has at most %d legs, got %d", maxLegs, len(in.Legs)))
	}
	for i, l := range in.Legs {
		if err := checkLeg(l); err != nil {
			return fail(domain.AsError(err).With("leg", i))
		}
	}

	in.EffectiveAt, in.ExecuteAt, in.ExpiresAt = canonicalTime(in.EffectiveAt), canonicalTime(in.ExecuteAt), canonicalTime(in.ExpiresAt)
	if in.ExpiresAt != nil && in.Mode != domain.ModeHold {
		return fail(domain.Invalid("expires_at applies only to mode hold"))
	}
	if in.ExpiresAt != nil && in.ExecuteAt != nil && !in.ExpiresAt.After(*in.ExecuteAt) {
		return fail(domain.Invalid("expires_at must be after execute_at"))
	}
	if in.EffectiveAt != nil && in.EffectiveAt.Before(time.Unix(0, 0)) {
		return fail(domain.Invalid("effective_at must not be before 1970"))
	}
	var err error
	if in.Intent, err = checkIntent(in.Intent); err != nil {
		return fail(err)
	}
	if in.Metadata, err = checkMetadata(in.Metadata); err != nil {
		return fail(err)
	}
	return in, nil
}

func checkLeg(l domain.LegInput) error {
	if l.Source == "" {
		return domain.Invalid("source is required")
	}
	if l.Destination == "" {
		return domain.Invalid("destination is required")
	}
	if err := checkAsset(l.Asset); err != nil {
		return err
	}
	return checkPositive("amount", l.Amount)
}

// checkClock compares a request's times with now. It runs only for new transfers, because a
// retry that arrives after execute_at must still get the original transfer.
func checkClock(in domain.CreateTransfer, now time.Time) error {
	limit := now
	if in.ExecuteAt != nil {
		if !in.ExecuteAt.After(now) {
			return domain.Invalid("execute_at must be in the future")
		}
		if in.ExecuteAt.After(now.Add(maxAhead)) {
			return domain.Invalid("execute_at must be within 10 years")
		}
		limit = *in.ExecuteAt
	}
	if in.ExpiresAt != nil {
		if !in.ExpiresAt.After(now) {
			return domain.Invalid("expires_at must be in the future")
		}
		if in.ExpiresAt.After(now.Add(maxAhead)) {
			return domain.Invalid("expires_at must be within 10 years")
		}
	}
	if in.EffectiveAt != nil && in.EffectiveAt.After(limit.Add(clockSkew)) {
		return domain.Invalid("effective_at must not be later than the transfer itself; use execute_at to schedule it")
	}
	return nil
}

// canonicalTime matches PostgreSQL's precision, so a value read back equals the value written.
func canonicalTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	c := t.UTC().Truncate(time.Microsecond)
	return &c
}

// legAmounts spreads explicit per-leg amounts over n legs, with zero for legs not mentioned.
// It returns nil when legs is empty, which means "everything".
func legAmounts(legs []domain.LegAmount, n int) ([]domain.Amount, error) {
	if len(legs) == 0 {
		return nil, nil
	}
	out := make([]domain.Amount, n)
	for _, l := range legs {
		if l.Leg < 0 || l.Leg >= n {
			return nil, domain.Invalid("leg %d does not exist; the transfer has legs 0 to %d", l.Leg, n-1).With("leg", l.Leg)
		}
		if !out[l.Leg].IsZero() {
			return nil, domain.Invalid("leg %d is listed twice", l.Leg).With("leg", l.Leg)
		}
		if err := checkPositive("amount", l.Amount); err != nil {
			return nil, domain.AsError(err).With("leg", l.Leg)
		}
		out[l.Leg] = l.Amount
	}
	return out, nil
}
