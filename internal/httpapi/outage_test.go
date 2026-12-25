package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/servicetest"
)

// stuck is a ledger whose database never answers.
type stuck struct {
	*servicetest.Fake
	deadline time.Duration
}

func (s *stuck) wait(ctx context.Context) error {
	if d, ok := ctx.Deadline(); ok {
		s.deadline = time.Until(d)
	}
	<-ctx.Done()
	return fmt.Errorf("query: %w", ctx.Err())
}

func (s *stuck) ListLedgers(ctx context.Context, _ domain.Actor, _ domain.ListOptions) (domain.Page[domain.Ledger], error) {
	return domain.Page[domain.Ledger]{}, s.wait(ctx)
}

func (s *stuck) Verify(ctx context.Context, _ domain.Actor, _ []domain.Checkpoint) (domain.AuditReport, error) {
	d, _ := ctx.Deadline()
	s.deadline = time.Until(d)
	return domain.AuditReport{}, nil
}

func TestRequestsHaveADeadline(t *testing.T) {
	var s *stuck
	f := setup(t, func(o *Options) {
		s = &stuck{Fake: o.Ledger.(*servicetest.Fake)}
		o.Ledger, o.Audit, o.Timeout = s, s, 30*time.Millisecond
		o.Ready = s.wait
	})
	w := f.do("GET", "/v2/ledgers", "all", "")
	f.wantError(w, 503, domain.CodeUnavailable)
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	f.do("POST", "/v2/audit/verify", "all", "")
	if s.deadline < time.Minute || s.deadline > 5*time.Minute {
		t.Errorf("verification has %v", s.deadline)
	}
	w = f.do("GET", "/readyz", "", "")
	f.wantError(w, 503, domain.CodeUnavailable)
	if s.deadline > 3*time.Second || w.Header().Get("Retry-After") == "" {
		t.Errorf("readiness has %v, Retry-After %q", s.deadline, w.Header().Get("Retry-After"))
	}
}

func TestDatabaseOutages(t *testing.T) {
	unclear := map[string]error{
		"deadline":     context.DeadlineExceeded,
		"broken pipe":  &net.OpError{Op: "write", Err: errors.New("broken pipe")},
		"cut off":      fmt.Errorf("commit: %w", io.ErrUnexpectedEOF),
		"shutdown":     &pgconn.PgError{Code: "57P01"},
		"idle session": &pgconn.PgError{Code: "25P03"},
	}
	_, refused := pgconn.Connect(context.Background(), "postgres://x@127.0.0.1:1/x")
	unchanged := map[string]error{
		"refused":              refused,
		"lock timeout":         &pgconn.PgError{Code: "55P03"},
		"too many connections": &pgconn.PgError{Code: "53300"},
	}
	transfer := `{"reference":"secret-ref"}`
	for name, err := range unclear {
		for _, wrapped := range []error{err, domain.Internal(err)} {
			f := setup(t)
			for _, method := range []string{"CreateTransfer", "CreateLedger", "ListLedgers", "PreviewTransfer"} {
				f.fake.Errors[method] = wrapped
			}
			w := f.do("POST", "/v2/transfers", "all", transfer)
			e := f.wantError(w, 503, domain.CodeUnavailable)
			if !strings.Contains(e.Error.Message, "not known") || !strings.Contains(e.Error.Message, "same reference") || w.Header().Get("Retry-After") == "" {
				t.Errorf("%s: %s", name, e.Error.Message)
			}
			// Without a reference, repeating is not safe, and the message must not claim it.
			e = f.wantError(f.do("POST", "/v2/ledgers", "all", `{"name":"x"}`), 503, domain.CodeUnavailable)
			if !strings.Contains(e.Error.Message, "not known") || strings.Contains(e.Error.Message, "reference") {
				t.Errorf("%s, no reference: %s", name, e.Error.Message)
			}
			for _, r := range []string{"GET /v2/ledgers", "POST /v2/transfers/preview"} {
				method, path, _ := strings.Cut(r, " ")
				body := ""
				if method == "POST" {
					body = transfer
				}
				e = f.wantError(f.do(method, path, "all", body), 503, domain.CodeUnavailable)
				if strings.Contains(e.Error.Message, "not known") {
					t.Errorf("%s, %s: %s", name, r, e.Error.Message)
				}
			}
		}
	}
	for name, err := range unchanged {
		f := setup(t)
		f.fake.Errors["CreateTransfer"] = err
		e := f.wantError(f.do("POST", "/v2/transfers", "all", transfer), 503, domain.CodeUnavailable)
		if !strings.Contains(e.Error.Message, "nothing was changed") {
			t.Errorf("%s: %s", name, e.Error.Message)
		}
	}
	f := setup(t)
	f.fake.Errors["CreateTransfer"] = &pgconn.PgError{Code: "23514"}
	f.wantError(f.do("POST", "/v2/transfers", "all", transfer), 500, domain.CodeInternal)
}
