package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

// ClientError translates the database errors that any request can meet and leaves every other
// error as it is: contention that outlasted every retry, a
// lock that stayed taken, and text PostgreSQL cannot store.
func ClientError(err error) error {
	var pg *pgconn.PgError
	isPg := errors.As(err, &pg)
	if IsRetryable(err) || isPg && pg.Code == "55P03" {
		busy := domain.E(http.StatusServiceUnavailable, domain.CodeUnavailable,
			"the ledger is busy and nothing was changed; it is safe to repeat the request, with the same reference if it has one")
		return fmt.Errorf("%w: %w", busy, err)
	}
	if isPg && (pg.Code == "22021" || pg.Code == "22P05") {
		return domain.Invalid("text must be valid UTF-8 without NUL characters")
	}
	return err
}

// Effect says what a request may have done when the database stops answering in the middle.
type Effect int

const (
	Reads      Effect = iota
	Writes            // repeating it may do it twice
	WritesOnce        // it carries a reference, so repeating it cannot
)

// Unavailable turns a failure to reach the database, or to get an answer in time, into a 503
// that says whether the request may be repeated. It returns nil for every other error.
func Unavailable(err error, effect Effect) *domain.Error {
	unchanged, ok := outage(err)
	if !ok {
		return nil
	}
	message := "the database did not answer in time; it is safe to repeat the request"
	switch {
	case effect == Reads:
	case unchanged:
		message = "the database is not available and nothing was changed; it is safe to repeat the request"
	case effect == WritesOnce:
		message = "the database stopped answering, so it is not known whether this took effect; repeating it with the same reference is safe and cannot take effect twice"
	default:
		message = "the database stopped answering, so it is not known whether this took effect; read the current state before you repeat it"
	}
	e := domain.E(http.StatusServiceUnavailable, domain.CodeUnavailable, "%s", message)
	return e.With("retry_after_seconds", RetryAfter)
}

// RetryAfter is how many seconds a client should wait while the database is unavailable.
const RetryAfter = 2

// outage reports whether err comes from an unreachable, overloaded or silent database.
// unchanged is true only if the transaction certainly did not commit.
func outage(err error) (unchanged, ok bool) {
	if err == nil {
		return false, false
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "55P03", "53300", "57P03": // lock timeout, too many connections, starting up
			return true, true
		case "57P01", "57P02", "57P05", "57014", "25P03", "25P04": // shut down, timed out or cancelled
			return false, true
		}
		return false, strings.HasPrefix(pg.Code, "08")
	}
	var connect *pgconn.ConnectError
	if errors.As(err, &connect) || pgconn.SafeToRetry(err) {
		return true, true
	}
	var network net.Error
	return false, errors.As(err, &network) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}
