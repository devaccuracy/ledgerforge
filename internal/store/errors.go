package store

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// ClientError translates the database errors that any request can meet and leaves every other
// error as it is: contention that outlasted every retry, and text PostgreSQL cannot store.
func ClientError(err error) error {
	if IsRetryable(err) {
		busy := domain.E(http.StatusServiceUnavailable, domain.CodeUnavailable,
			"the ledger is busy and nothing was changed; it is safe to repeat the request, with the same reference if it has one")
		return fmt.Errorf("%w: %w", busy, err)
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (pg.Code == "22021" || pg.Code == "22P05") {
		return domain.Invalid("text must be valid UTF-8 without NUL characters")
	}
	return err
}
