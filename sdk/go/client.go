// Package ledgerforge is a client for LedgerForge, a double-entry ledger where AI agents are
// first-class actors. It has no dependencies.
//
// Reads, previews, creating and reversing transfers, and captures with a reference are retried
// after network errors, 429 and 5xx, because they cannot take effect twice. Nothing else is.
package ledgerforge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Error is a refusal from LedgerForge. Branch on Code; Details says which rule, the limit and
// what is left. Get it with errors.As. Any other error means that no usable answer arrived,
// and the request may or may not have taken effect.
type Error struct {
	Status    int            `json:"-"`
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details"`
	RequestID string         `json:"request_id"`
}

func (e *Error) Error() string { return "ledgerforge: " + e.Code + ": " + e.Message }

// PolicyRefusal reports whether a spending policy refused the request.
func (e *Error) PolicyRefusal() bool { return strings.HasPrefix(e.Code, "policy_") }

// Client works in one workspace and is safe for concurrent use. Its List methods return one
// page; its All methods iterate over every page and stop after yielding an error.
type Client struct {
	baseURL, apiKey string
	http            *http.Client
	maxRetries      int
	timeout         time.Duration
	sleep           func(context.Context, time.Duration) error

	Transfers *Transfers
	Accounts  *Accounts
	Ledgers   *Ledgers
	Agents    *Agents
	Keys      *Keys
	Policies  *Policies
	Approvals *Approvals
	Events    *Events
	Receipts  *Receipts
}

type Option func(*Client)

// WithHTTPClient sets the HTTP client. Redirects are never followed, whatever it says.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithMaxRetries sets how many extra attempts safe calls get. The default is 2.
func WithMaxRetries(n int) Option { return func(c *Client) { c.maxRetries = max(0, n) } }

// WithTimeout limits each attempt. The default is 30 seconds.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

func New(baseURL, apiKey string, options ...Option) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("ledgerforge: the base URL must be an http or https URL")
	}
	if apiKey == "" {
		return nil, errors.New("ledgerforge: an API key is required")
	}
	c := &Client{baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, http: &http.Client{}, maxRetries: 2, timeout: 30 * time.Second, sleep: sleep}
	for _, o := range options {
		o(c)
	}
	h := *c.http
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.http = &h
	c.Transfers, c.Accounts, c.Ledgers = &Transfers{c}, &Accounts{c}, &Ledgers{c}
	c.Agents, c.Keys, c.Policies = &Agents{c}, &Keys{c}, &Policies{c}
	c.Approvals, c.Events, c.Receipts = &Approvals{c}, &Events{c}, &Receipts{c}
	return c, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// send makes one call. retry marks calls other than GET that cannot take effect twice.
func (c *Client) send(ctx context.Context, method, path string, query url.Values, body, out any, retry bool) (http.Header, error) {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("ledgerforge: encode request: %w", err)
		}
	}
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	attempts := 1
	if retry || method == http.MethodGet {
		attempts += c.maxRetries
	}
	for attempt := 1; ; attempt++ {
		header, again, err := c.once(ctx, method, target, data, out)
		if err == nil {
			return header, nil
		}
		if !again || attempt == attempts || ctx.Err() != nil {
			return header, err
		}
		wait := min(8*time.Second, 250*time.Millisecond<<min(attempt-1, 10))
		wait = wait/2 + rand.N(wait/2)
		if s, convErr := strconv.Atoi(header.Get("Retry-After")); convErr == nil && s > 0 {
			wait = time.Duration(min(s, 60)) * time.Second
		}
		if c.sleep(ctx, wait) != nil {
			return header, err
		}
	}
}

func (c *Client) once(ctx context.Context, method, target string, data []byte, out any) (h http.Header, again bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(data))
	if err != nil {
		return nil, false, fmt.Errorf("ledgerforge: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, true, fmt.Errorf("ledgerforge: %w", err)
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.Header, true, fmt.Errorf("ledgerforge: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.Header, resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500, toError(resp, text)
	}
	if out != nil {
		if err := json.Unmarshal(text, out); err != nil {
			return resp.Header, true, fmt.Errorf("ledgerforge: decode response: %w", err)
		}
	}
	return resp.Header, false, nil
}

func toError(resp *http.Response, text []byte) *Error {
	var body struct{ Error Error }
	if json.Unmarshal(text, &body) != nil || body.Error.Code == "" { // a proxy answered instead
		body.Error = Error{Code: "invalid_request", Message: fmt.Sprintf("unexpected response with status %d", resp.StatusCode)}
		if resp.StatusCode >= 500 {
			body.Error.Code = "unavailable"
		}
	}
	e := body.Error
	e.Status = resp.StatusCode
	if e.RequestID == "" {
		e.RequestID = resp.Header.Get("X-Request-Id")
	}
	return &e
}

func path(parts ...string) string {
	out := "/v2"
	for _, p := range parts {
		out += "/" + url.PathEscape(p)
	}
	return out
}

func get[T any](ctx context.Context, c *Client, path string, query url.Values) (T, error) {
	return call[T](ctx, c, http.MethodGet, path, query, nil)
}

func post[T any](ctx context.Context, c *Client, path string, body any) (T, error) {
	return call[T](ctx, c, http.MethodPost, path, nil, body)
}

func call[T any](ctx context.Context, c *Client, method, path string, query url.Values, body any) (T, error) {
	var out T
	_, err := c.send(ctx, method, path, query, body, &out, false)
	return out, err
}

func all[T any](ctx context.Context, c *Client, path string, query url.Values) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		for {
			page, err := get[Page[T]](ctx, c, path, q)
			if err != nil {
				yield(*new(T), err)
				return
			}
			for _, v := range page.Data {
				if !yield(v, nil) {
					return
				}
			}
			if page.NextCursor == "" {
				return
			}
			q.Set("cursor", page.NextCursor)
		}
	}
}

// query builds parameters from name and value pairs, leaving out empty values.
func (p ListParams) query(pairs ...string) url.Values {
	q := url.Values{}
	if p.Limit != 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	for i, pairs := 0, append(pairs, "cursor", p.Cursor); i < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	return q
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// Me returns who the key belongs to, its effective policy and remaining budgets.
func (c *Client) Me(ctx context.Context) (Me, error) { return get[Me](ctx, c, "/v2/me", nil) }
