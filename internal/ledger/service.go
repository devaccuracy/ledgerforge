// Package ledger is the money core: accounts, transfers, holds and reversals. Every balance
// change happens in one PostgreSQL transaction that also writes the entries explaining it.
package ledger

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
)

type Service struct {
	// Logger receives background failures. The default is slog.Default.
	Logger *slog.Logger

	db       *store.DB
	admitter domain.Admitter
}

var (
	_ domain.LedgerService = (*Service)(nil)
	_ domain.Settler       = (*Service)(nil)
)

func New(db *store.DB, admitter domain.Admitter) *Service {
	return &Service{Logger: slog.Default(), db: db, admitter: admitter}
}

func (s *Service) write(ctx context.Context, workspaceID string, fn func(pgx.Tx) error) error {
	return clientError(s.db.InWorkspace(ctx, workspaceID, fn))
}

func (s *Service) read(ctx context.Context, workspaceID string, fn func(pgx.Tx) error) error {
	return clientError(s.db.ReadWorkspace(ctx, workspaceID, fn))
}

// clientError translates the database errors any request can meet: text PostgreSQL cannot store
// (NUL characters, invalid UTF-8), and contention that outlasted every retry.
func clientError(err error) error {
	if store.IsRetryable(err) {
		busy := domain.E(http.StatusServiceUnavailable, domain.CodeUnavailable,
			"the ledger is busy and nothing was changed; it is safe to repeat the request with the same reference")
		return fmt.Errorf("%w: %w", busy, err)
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (pg.Code == "22021" || pg.Code == "22P05") {
		return domain.Invalid("text must be valid UTF-8 without NUL characters")
	}
	return err
}

// queue is a transaction whose Exec calls wait for flush, which sends them all in one round
// trip. Passing it to store.Append journals events in the same round trip as the change.
type queue struct {
	pgx.Tx
	batch pgx.Batch
}

func (q *queue) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.batch.Queue(sql, args...)
	return pgconn.CommandTag{}, nil
}

func (q *queue) add(sql string, args ...any) { q.batch.Queue(sql, args...) }

func (q *queue) flush(ctx context.Context) error {
	if q.batch.Len() == 0 {
		return nil
	}
	batch := q.batch
	q.batch = pgx.Batch{}
	return q.Tx.SendBatch(ctx, &batch).Close()
}

// refusal is a policy denial together with the request it refused, so that the denial can be
// recorded once the transfer's transaction has rolled back.
type refusal struct {
	request domain.AdmissionRequest
	denial  *domain.Error
}

func (r *refusal) Error() string { return r.denial.Error() }
func (r *refusal) Unwrap() error { return r.denial }

// refuse marks err as a refusal when it is a policy decision, and returns it unchanged otherwise.
func refuse(req domain.AdmissionRequest, err error) error {
	var e *domain.Error
	if errors.As(err, &e) && strings.HasPrefix(string(e.Code), "policy_") {
		return &refusal{request: req, denial: e}
	}
	return err
}

// recordRefusal records a refusal, if err is one, and returns the error for the caller.
func (s *Service) recordRefusal(ctx context.Context, err error) error {
	var r *refusal
	if !errors.As(err, &r) {
		return err
	}
	// A caller must not be able to avoid the record by hanging up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.admitter.RecordDenial(ctx, r.request, r.denial); err != nil {
		return err
	}
	return r.denial
}

// atIndex names the failing item of a batch. A negative index means there is no batch.
func atIndex(err error, index int) error {
	if index < 0 || err == nil {
		return err
	}
	var r *refusal
	if errors.As(err, &r) {
		return &refusal{request: r.request, denial: r.denial.With("index", index)}
	}
	var e *domain.Error
	if errors.As(err, &e) {
		return e.With("index", index)
	}
	return err
}

// isClientError reports an error caused by the request or the state, not by a malfunction.
func isClientError(err error) bool {
	var e *domain.Error
	return errors.As(err, &e) && e.Status < http.StatusInternalServerError
}
