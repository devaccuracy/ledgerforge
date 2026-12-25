package ledger

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// formatAmount writes minor units for people and models: 3000000 at scale 2 is "30,000.00 USD".
func formatAmount(a domain.Amount, scale int, asset string) string {
	digits, negative := strings.CutPrefix(a.String(), "-")
	if missing := scale + 1 - len(digits); missing > 0 {
		digits = strings.Repeat("0", missing) + digits
	}
	whole, fraction := digits[:len(digits)-scale], digits[len(digits)-scale:]
	var out strings.Builder
	if negative {
		out.WriteByte('-')
	}
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(c)
	}
	if scale > 0 {
		out.WriteString("." + fraction)
	}
	return out.String() + " " + asset
}

func assetScale(ctx context.Context, tx pgx.Tx, workspaceID, asset string) (scale int, err error) {
	err = tx.QueryRow(ctx, `SELECT scale FROM lf.assets WHERE workspace_id = $1 AND code = $2`, workspaceID, asset).Scan(&scale)
	return scale, err
}
