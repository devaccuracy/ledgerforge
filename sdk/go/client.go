// Package ledgerforge is a client for LedgerForge, a double-entry ledger where AI agents are
// first-class actors. It has no dependencies.
//
// Reads, previews, creating and reversing transfers, and captures with a reference are retried
// after network errors, 429 and 5xx, because they cannot take effect twice. Nothing else is.
//
// An error can hide a payment that went through. If [OutcomeUnknown] reports true, repeat the
// call with the same reference, or look the reference up, before paying again.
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
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Error is an error answer from LedgerForge. Branch on Code; Details says which rule, the limit
// and what is left. Get it with errors.As. Look at OutcomeUnknown first: when it is true, this is
// only the last answer, and an earlier attempt or this one may have taken effect.
type Error struct {
	Status    int            `json:"-"`
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details"`
	RequestID string         `json:"request_id"`
	// OutcomeUnknown means that the call was a write that may have happened. Repeat it with the
	// same reference; never pay again under a new one.
	OutcomeUnknown bool `json:"-"`

	advice string
}

func (e *Error) Error() string { return "ledgerforge: " + e.Code + ": " + e.Message + e.advice }

// PolicyRefusal reports whether a spending policy refused the request and nothing moved.
func (e *Error) PolicyRefusal() bool {
	return !e.OutcomeUnknown && strings.HasPrefix(e.Code, "policy_")
}

// ConnectionError means that no usable answer arrived. OutcomeUnknown is as in Error; it is
// false for reads, and if nothing was sent.
type ConnectionError struct {
	Err            error
	OutcomeUnknown bool

	advice string
}

func (e *ConnectionError) Error() string {
	return "ledgerforge: no usable answer: " + e.Err.Error() + e.advice
}
func (e *ConnectionError) Unwrap() error { return e.Err }

// OutcomeUnknown reports whether err comes from a write that may have taken effect in spite of
// the error. Repeat the call with the same reference, or look the reference up, before paying
// again.
func OutcomeUnknown(err error) bool {
	var answer *Error
	var connection *ConnectionError
	return errors.As(err, &answer) && answer.OutcomeUnknown || errors.As(err, &connection) && connection.OutcomeUnknown
}

// Client works in one workspace and is safe for concurrent use. Its List methods return one
// page; its All methods iterate over every page and stop after yielding an error.
type Client struct {
	baseURL    string
	authorize  func(http.Header) // a function, so that printing the client cannot show the key
	http       *http.Client
	maxRetries int
	timeout    time.Duration
	insecure   bool
	sleep      func(context.Context, time.Duration) error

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
func WithMaxRetries(n int) Option { return func(c *Client) { c.maxRetries = n } }

// WithTimeout limits each attempt. The default is 30 seconds.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

// WithInsecureHTTP allows http to hosts other than this machine. It sends the key and payments
// unencrypted, so use it only on networks you trust.
func WithInsecureHTTP() Option { return func(c *Client) { c.insecure = true } }

// New needs an https base URL, except for this machine or with WithInsecureHTTP.
func New(baseURL, apiKey string, options ...Option) (*Client, error) {
	c := &Client{http: &http.Client{}, maxRetries: 2, timeout: 30 * time.Second, sleep: sleep}
	for _, o := range options {
		o(c)
	}
	switch {
	case c.http == nil:
		return nil, errors.New("ledgerforge: the HTTP client is nil")
	case c.maxRetries < 0:
		return nil, errors.New("ledgerforge: the number of retries is negative")
	case c.timeout <= 0:
		return nil, errors.New("ledgerforge: the timeout must be positive")
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(baseURL, "?#") {
		return nil, errors.New("ledgerforge: the base URL must be an https URL without credentials, query or fragment")
	}
	local := strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme == "http" && !local && !c.insecure {
		return nil, errors.New("ledgerforge: the base URL must use https, because http would send the API key unencrypted; WithInsecureHTTP permits it")
	}
	c.baseURL = strings.TrimRight(baseURL, "/")
	if apiKey == "" || strings.ContainsFunc(apiKey, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, errors.New("ledgerforge: the API key is empty or has characters that a key cannot have")
	}
	c.authorize = func(h http.Header) { h.Set("Authorization", "Bearer "+apiKey) }
	h := *c.http
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.http = &h
	c.Transfers, c.Accounts, c.Ledgers = &Transfers{c}, &Accounts{c}, &Ledgers{c}
	c.Agents, c.Keys, c.Policies = &Agents{c}, &Keys{c}, &Policies{c}
	c.Approvals, c.Events, c.Receipts = &Approvals{c}, &Events{c}, &Receipts{c}
	return c, nil
}

// String and GoString leave out the API key.
func (c Client) String() string   { return "ledgerforge.Client(" + c.baseURL + ")" }
func (c Client) GoString() string { return c.String() }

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

// repeat says whether, and why, a call cannot take effect twice.
type repeat int

const (
	never    repeat = iota
	read            // changes nothing
	transfer        // has a reference, which can be looked up
	capture         // has a reference
)

func (r repeat) advice() string {
	switch r {
	case transfer:
		return ". The transfer may have been made: repeat the call with the same reference, or look the reference up, before paying again."
	case capture:
		return ". The capture may have been made: repeat the call with the same reference."
	}
	return ". The call may have taken effect: check the current state before repeating it."
}

// send makes one call, and repeats it if rep allows that. want is a field that every real answer
// has, or "" if the answer has no body.
func (c *Client) send(ctx context.Context, method, path string, query url.Values, body, out any, rep repeat, want string) (http.Header, error) {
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
	if _, err := http.NewRequest(method, target, nil); err != nil {
		return nil, fmt.Errorf("ledgerforge: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, &ConnectionError{Err: fmt.Errorf("nothing was sent: %w", err)}
	}
	attempts := 1
	if rep != never {
		attempts += c.maxRetries
	}
	unknown := false // whether any attempt of a write may have taken effect
	for attempt := 1; ; attempt++ {
		header, err := c.once(ctx, method, target, data, out, want)
		if err == nil {
			return header, nil
		}
		again := true
		var answer *Error
		if errors.As(err, &answer) {
			unknown = unknown || rep != read && (answer.Status >= 500 || answer.foreign())
			if answer.OutcomeUnknown = unknown; unknown {
				answer.advice = rep.advice()
			}
			again = answer.Status == http.StatusTooManyRequests || answer.Status >= 500
		} else {
			lost := &ConnectionError{Err: err}
			if unknown = rep != read; unknown {
				lost.OutcomeUnknown, lost.advice = true, rep.advice()
			}
			err = lost
		}
		if !again || attempt == attempts || ctx.Err() != nil {
			return header, err
		}
		wait := min(8*time.Second, 250*time.Millisecond<<min(attempt-1, 10))
		wait = wait/2 + rand.N(wait/2)
		if s, convErr := strconv.Atoi(header.Get("Retry-After")); convErr == nil && s > 0 {
			wait = time.Duration(min(s, 60)) * time.Second
		}
		if end, ok := ctx.Deadline(); ok && time.Until(end) <= wait || c.sleep(ctx, wait) != nil {
			return header, err
		}
	}
}

func (c *Client) once(ctx context.Context, method, target string, data []byte, out any, want string) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	c.authorize(req.Header)
	req.Header.Set("Accept", "application/json")
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.Header, toError(resp, text)
	}
	if err != nil {
		return resp.Header, fmt.Errorf("read the answer: %w", err)
	}
	if want == "" {
		if resp.StatusCode != http.StatusNoContent {
			return resp.Header, fmt.Errorf("the answer with status %d is not from LedgerForge", resp.StatusCode)
		}
		return resp.Header, nil
	}
	if !hasField(text, want) {
		return resp.Header, fmt.Errorf("the answer with status %d is not from LedgerForge", resp.StatusCode)
	}
	if err := json.Unmarshal(text, out); err != nil {
		return resp.Header, fmt.Errorf("decode the answer: %w", err)
	}
	return resp.Header, nil
}

// hasField reports whether an answer is what the call returns, and not a proxy's page.
func hasField(text []byte, want string) bool {
	var fields map[string]any
	if json.Unmarshal(text, &fields) != nil {
		return false
	}
	switch v := fields[want].(type) {
	case string:
		return v != "" && want != "data" && want != "would_succeed"
	case []any:
		return want == "data"
	case bool:
		return want == "would_succeed"
	}
	return false
}

// foreign reports whether something else than LedgerForge, such as a proxy, answered.
func (e *Error) foreign() bool { return e.Details == nil }

func toError(resp *http.Response, text []byte) *Error {
	var body struct{ Error Error }
	if json.Unmarshal(text, &body) != nil || body.Error.Code == "" || body.Error.Message == "" {
		body.Error = Error{Code: "invalid_request", Message: fmt.Sprintf("unexpected response with status %d", resp.StatusCode)}
		if resp.StatusCode >= 500 {
			body.Error.Code = "unavailable"
		}
	} else if body.Error.Details == nil {
		body.Error.Details = map[string]any{}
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
	return getWith[T](ctx, c, path, query, "id")
}

func getWith[T any](ctx context.Context, c *Client, path string, query url.Values, want string) (T, error) {
	return call[T](ctx, c, http.MethodGet, path, query, nil, read, want)
}

func getPage[T any](ctx context.Context, c *Client, path string, query url.Values) (Page[T], error) {
	return getWith[Page[T]](ctx, c, path, query, "data")
}

func post[T any](ctx context.Context, c *Client, path string, body any) (T, error) {
	return call[T](ctx, c, http.MethodPost, path, nil, body, never, "id")
}

func call[T any](ctx context.Context, c *Client, method, path string, query url.Values, body any, rep repeat, want string) (T, error) {
	var out T
	_, err := c.send(ctx, method, path, query, body, &out, rep, want)
	return out, err
}

func all[T any](ctx context.Context, c *Client, path string, query url.Values) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		seen := map[string]bool{q.Get("cursor"): true}
		for {
			page, err := getPage[T](ctx, c, path, q)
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
			if seen[page.NextCursor] {
				yield(*new(T), fmt.Errorf("ledgerforge: GET %s: the server repeated a cursor", path))
				return
			}
			seen[page.NextCursor] = true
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
func (c *Client) Me(ctx context.Context) (Me, error) {
	return getWith[Me](ctx, c, "/v2/me", nil, "workspace_id")
}
