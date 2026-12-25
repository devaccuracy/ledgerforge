package ledgerforge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type reply struct {
	status int // 0 drops the connection
	body   string
	header map[string]string
}

type stub struct {
	*Client
	mu       sync.Mutex
	requests []string // "METHOD /path body"
	replies  []reply
	waits    []time.Duration
}

func newStub(t *testing.T) *stub {
	t.Helper()
	s := &stub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer lfk_x" {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		s.requests = append(s.requests, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
		next := reply{200, `{"id":"x","principal_id":"x","workspace_id":"x","balance":"0","would_succeed":true,"data":[],"next_cursor":""}`, nil}
		if len(s.replies) > 0 {
			next, s.replies = s.replies[0], s.replies[1:]
		}
		if next.status == 0 {
			panic(http.ErrAbortHandler)
		}
		for k, v := range next.header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL+"/", "lfk_x")
	if err != nil {
		t.Fatal(err)
	}
	c.sleep = func(_ context.Context, d time.Duration) error { s.waits = append(s.waits, d); return nil }
	s.Client = c
	return s
}

// reset forgets past requests and sets the next replies; got returns the requests since then.
func (s *stub) reset(replies ...reply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests, s.replies = nil, replies
}

func (s *stub) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func refusal(status int, code string) reply {
	return reply{status, `{"error":{"code":"` + code + `","message":"no","details":{"remaining":"300"},"request_id":"req_1"}}`, nil}
}

func ptr[T any](v T) *T { return &v }

func TestEveryMethodCallsItsEndpoint(t *testing.T) {
	s, ctx := newStub(t), context.Background()
	pay := CreateTransfer{Reference: "r", Source: "@a", Destination: "@b", Asset: "USD", Amount: "1250"}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := map[string]func() error{
		`GET /v2/me`: func() error { _, err := s.Me(ctx); return err },
		`POST /v2/transfers {"reference":"r","source":"@a","destination":"@b","asset":"USD","amount":"1250"}`:               func() error { _, err := s.Transfers.Create(ctx, pay); return err },
		`POST /v2/transfers {"reference":"r","mode":"hold","source":"@a","destination":"@b","asset":"USD","amount":"1250"}`: func() error { _, err := s.Transfers.Hold(ctx, pay); return err },
		`POST /v2/transfers/preview {"reference":"r"}`:                                                                      func() error { _, err := s.Transfers.Preview(ctx, CreateTransfer{Reference: "r"}); return err },
		`POST /v2/transfers/t1/capture {"reference":"c","legs":[{"leg":0,"amount":"5"}],"keep_open":true}`: func() error {
			_, err := s.Transfers.Capture(ctx, "t1", CaptureTransfer{Reference: "c", Legs: []LegAmount{{0, "5"}}, KeepOpen: true})
			return err
		},
		`POST /v2/transfers/t1/release`: func() error { _, err := s.Transfers.Release(ctx, "t1"); return err },
		`POST /v2/transfers/t1/reverse {"reference":"x"}`: func() error {
			_, err := s.Transfers.Reverse(ctx, "t1", ReverseTransfer{Reference: "x"})
			return err
		},
		`GET /v2/transfers/t1`:            func() error { _, err := s.Transfers.Get(ctx, "t1"); return err },
		`GET /v2/transfers/ref:a%2Fb%3Fc`: func() error { _, err := s.Transfers.GetByReference(ctx, "a/b?c"); return err },
		`GET /v2/transfers?limit=5&since=2026-01-01T00%3A00%3A00Z&status=held`: func() error {
			_, err := s.Transfers.List(ctx, TransferFilter{ListParams: ListParams{Limit: 5}, Status: StatusHeld, Since: at})
			return err
		},
		`POST /v2/accounts {"ledger_id":"l","asset":"USD","name":"n"}`: func() error {
			_, err := s.Accounts.Create(ctx, CreateAccount{LedgerID: "l", Asset: "USD", Name: "n"})
			return err
		},
		`GET /v2/accounts/@cash`: func() error { _, err := s.Accounts.Get(ctx, "@cash"); return err },
		`PATCH /v2/accounts/a1 {"status":"frozen"}`: func() error {
			_, err := s.Accounts.Update(ctx, "a1", UpdateAccount{Status: ptr("frozen")})
			return err
		},
		`GET /v2/accounts/a1/balances`:                             func() error { _, err := s.Accounts.Balances(ctx, "a1"); return err },
		`GET /v2/accounts/a1/balances?at=2026-01-01T00%3A00%3A00Z`: func() error { _, err := s.Accounts.BalancesAt(ctx, "a1", at); return err },
		`GET /v2/accounts?search=x+y`:                              func() error { _, err := s.Accounts.List(ctx, AccountFilter{Search: "x y"}); return err },
		`GET /v2/accounts/a1/entries`:                              func() error { _, err := s.Accounts.ListEntries(ctx, "a1", ListParams{}); return err },
		`POST /v2/ledgers {"name":"n"}`:                            func() error { _, err := s.Ledgers.Create(ctx, CreateLedger{Name: "n"}); return err },
		`GET /v2/ledgers/l1`:                                       func() error { _, err := s.Ledgers.Get(ctx, "l1"); return err },
		`GET /v2/ledgers`:                                          func() error { _, err := s.Ledgers.List(ctx, ListParams{}); return err },
		`POST /v2/agents {"name":"n"}`:                             func() error { _, err := s.Agents.Create(ctx, CreateAgent{Name: "n"}); return err },
		`GET /v2/agents/p1`:                                        func() error { _, err := s.Agents.Get(ctx, "p1"); return err },
		`GET /v2/agents?kind=agent`:                                func() error { _, err := s.Agents.List(ctx, AgentFilter{Kind: "agent"}); return err },
		`POST /v2/agents/p1/freeze {"reason":"odd"}`:               func() error { _, err := s.Agents.Freeze(ctx, "p1", "odd"); return err },
		`POST /v2/agents/p1/unfreeze`:                              func() error { _, err := s.Agents.Unfreeze(ctx, "p1"); return err },
		`POST /v2/agents/p1/revoke`:                                func() error { _, err := s.Agents.Revoke(ctx, "p1"); return err },
		`POST /v2/agents/p1/keys {"name":"k"}`:                     func() error { _, err := s.Keys.Create(ctx, "p1", CreateKey{Name: "k"}); return err },
		`GET /v2/agents/p1/keys`:                                   func() error { _, err := s.Keys.List(ctx, "p1"); return err },
		`DELETE /v2/keys/k1`:                                       func() error { _, err := s.Keys.Revoke(ctx, "k1"); return err },
		`GET /v2/agents/p1/policy`:                                 func() error { _, err := s.Policies.Get(ctx, "p1"); return err },
		`PUT /v2/agents/p1/policy {"rules":[]}`:                    func() error { _, err := s.Policies.Put(ctx, "p1", PolicyDocument{}); return err },
		`DELETE /v2/agents/p1/policy`:                              func() error { s.reset(reply{204, "", nil}); return s.Policies.Delete(ctx, "p1") },
		`PUT /v2/agents/p1/policy {"rules":[],"expected_version":0}`: func() error {
			_, err := s.Policies.PutVersion(ctx, "p1", PutPolicy{ExpectedVersion: new(int64)})
			return err
		},
		`DELETE /v2/agents/p1/policy?expected_version=0`: func() error { s.reset(reply{204, "", nil}); return s.Policies.DeleteVersion(ctx, "p1", 0) },
		`GET /v2/agents/p1/effective-policy`:             func() error { _, err := s.Policies.Effective(ctx, "p1"); return err },
		`GET /v2/approvals/x1`:                           func() error { _, err := s.Approvals.Get(ctx, "x1"); return err },
		`GET /v2/approvals?requested_by=p1&status=pending`: func() error {
			_, err := s.Approvals.List(ctx, ApprovalFilter{Status: "pending", RequestedBy: "p1"})
			return err
		},
		`POST /v2/approvals/x1/approve {"reason":"ok"}`: func() error { _, err := s.Approvals.Approve(ctx, "x1", "ok"); return err },
		`POST /v2/approvals/x1/reject {"reason":""}`:    func() error { _, err := s.Approvals.Reject(ctx, "x1", ""); return err },
		`GET /v2/events?type=transfer.%2A`:              func() error { _, err := s.Events.List(ctx, EventFilter{Type: "transfer.*"}); return err },
		`GET /v2/transfers/t1/receipts`:                 func() error { _, err := s.Receipts.ForTransfer(ctx, "t1"); return err },
	}
	for want, call := range calls {
		s.reset()
		if err := call(); err != nil {
			t.Errorf("%s: %v", want, err)
		}
		if !reflect.DeepEqual(s.got(), []string{want}) {
			t.Errorf("got %q, want %q", s.got(), want)
		}
	}
}

func TestErrors(t *testing.T) {
	s, ctx := newStub(t), context.Background()
	s.reset(refusal(403, "policy_daily_limit_exceeded"))
	_, err := s.Transfers.Create(ctx, CreateTransfer{Reference: "r"})
	var e *Error
	if !errors.As(err, &e) || e.Status != 403 || e.Code != "policy_daily_limit_exceeded" || !e.PolicyRefusal() || e.Details["remaining"] != "300" || e.RequestID != "req_1" {
		t.Errorf("error %+v", err)
	}
	if len(s.got()) != 1 {
		t.Error("a refusal was retried")
	}
	for _, r := range []reply{{404, "<html>proxy</html>", nil}, {302, "", map[string]string{"Location": "/v2/elsewhere"}}} {
		s.reset(r)
		if _, err = s.Me(ctx); !errors.As(err, &e) || e.Status != r.status || len(s.got()) != 1 {
			t.Errorf("%d: %v after %d requests", r.status, err, len(s.got()))
		}
	}
	for _, bad := range []string{"", "localhost:1", "ftp://x", "http://"} {
		if _, err := New(bad, "k"); err == nil {
			t.Errorf("base URL %q was accepted", bad)
		}
	}
}

func TestRetriesOnlyWhereItIsSafe(t *testing.T) {
	s, ctx := newStub(t), context.Background()
	s.reset([]reply{refusal(500, "internal"), {}, {200, `{"id":"t1"}`, map[string]string{"Idempotent-Replayed": "true"}}}...)
	got, err := s.Transfers.Create(ctx, CreateTransfer{Reference: "r"})
	if err != nil || got.ID != "t1" || !got.Replayed || len(s.got()) != 3 || s.got()[0] != s.got()[2] {
		t.Errorf("%+v %v %q", got, err, s.got())
	}

	s.reset(refusal(500, "internal"), refusal(500, "internal"), refusal(500, "internal"))
	if _, err := s.Me(ctx); err == nil || len(s.got()) != 3 {
		t.Errorf("%v after %d requests", err, len(s.got()))
	}

	for name, call := range map[string]func() error{
		"capture": func() error { _, err := s.Transfers.Capture(ctx, "t", CaptureTransfer{}); return err },
		"release": func() error { _, err := s.Transfers.Release(ctx, "t"); return err },
		"key":     func() error { _, err := s.Keys.Create(ctx, "p", CreateKey{}); return err },
		"approve": func() error { _, err := s.Approvals.Approve(ctx, "a", ""); return err },
		"update":  func() error { _, err := s.Accounts.Update(ctx, "a", UpdateAccount{}); return err },
	} {
		// net/http itself may resend DELETE or GET on a stale connection, never these methods.
		for _, r := range []reply{{}, refusal(500, "internal"), refusal(429, "rate_limited")} {
			s.reset(r)
			if err := call(); err == nil || len(s.got()) != 1 {
				t.Errorf("%s after %d: %v, %d requests", name, r.status, err, len(s.got()))
			}
		}
	}

	s.reset(reply{}, reply{200, `{"id":"t1"}`, nil})
	if got, err := s.Transfers.Capture(ctx, "t1", CaptureTransfer{Reference: "c"}); err != nil || got.ID != "t1" || len(s.got()) != 2 {
		t.Errorf("capture with a reference: %v, %q", err, s.got())
	}

	limited := refusal(429, "rate_limited")
	limited.header = map[string]string{"Retry-After": "7"}
	s.waits = nil
	s.reset(limited)
	if _, err := s.Me(ctx); err != nil || !reflect.DeepEqual(s.waits, []time.Duration{7 * time.Second}) {
		t.Errorf("%v, waits %v", err, s.waits)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Me(cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestLostAnswersAreNotRefusals(t *testing.T) {
	s, ctx := newStub(t), context.Background()
	create := func() error { _, err := s.Transfers.Create(ctx, CreateTransfer{Reference: "r"}); return err }
	for _, first := range []reply{{}, refusal(502, "unavailable"), {502, "<html>", nil}, {200, "", nil}} {
		for _, last := range []reply{refusal(429, "rate_limited"), refusal(401, "unauthenticated"), refusal(403, "policy_frozen"), refusal(500, "internal")} {
			s.reset(first, last, last, last)
			err := create()
			var e *Error
			if !errors.As(err, &e) || e.Status != last.status || !e.OutcomeUnknown || !OutcomeUnknown(err) || e.PolicyRefusal() || !strings.Contains(err.Error(), "same reference") {
				t.Errorf("%d then %d: %v", first.status, last.status, err)
			}
		}
	}
	for name, call := range map[string]func() error{
		"release": func() error { _, err := s.Transfers.Release(ctx, "t"); return err },
		"capture": func() error { _, err := s.Transfers.Capture(ctx, "t", CaptureTransfer{}); return err },
		"key":     func() error { _, err := s.Keys.Create(ctx, "p", CreateKey{Name: "k"}); return err },
	} {
		s.reset(reply{})
		if err := call(); !OutcomeUnknown(err) || !strings.Contains(err.Error(), "current state") {
			t.Errorf("%s: %v", name, err)
		}
	}
	s.reset(refusal(403, "policy_frozen"))
	var e *Error
	if err := create(); OutcomeUnknown(err) || !errors.As(err, &e) || !e.PolicyRefusal() {
		t.Errorf("a clean refusal: %v", err)
	}
	for name, call := range map[string]func() error{
		"me":      func() error { _, err := s.Me(ctx); return err },
		"preview": func() error { _, err := s.Transfers.Preview(ctx, CreateTransfer{}); return err },
	} {
		s.reset(make([]reply, 9)...) // net/http also repeats a GET on its own
		if err := call(); err == nil || OutcomeUnknown(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Transfers.Create(cancelled, CreateTransfer{Reference: "r"}); !errors.Is(err, context.Canceled) || OutcomeUnknown(err) {
		t.Errorf("nothing was sent: %v", err)
	}
}

func TestAnswersWithoutTheResourceFail(t *testing.T) {
	s, ctx := newStub(t), context.Background()
	for _, body := range []string{"", "null", "[]", "{}", `{"id":""}`, `{"id":5}`, "<html>", `"x"`} {
		r := reply{200, body, nil}
		s.reset(r, r, r)
		if _, err := s.Transfers.Create(ctx, CreateTransfer{Reference: "r"}); !OutcomeUnknown(err) {
			t.Errorf("%q: %v", body, err)
		}
		for name, call := range map[string]func() error{
			"list":     func() error { _, err := s.Transfers.List(ctx, TransferFilter{}); return err },
			"me":       func() error { _, err := s.Me(ctx); return err },
			"keys":     func() error { _, err := s.Keys.List(ctx, "p"); return err },
			"balances": func() error { _, err := s.Accounts.Balances(ctx, "a"); return err },
			"preview":  func() error { _, err := s.Transfers.Preview(ctx, CreateTransfer{}); return err },
		} {
			s.reset(r, r, r)
			if call() == nil {
				t.Errorf("%s accepted %q", name, body)
			}
		}
	}
	s.reset(reply{200, "<html>", nil})
	if s.Policies.Delete(ctx, "p") == nil {
		t.Error("delete accepted a page")
	}
}

func TestOptions(t *testing.T) {
	for name, o := range map[string]Option{"retries": WithMaxRetries(-1), "timeout": WithTimeout(0), "client": WithHTTPClient(nil)} {
		if _, err := New("http://localhost", "k", o); err == nil {
			t.Errorf("a bad %s was accepted", name)
		}
	}
	for _, key := range []string{"SECRET\n", "SEC\nRET", "SECRET\u200b", "SEC RET", ""} {
		if _, err := New("http://localhost", key); err == nil || strings.Contains(err.Error(), "SEC") {
			t.Errorf("key %q: %v", key, err)
		}
	}
	for _, u := range []string{"http://example.com", "http://127.evil.com", "http://localhost.evil.com", "http://user:pw@localhost", "https://example.com?a=1", "https://example.com#a"} {
		if _, err := New(u, "k"); err == nil {
			t.Errorf("%s was accepted", u)
		}
	}
	for _, u := range []string{"https://example.com", "https://example.com/ledger/", "http://localhost:1", "http://127.0.0.2:1", "http://[::1]:1"} {
		if _, err := New(u, "k"); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	c, err := New("http://ledgerforge:8420", "SECRET", WithInsecureHTTP())
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if s := fmt.Sprintf(format+format, c, *c); strings.Contains(s, "SECRET") {
			t.Errorf("%s prints the key: %s", format, s)
		}
	}
}

func TestRepeatedCursor(t *testing.T) {
	s := newStub(t)
	for _, cursors := range [][]string{{"a", "a"}, {"a", "b", "a"}} {
		var replies []reply
		for _, c := range cursors {
			replies = append(replies, reply{200, `{"data":[{"id":"1"}],"next_cursor":"` + c + `"}`, nil})
		}
		s.reset(replies...)
		n, last := 0, error(nil)
		for _, err := range s.Transfers.All(context.Background(), TransferFilter{}) {
			if last = err; err == nil {
				n++
			}
			if n > 10 {
				break
			}
		}
		if n != len(cursors) || last == nil || !strings.Contains(last.Error(), "repeated a cursor") {
			t.Errorf("%v: %d items, %v", cursors, n, last)
		}
	}
}

func TestParseReceipt(t *testing.T) {
	data, err := json.Marshal(loadVectors(t).Receipt)
	if err != nil {
		t.Fatal(err)
	}
	good := string(data)
	key := []string{loadVectors(t).Signing.PublicKey}
	r, err := ParseReceipt(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyReceipt(r, key); err != nil {
		t.Error(err)
	}
	if !strings.Contains(good, `"dup":1`) {
		t.Fatal("the payload must keep its duplicate keys")
	}
	for name, bad := range map[string]string{
		"unknown":            `{"verified_by":"x",` + good[1:],
		"inexact":            `{"EVENT":{},` + good[1:],
		"inexact last":       good[:len(good)-1] + `,"EVENT":{}}`,
		"duplicate":          `{"version":"x",` + good[1:],
		"escaped duplicate":  `{"\u0076ersion":"x",` + good[1:],
		"unknown in event":   strings.Replace(good, `"event":{`, `"event":{"amount":"1",`, 1),
		"duplicate in event": strings.Replace(good, `"event":{`, `"event":{"id":"x",`, 1),
		"inexact in event":   strings.Replace(good, `"event":{`, `"event":{"ID":"x",`, 1),
		"in checkpoint":      strings.Replace(good, `"checkpoint":{`, `"checkpoint":{"To_Seq":9,`, 1),
		"in proof":           strings.Replace(good, `"proof":[{`, `"proof":[{"SIDE":"left",`, 1),
		"trailing":           good + "{}",
		"truncated":          good[:len(good)-1],
		"list":               "[" + good + "]",
		"null":               "null",
		"empty":              "",
	} {
		if bad == good {
			t.Fatalf("%s changes nothing", name)
		}
		if _, err := ParseReceipt([]byte(bad)); err == nil {
			t.Errorf("%s was accepted", name)
		}
		var viaJSON Receipt
		if name != "null" && json.Unmarshal([]byte(bad), &viaJSON) == nil {
			t.Errorf("%s was accepted by json.Unmarshal", name)
		}
	}
}

func TestIterators(t *testing.T) {
	s, ctx := newStub(t), context.Background()
	pages := []reply{{200, `{"data":[{"id":"1"},{"id":"2"}],"next_cursor":"c2"}`, nil}, {200, `{"data":[{"id":"3"}],"next_cursor":""}`, nil}}
	s.reset(pages...)
	var ids []string
	for v, err := range s.Transfers.All(ctx, TransferFilter{Status: StatusHeld}) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	if fmt.Sprint(ids) != "[1 2 3]" || !reflect.DeepEqual(s.got(), []string{"GET /v2/transfers?status=held", "GET /v2/transfers?cursor=c2&status=held"}) {
		t.Errorf("%v %q", ids, s.got())
	}
	s.reset(pages...)
	for range s.Transfers.All(ctx, TransferFilter{}) {
		break
	}
	if len(s.got()) != 1 {
		t.Error("iteration went on after break")
	}
	s.reset(refusal(403, "forbidden"))
	n := 0
	for _, err := range s.Events.All(ctx, EventFilter{}) {
		if n++; err == nil {
			t.Error("no error")
		}
	}
	if n != 1 {
		t.Errorf("%d iterations", n)
	}
}

func TestAmounts(t *testing.T) {
	for _, c := range []struct {
		decimal string
		scale   int
		units   Amount
	}{{"12.50", 2, "1250"}, {"12.5", 2, "1250"}, {"12", 2, "1200"}, {"0.01", 2, "1"}, {"-0.05", 2, "-5"}, {"0", 2, "0"}, {"-0.00", 2, "0"}, {"1.500", 1, "15"},
		{"7", 0, "7"}, {"90071992547409.93", 2, "9007199254740993"}, {"007.10", 2, "710"}, {"1.000000000000000001", 18, "1000000000000000001"}} {
		if got, err := ToMinorUnits(c.decimal, c.scale); err != nil || got != c.units {
			t.Errorf("ToMinorUnits(%q, %d) = %q, %v", c.decimal, c.scale, got, err)
		}
	}
	for _, c := range []struct {
		units   Amount
		scale   int
		decimal string
	}{{"1250", 2, "12.50"}, {"5", 2, "0.05"}, {"-5", 2, "-0.05"}, {"0", 2, "0.00"}, {"7", 0, "7"}, {"9007199254740993", 2, "90071992547409.93"}} {
		if got, err := FromMinorUnits(c.units, c.scale); err != nil || got != c.decimal {
			t.Errorf("FromMinorUnits(%q, %d) = %q, %v", c.units, c.scale, got, err)
		}
	}
	for _, bad := range []string{"12.505", "", ".", ".5", "1.", "1e3", "1,000", "+1", " 1", "1\n", "--1", "٣", strings.Repeat("9", 36)} {
		if got, err := ToMinorUnits(bad, 2); err == nil {
			t.Errorf("%q gave %q", bad, got)
		}
	}
	for _, bad := range []Amount{"1.5", "", "-", "01", "-0", "x"} {
		if got, err := FromMinorUnits(bad, 2); err == nil {
			t.Errorf("%q gave %q", bad, got)
		}
	}
	for _, scale := range []int{-1, 19} {
		if _, err := ToMinorUnits("1", scale); err == nil {
			t.Errorf("scale %d was accepted", scale)
		}
	}
}

func TestWebhook(t *testing.T) {
	const body, secret, unix = `{"id":"evt_1","data":{"n":"ż"}}`, "whsec_test", 1_800_000_000
	now := time.Unix(unix, 0)
	sign := func(t any, body, secret string) string {
		h := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(h, "%v.%s", t, body)
		return fmt.Sprintf("t=%v,v1=%s", t, hex.EncodeToString(h.Sum(nil)))
	}
	good := sign(unix, body, secret)
	for _, header := range []string{good, good + ",v1=" + strings.Repeat("0", 64)} {
		if ev, err := verifyWebhook([]byte(body), header, secret, now); err != nil || ev.ID != "evt_1" {
			t.Errorf("%s: %v", header, err)
		}
	}
	for _, header := range []string{"", "t=1", sign(unix, body+" ", secret), sign(unix, body, "whsec_other"), sign(unix-301, body, secret), sign(unix+301, body, secret),
		strings.Replace(good, "t=1800000000", "t=1800000001", 1), "t=1800000000," + good, strings.ToUpper(good), sign("x", body, secret)} {
		if _, err := verifyWebhook([]byte(body), header, secret, now); !errors.Is(err, ErrWebhookSignature) {
			t.Errorf("%q: %v", header, err)
		}
	}
	if _, err := VerifyWebhook([]byte(body), sign(time.Now().Unix(), body, secret), secret); err != nil {
		t.Error(err)
	}
}

type vectors struct {
	Events []struct {
		Event
		WorkspaceID string `json:"workspace_id"`
		Payload     string `json:"payload"`
	} `json:"events"`
	Merkle []struct {
		EventHashes []string      `json:"event_hashes"`
		Root        string        `json:"root"`
		Paths       [][]ProofStep `json:"paths"`
	} `json:"merkle"`
	Signing struct {
		PublicKey  string     `json:"public_key_base64"`
		Checkpoint Checkpoint `json:"checkpoint"`
	} `json:"signing"`
	Receipt Receipt `json:"receipt"`
}

func loadVectors(t *testing.T) (v vectors) {
	t.Helper()
	data, err := os.ReadFile("../testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestReceiptVectors(t *testing.T) {
	v := loadVectors(t)
	keys := []string{v.Signing.PublicKey}
	if err := VerifyReceipt(v.Receipt, keys); err != nil {
		t.Error(err)
	}
	if err := VerifyCheckpoint(v.Signing.Checkpoint, keys); err != nil {
		t.Error(err)
	}
	for _, other := range [][]string{nil, {strings.Repeat("A", 43) + "="}} {
		if err := VerifyReceipt(v.Receipt, other); !errors.Is(err, ErrUntrusted) {
			t.Errorf("keys %q: %v", other, err)
		}
	}
	checked := 0
	for _, tree := range v.Merkle {
		for i, path := range tree.Paths {
			e := v.Events[i]
			e.Event.Payload = json.RawMessage(e.Payload)
			r := Receipt{Version: "ledgerforge.receipt.v1", WorkspaceID: e.WorkspaceID, Event: e.Event, EventPayload: e.Payload, Proof: path,
				Checkpoint: Checkpoint{WorkspaceID: e.WorkspaceID, FromSeq: 1, ToSeq: int64(len(tree.EventHashes)), MerkleRoot: tree.Root,
					HeadHash: tree.EventHashes[len(tree.EventHashes)-1], CreatedAt: time.Unix(1, 0)}}
			// Unsigned: everything before the signature must pass.
			if err := VerifyReceipt(r, keys); !errors.Is(err, ErrUntrusted) {
				t.Errorf("event %d of %d: %v", i, len(tree.Paths), err)
			}
			checked++
		}
	}
	if checked != 28 {
		t.Errorf("%d paths", checked)
	}
}

func TestChangedReceiptsFail(t *testing.T) {
	zero := strings.Repeat("0", 64)
	for i, change := range []func(*Receipt){
		func(r *Receipt) { r.Version = "v2" }, func(r *Receipt) { r.WorkspaceID = "wsp_x" },
		func(r *Receipt) { r.WorkspaceID, r.Checkpoint.WorkspaceID = "wsp_x", "wsp_x" }, func(r *Receipt) { r.Event.ID += "x" },
		func(r *Receipt) { r.Event.Type = "transfer.held" }, func(r *Receipt) { r.Event.SubjectType = "" }, func(r *Receipt) { r.Event.SubjectID = "trf_2" },
		func(r *Receipt) { r.Event.ActorID = "prn_2" }, func(r *Receipt) { r.Event.Seq = nil }, func(r *Receipt) { r.Event.Seq = ptr(int64(4)) }, func(r *Receipt) { r.Event.Seq = ptr(int64(99)) },
		func(r *Receipt) { r.Event.OccurredAt = r.Event.OccurredAt.Add(time.Microsecond) }, func(r *Receipt) { r.Event.OccurredAt = r.Event.OccurredAt.Add(1) },
		func(r *Receipt) { r.Event.Payload = json.RawMessage(`{}`) }, func(r *Receipt) { r.Event.Payload = nil }, func(r *Receipt) { r.EventPayload += " " }, func(r *Receipt) { r.EventPayload = "x" },
		func(r *Receipt) { r.Event.Hash = zero }, func(r *Receipt) { r.Event.PrevHash = zero }, func(r *Receipt) { r.Proof = r.Proof[1:] },
		func(r *Receipt) { r.Proof = append(r.Proof, r.Proof[0]) }, func(r *Receipt) { r.Proof[0].Side = "left" }, func(r *Receipt) { r.Proof[0].Hash = zero },
		func(r *Receipt) { r.Checkpoint.ToSeq = 8 }, func(r *Receipt) { r.Checkpoint.MerkleRoot = zero }, func(r *Receipt) { r.Checkpoint.HeadHash = zero },
		func(r *Receipt) { r.Checkpoint.CreatedAt = r.Checkpoint.CreatedAt.Add(time.Second) }, func(r *Receipt) { r.Checkpoint.Signature = "" },
		func(r *Receipt) { r.Checkpoint.Signature = strings.Repeat("A", 86) + "==" }, func(r *Receipt) { r.Checkpoint.KeyID = "0" },
	} {
		v := loadVectors(t)
		change(&v.Receipt)
		if err := VerifyReceipt(v.Receipt, []string{v.Signing.PublicKey}); err == nil {
			t.Errorf("change %d was not found", i)
		}
	}
}
