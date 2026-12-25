package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// maxAttemptTime bounds one HTTP exchange. The lease must outlast it with room to record
	// the result, or a second worker could send the same attempt.
	maxAttemptTime = 10 * time.Second
	recordTime     = 10 * time.Second
	lease          = 60 * time.Second

	perEndpoint = 4 // attempts in flight to one endpoint
	defaultSize = 50
	maxSize     = 200
	pollEvery   = 200 * time.Millisecond
)

// SignatureHeader carries t=<unix>,v1=<hex HMAC-SHA256 of "<t>.<body>">, keyed with the whole
// secret including its whsec_ prefix.
const SignatureHeader = "LedgerForge-Signature"

func sign(secret string, at time.Time, body []byte) string {
	t := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t + "."))
	mac.Write(body)
	return "t=" + t + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

type claim struct {
	id, endpoint, url, secret string
	attempt                   int
	lease                     time.Time // next_attempt_at as set by this claim; proves ownership
	body                      message
}

type message struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	SubjectID  string          `json:"subject_id"`
	ActorID    string          `json:"actor_id"`
	OccurredAt time.Time       `json:"occurred_at"`
	Data       json.RawMessage `json:"data"`
}

// DeliverDue sends due deliveries of every workspace, at most limit at a time, and returns
// how many attempts it made. While it waits for slow endpoints it keeps serving the others,
// for up to maxAttemptTime, so the count can exceed limit. An endpoint that fails is left
// alone for the rest of the call. Safe to run on many processes at once.
func (s *Service) DeliverDue(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = defaultSize
	}
	limit = min(limit, maxSize)
	// A worker that died during the last attempt leaves a delivery with none left.
	if _, err := s.db.Pool.Exec(ctx, `UPDATE lf.webhook_deliveries SET status = 'failed', last_error = 'the last attempt was interrupted'
		WHERE status = 'pending' AND attempts >= $1 AND next_attempt_at <= now()`, maxAttempts); err != nil {
		return 0, fmt.Errorf("close interrupted deliveries: %w", err)
	}

	type result struct {
		endpoint string
		ok       bool
		err      error
	}
	results := make(chan result)
	inFlight, failed := map[string]int{}, map[string]bool{}
	running, total := 0, 0
	var failure error
	stopAt := time.Now().Add(maxAttemptTime)
	poll := time.NewTicker(pollEvery)
	defer poll.Stop()
	for {
		claimed := 0
		if running < limit && failure == nil && ctx.Err() == nil && time.Now().Before(stopAt) {
			busy := []string{}
			for id := range failed {
				busy = append(busy, id)
			}
			for id, n := range inFlight {
				if n > 0 && !failed[id] {
					busy = append(busy, id)
				}
			}
			var claims []claim
			claims, failure = s.claim(ctx, limit-running, busy)
			claimed = len(claims)
			for _, c := range claims {
				inFlight[c.endpoint]++
				running++
				total++
				go func() {
					ok, err := s.attempt(ctx, c)
					results <- result{c.endpoint, ok, err}
				}()
			}
		}
		if running == 0 {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			return total, failure
		}
		if claimed > 0 && running < limit {
			continue // more endpoints may be due behind the ones just claimed
		}
		select {
		case r := <-results:
			inFlight[r.endpoint]--
			running--
			if !r.ok {
				failed[r.endpoint] = true
			}
			if r.err != nil && failure == nil {
				failure = r.err
			}
		case <-poll.C:
		}
	}
}

// claim leases up to n due deliveries, at most perEndpoint for each endpoint, skipping busy
// ones. The lease is next_attempt_at itself: if this process dies, the delivery becomes due
// again. The outer WHERE is evaluated again on the locked row, so a row that another worker
// has just claimed no longer matches.
func (s *Service) claim(ctx context.Context, n int, busy []string) ([]claim, error) {
	var out []claim
	err := s.db.InSystem(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH due AS MATERIALIZED (
				SELECT d.id, d.endpoint_id, d.next_attempt_at FROM lf.webhook_deliveries d
				JOIN lf.webhook_endpoints w ON w.id = d.endpoint_id AND w.enabled
				WHERE d.status = 'pending' AND d.next_attempt_at <= now() AND d.attempts < $4 AND d.endpoint_id <> ALL ($2)
				ORDER BY d.next_attempt_at LIMIT 1000),
			fair AS MATERIALIZED (
				SELECT id, row_number() OVER (PARTITION BY endpoint_id ORDER BY next_attempt_at, id) AS turn, next_attempt_at FROM due),
			mine AS MATERIALIZED (
				SELECT d.id FROM lf.webhook_deliveries d
				WHERE d.id IN (SELECT id FROM fair WHERE turn <= $5 ORDER BY turn, next_attempt_at LIMIT $1)
				  AND d.status = 'pending' AND d.next_attempt_at <= now()
				FOR UPDATE SKIP LOCKED)
			UPDATE lf.webhook_deliveries d
			SET attempts = d.attempts + 1, next_attempt_at = now() + $3::bigint * interval '1 microsecond', response_status = NULL, last_error = NULL
			FROM mine, lf.webhook_endpoints w, lf.events e
			WHERE d.id = mine.id AND w.id = d.endpoint_id AND e.id = d.event_id
			RETURNING d.id, d.endpoint_id, w.url, w.secret, d.attempts, d.next_attempt_at,
				e.id, e.type, e.subject_id, e.actor_id, e.occurred_at, e.payload::text`,
			n, busy, lease.Microseconds(), maxAttempts, perEndpoint)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (claim, error) {
			var c claim
			var payload string
			err := r.Scan(&c.id, &c.endpoint, &c.url, &c.secret, &c.attempt, &c.lease,
				&c.body.ID, &c.body.Type, &c.body.SubjectID, &c.body.ActorID, &c.body.OccurredAt, &payload)
			c.body.OccurredAt, c.body.Data = c.body.OccurredAt.UTC(), json.RawMessage(payload)
			return c, err
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("claim webhook deliveries: %w", err)
	}
	return out, nil
}

// attempt sends one claimed delivery and records the result. No transaction is open while the
// request is in flight.
func (s *Service) attempt(ctx context.Context, c claim) (bool, error) {
	status, sendErr := s.send(ctx, c)

	// Record even when shutting down; otherwise the receiver gets a needless duplicate.
	rec, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTime)
	defer cancel()
	var code *int
	if status != 0 {
		code = &status
	}
	var err error
	switch {
	case sendErr == nil:
		_, err = s.db.Pool.Exec(rec, `UPDATE lf.webhook_deliveries SET status = 'delivered', response_status = $3, last_error = NULL, delivered_at = now()
			WHERE id = $1 AND next_attempt_at = $2 AND status = 'pending'`, c.id, c.lease, code)
	case ctx.Err() != nil && status == 0:
		// Our own shutdown, not the endpoint's fault: give the attempt back.
		_, err = s.db.Pool.Exec(rec, `UPDATE lf.webhook_deliveries SET attempts = attempts - 1, next_attempt_at = now()
			WHERE id = $1 AND next_attempt_at = $2 AND status = 'pending'`, c.id, c.lease)
	default:
		wait := time.Duration(0)
		if c.attempt < maxAttempts {
			wait = backoff(c.attempt, rand.Float64())
		}
		_, err = s.db.Pool.Exec(rec, `UPDATE lf.webhook_deliveries SET status = CASE WHEN attempts >= $5 THEN 'failed' ELSE 'pending' END,
				next_attempt_at = now() + $6::bigint * interval '1 microsecond', response_status = $3, last_error = $4
			WHERE id = $1 AND next_attempt_at = $2 AND status = 'pending'`, c.id, c.lease, code, sendErr.Error(), maxAttempts, wait.Microseconds())
	}
	if err != nil {
		return false, fmt.Errorf("record webhook delivery %s: %w", c.id, err)
	}
	return sendErr == nil, nil
}

// send returns the response status, if there was one, and an error unless it was 2xx. Errors
// are shown to the endpoint's owner, so they carry neither the URL nor the response body.
func (s *Service) send(ctx context.Context, c claim) (int, error) {
	body, err := json.Marshal(c.body)
	if err != nil {
		return 0, errors.New("the event payload cannot be encoded")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("the endpoint URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "LedgerForge-Webhooks/2")
	req.Header.Set(SignatureHeader, sign(c.secret, time.Now(), body))
	res, err := s.client.Do(req)
	if err != nil {
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			if wrapped.Timeout() {
				return 0, fmt.Errorf("the endpoint did not answer within %s", s.client.Timeout)
			}
			err = wrapped.Err
		}
		if errors.Is(err, errBlocked) {
			err = errBlocked
		}
		return 0, err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10)) //nolint:errcheck // lets the connection be reused
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return res.StatusCode, nil
	case res.StatusCode >= 300 && res.StatusCode < 400:
		return res.StatusCode, errRedirect
	}
	return res.StatusCode, fmt.Errorf("the endpoint answered with status %d", res.StatusCode)
}
