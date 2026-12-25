package policy

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// scales maps an asset to its number of decimal places. Messages are read by people and models,
// who would take "3000000 USD" for three million dollars; details keep exact minor units.
type scales map[string]int

// money writes an amount for a reader: 3000000 with scale 2 is "30,000.00 USD".
func (s scales) money(amount domain.Amount, asset string) string {
	scale, known := s[asset]
	digits, negative := strings.CutPrefix(amount.String(), "-")
	fraction := ""
	if known && scale > 0 {
		if missing := scale + 1 - len(digits); missing > 0 {
			digits = strings.Repeat("0", missing) + digits
		}
		digits, fraction = digits[:len(digits)-scale], "."+digits[len(digits)-scale:]
	}
	var b strings.Builder
	if negative {
		b.WriteByte('-')
	}
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	b.WriteString(fraction)
	if !known {
		b.WriteString(" minor units of")
	}
	return b.String() + " " + asset
}

func loadScales(ctx context.Context, q domain.Querier, ws string, assets []string) (scales, error) {
	out := scales{}
	rows, err := q.Query(ctx, `SELECT code, scale FROM lf.assets WHERE workspace_id = $1 AND code = ANY($2)`, ws, assets)
	if err != nil {
		return nil, err
	}
	var code string
	var scale int
	_, err = pgx.ForEachRow(rows, []any{&code, &scale}, func() error {
		out[code] = scale
		return nil
	})
	return out, err
}

// label names a principal in a message. Details carry its ID.
func label(p domain.Principal) string {
	if p.Name == "" {
		return p.ID
	}
	return p.Name
}

// setterLabel names whoever set a freeze or halt. path is empty for an operator.
func setterLabel(path []node) string {
	if len(path) == 0 {
		return "an operator"
	}
	return label(path[len(path)-1].Principal)
}
