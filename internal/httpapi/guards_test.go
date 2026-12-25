package httpapi

import (
	"context"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/servicetest"
)

// agents counts key lookups and can return a wrong person from ActAsHuman.
type agents struct {
	*servicetest.Fake
	lookups atomic.Int32
	person  *domain.Actor
}

func (a *agents) Authenticate(ctx context.Context, secret string) (domain.Actor, error) {
	a.lookups.Add(1)
	return a.Fake.Authenticate(ctx, secret)
}

func (a *agents) ActAsHuman(ctx context.Context, op domain.Actor, id, name string, scopes []string) (domain.Actor, error) {
	if a.person != nil {
		return *a.person, nil
	}
	return a.Fake.ActAsHuman(ctx, op, id, name, scopes)
}

func setupAgents(t *testing.T, rate float64) (*fixture, *agents) {
	a := &agents{}
	f := setup(t, func(o *Options) {
		a.Fake = o.Agents.(*servicetest.Fake)
		o.Agents, o.RateLimit = a, rate
	})
	return f, a
}

// A fault in the agent service must not turn a key or a person into an operator.
func TestNobodyElseBecomesOperator(t *testing.T) {
	f, a := setupAgents(t, 0)
	f.fake.Keys["rogue"] = domain.Actor{WorkspaceID: "wsp_1", KeyID: "key_1", Operator: true}
	f.wantError(f.do("GET", "/v2/operator/workspaces", "rogue", ""), 500, domain.CodeInternal)
	f.wantError(f.do("GET", "/v2/ledgers", "rogue", ""), 500, domain.CodeInternal)

	scoped := domain.Principal{ID: "prn_1", Scopes: domain.AllScopes}
	for _, person := range []domain.Actor{
		{WorkspaceID: "wsp_7", Principal: scoped, Operator: true},
		{WorkspaceID: "wsp_8", Principal: scoped},
	} {
		a.person = &person
		f.wantError(f.do("GET", "/v2/ledgers", operatorToken, "", headerWorkspace, "wsp_7", headerActAs, actAs(`{"id":"u","name":"n","scopes":[]}`)), 500, domain.CodeInternal)
	}
	for _, call := range f.fake.Calls() {
		if call.Method != "GetWorkspace" {
			t.Errorf("%s was called", call.Method)
		}
	}
}

func (f *fixture) from(address, token string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/v2/me", nil)
	r.RemoteAddr = address
	r.Header.Set("Authorization", "Bearer "+token)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

// rate is so low that nothing refills during a test; the burst is then one request.
const rate = 0.0001

func TestRefusedHeadersAreCharged(t *testing.T) {
	f, _ := setupAgents(t, rate)
	f.wantError(f.do("GET", "/v2/me", "all", "", headerWorkspace, "wsp_1"), 403, domain.CodeForbidden)
	f.wantError(f.do("GET", "/v2/me", "all", "", headerWorkspace, "wsp_1"), 429, domain.CodeRateLimited)
	f.wantError(f.do("GET", "/v2/me", "all", ""), 429, domain.CodeRateLimited)
}

func TestFailedAuthenticationIsLimited(t *testing.T) {
	f, a := setupAgents(t, rate)
	if w := f.from("192.0.2.1:1", "all"); w.Code != 200 {
		t.Fatalf("a valid key: %d", w.Code)
	}
	f.wantError(f.from("192.0.2.1:2", "guess1"), 401, domain.CodeUnauthenticated)
	before := a.lookups.Load()
	w := f.from("192.0.2.1:3", "guess2", "X-Forwarded-For", "203.0.113.9", "X-Real-Ip", "203.0.113.9", "Forwarded", "for=203.0.113.9")
	f.wantError(w, 429, domain.CodeRateLimited)
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	if a.lookups.Load() != before {
		t.Error("a limited guess still reached the database")
	}
	f.wantError(f.do("GET", "/v2/me", "", ""), 429, domain.CodeRateLimited) // the same address, without a credential
	f.wantError(f.from("192.0.2.2:1", "guess3"), 401, domain.CodeUnauthenticated)

	// IPv6 clients control a whole /64.
	f.wantError(f.from("[2001:db8::1]:1", "guess4"), 401, domain.CodeUnauthenticated)
	f.wantError(f.from("[2001:db8::2]:1", "guess5"), 429, domain.CodeRateLimited)
	f.wantError(f.from("[2001:db8:0:1::1]:1", "guess6"), 401, domain.CodeUnauthenticated)
}

// Many clients share an address behind a proxy, so guesses must not lock out working keys.
func TestGuessesDoNotLockOutWorkingKeys(t *testing.T) {
	f, _ := setupAgents(t, 2) // a burst of 4
	if w := f.from("192.0.2.1:1", "all"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	for range 10 {
		f.from("192.0.2.1:1", "guess")
	}
	if w := f.from("192.0.2.1:1", "all"); w.Code != 200 {
		t.Errorf("a working key got %d", w.Code)
	}
	delete(f.fake.Keys, "all")
	f.wantError(f.from("192.0.2.1:1", "all"), 401, domain.CodeUnauthenticated) // revoked: works no more, and is a stranger from now on
	f.wantError(f.from("192.0.2.1:1", "all"), 429, domain.CodeRateLimited)
}

func TestBusyVerificationSaysWhenToRetry(t *testing.T) {
	f := setup(t)
	f.fake.Errors["Verify"] = domain.E(429, domain.CodeRateLimited, "busy").With("retry_after_seconds", 10)
	w := f.do("POST", "/v2/audit/verify", "all", "")
	f.wantError(w, 429, domain.CodeRateLimited)
	if got := w.Header().Get("Retry-After"); got != "10" {
		t.Errorf("Retry-After = %q", got)
	}
}

// The address on the internet must not know the operator token at all.
func TestThePublicAddressRefusesTheOperatorToken(t *testing.T) {
	f := setup(t)
	public, private := NewSplit(Options{Ledger: f.fake, Agents: f.fake, Audit: f.fake, Webhooks: f.fake, OperatorToken: operatorToken})
	requests := [][]string{{"GET", "/v2/operator/workspaces"}, {"GET", "/metrics"}, {"GET", "/v2/ledgers", headerWorkspace, "wsp_1"},
		{"GET", "/v2/ledgers", headerWorkspace, "wsp_1", headerActAs, actAs(`{"id":"u","name":"n","scopes":["ledger:read"]}`)}}
	for _, r := range requests {
		f.h = public
		f.wantError(f.do(r[0], r[1], operatorToken, "", r[2:]...), 401, domain.CodeUnauthenticated)
		f.h = private
		if w := f.do(r[0], r[1], operatorToken, "", r[2:]...); w.Code != 200 {
			t.Errorf("private %v = %d %s", r, w.Code, w.Body)
		}
	}
	f.h = public
	f.wantError(f.do("GET", "/v2/operator/workspaces", "all", ""), 403, domain.CodeForbidden)
	if w := f.do("GET", "/v2/ledgers", "all", ""); w.Code != 200 {
		t.Errorf("a key on the public address = %d %s", w.Code, w.Body)
	}
}

func TestSplitAddressesShareTheRateLimit(t *testing.T) {
	f := setup(t)
	public, private := NewSplit(Options{Ledger: f.fake, Agents: f.fake, Audit: f.fake, Webhooks: f.fake, OperatorToken: operatorToken, RateLimit: rate})
	f.h = public
	first := f.from("192.0.2.1:1", "all")
	f.h = private
	if second := f.from("192.0.2.1:1", "all"); first.Code != 200 || second.Code != 429 {
		t.Errorf("got %d and %d, want 200 and 429", first.Code, second.Code)
	}
	f.h = public
	first = f.from("192.0.2.2:1", "wrong")
	f.h = private
	if second := f.from("192.0.2.2:1", "wrong"); first.Code != 401 || second.Code != 429 {
		t.Errorf("failed authentication: got %d and %d, want 401 and 429", first.Code, second.Code)
	}
}

// Behind a host's proxy every connection has the same address, so the host's header tells callers apart.
func TestCallersAreToldApartByTheHostsHeader(t *testing.T) {
	const header = "Cf-Connecting-Ip"
	f, _ := setupAgents(t, 0)
	f.h = New(Options{Ledger: f.fake, Agents: f.fake, Audit: f.fake, Webhooks: f.fake, RateLimit: rate, ClientIPHeader: header})
	for _, c := range []struct {
		address string
		want    int
	}{{"203.0.113.1", 401}, {"203.0.113.1", 429}, {"203.0.113.2", 401}, {"2001:db8::1", 401}, {"2001:db8::2", 429}, {"nonsense", 401}, {"203.0.113.3, 1.1.1.1", 429}} {
		if w := f.from("[::1]:9", "wrong", header, c.address, "X-Forwarded-For", "198.51.100.7"); w.Code != c.want {
			t.Errorf("%s = %d, want %d", c.address, w.Code, c.want)
		}
	}
}
