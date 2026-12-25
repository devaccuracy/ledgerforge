package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

var ctx = context.Background()

type fixture struct {
	t     *testing.T
	db    *store.DB
	svc   *Service
	actor domain.Actor
}

func newFixture(t *testing.T, db *store.DB) *fixture {
	ws := storetest.Workspace(t, db)
	return &fixture{t, db, New(db, Options{AllowPrivate: true}), storetest.Actor(t, db, ws, domain.PrincipalService, nil, domain.ScopeWebhooksManage, domain.ScopeAuditRead)}
}

func (f *fixture) endpoint(url string, types ...string) domain.WebhookEndpoint {
	f.t.Helper()
	e, err := f.svc.CreateEndpoint(ctx, f.actor, domain.CreateWebhook{URL: url, EventTypes: types})
	if err != nil {
		f.t.Fatal(err)
	}
	return e
}

func (f *fixture) event(typ string) domain.Event {
	f.t.Helper()
	var ev domain.Event
	err := f.db.InWorkspace(ctx, f.actor.WorkspaceID, func(tx pgx.Tx) (err error) {
		ev, err = store.Append(ctx, tx, f.actor.WorkspaceID, typ, "trf_1", f.actor.ID(), map[string]string{"note": "<漢字> & more", "amount": "12345678901234567890"})
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return ev
}

func (f *fixture) deliver() int {
	f.t.Helper()
	n, err := f.svc.DeliverDue(ctx, 50)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) only(e domain.WebhookEndpoint) domain.WebhookDelivery {
	f.t.Helper()
	page, err := f.svc.ListDeliveries(ctx, f.actor, e.ID, domain.ListOptions{})
	if err != nil || len(page.Data) != 1 {
		f.t.Fatalf("want one delivery, got %+v, %v", page.Data, err)
	}
	return page.Data[0]
}

func (f *fixture) sql(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Pool.Exec(ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func server(t *testing.T, h http.HandlerFunc) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestDeliveryIsSigned(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	var mu sync.Mutex
	var bodies [][]byte
	var headers []http.Header
	target := server(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		bodies, headers = append(bodies, b), append(headers, r.Header)
	})
	e := f.endpoint(target, "transfer.posted")
	f.event("transfer.held") // not subscribed
	ev := f.event("transfer.posted")
	if n := f.deliver(); n != 1 {
		t.Fatalf("%d attempts, want 1", n)
	}
	if n := f.deliver(); n != 0 {
		t.Fatalf("delivered again: %d", n)
	}
	ts, sig, ok := strings.Cut(strings.TrimPrefix(headers[0].Get("LedgerForge-Signature"), "t="), ",v1=")
	unix, err := strconv.ParseInt(ts, 10, 64)
	if !ok || err != nil || time.Since(time.Unix(unix, 0)).Abs() > time.Minute {
		t.Fatalf("signature header %q", headers[0].Get("LedgerForge-Signature"))
	}
	mac := hmac.New(sha256.New, []byte(e.Secret))
	fmt.Fprintf(mac, "%s.%s", ts, bodies[0])
	if want := hex.EncodeToString(mac.Sum(nil)); sig != want {
		t.Errorf("signature %s, want %s", sig, want)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(bodies[0], &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 || string(got["id"]) != `"`+ev.ID+`"` || string(got["type"]) != `"transfer.posted"` || string(got["subject_id"]) != `"trf_1"` ||
		string(got["actor_id"]) != `"`+f.actor.ID()+`"` || got["occurred_at"] == nil || string(got["data"]) != string(ev.Payload) {
		t.Errorf("body %s", bodies[0])
	}
	d := f.only(e)
	if d.Status != "delivered" || d.Attempts != 1 || d.ResponseStatus != 200 || d.DeliveredAt == nil || d.EventID != ev.ID {
		t.Errorf("delivery %+v", d)
	}
	if _, err := f.svc.Redeliver(ctx, f.actor, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Redeliver(ctx, f.actor, d.ID); !domain.IsCode(err, domain.CodeInvalidState) {
		t.Errorf("redelivering a queued delivery: %v", err)
	}
	if f.deliver() != 1 || string(bodies[0]) != string(bodies[1]) {
		t.Error("redelivery did not repeat the same body")
	}
}

func TestSecretIsShownOnce(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	e := f.endpoint("https://hooks.example.com/token-in-path?key=abc")
	if !strings.HasPrefix(e.Secret, "whsec_") || len(e.Secret) < 40 {
		t.Errorf("secret %q", e.Secret)
	}
	list, err := f.svc.ListEndpoints(ctx, f.actor)
	if err != nil || len(list) != 1 || list[0].Secret != "" {
		t.Errorf("list: %+v, %v", list, err)
	}
	off, err := f.svc.SetEndpointEnabled(ctx, f.actor, e.ID, false)
	if err != nil || off.Secret != "" || off.Enabled {
		t.Errorf("disable: %+v, %v", off, err)
	}
	var leaks, events int
	err = f.db.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE payload::text LIKE '%whsec_%' OR payload::text LIKE '%token-in-path%'), count(*) FROM lf.events`).Scan(&leaks, &events)
	if err != nil || leaks != 0 || events != 2 {
		t.Errorf("%d of %d events leak the secret or URL, %v", leaks, events, err)
	}
}

func TestRetryScheduleAndGivingUp(t *testing.T) {
	var low, high time.Duration
	for n := 1; n < maxAttempts; n++ {
		low, high = low+backoff(n, 0), high+backoff(n, 1)
		if backoff(n, 0) == backoff(n, 0.9) {
			t.Error("no jitter")
		}
	}
	if mid := (low + high) / 2; mid < 23*time.Hour || mid > 25*time.Hour {
		t.Errorf("the waits add up to %v, want about 24h", mid)
	}

	f := newFixture(t, storetest.New(t))
	var hits atomic.Int32
	e := f.endpoint(server(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	f.event("transfer.posted")
	for n := 1; n <= maxAttempts; n++ {
		before := time.Now()
		if got := f.deliver(); got != 1 {
			t.Fatalf("attempt %d: %d sent", n, got)
		}
		d := f.only(e)
		if d.Attempts != n || d.ResponseStatus != 503 || !strings.Contains(d.LastError, "503") {
			t.Fatalf("attempt %d: %+v", n, d)
		}
		if n == maxAttempts {
			if d.Status != "failed" {
				t.Errorf("after %d attempts: %+v", n, d)
			}
			break
		}
		wait := d.NextAttemptAt.Sub(before)
		if d.Status != "pending" || wait < backoff(n, 0)-time.Second || wait > backoff(n, 1)+5*time.Second {
			t.Errorf("after attempt %d: %s, waits %v", n, d.Status, wait)
		}
		if f.deliver() != 0 {
			t.Error("sent before it was due")
		}
		f.sql(`UPDATE lf.webhook_deliveries SET next_attempt_at = now()`)
	}
	f.sql(`UPDATE lf.webhook_deliveries SET next_attempt_at = now()`)
	if f.deliver() != 0 || hits.Load() != maxAttempts {
		t.Errorf("%d requests, want %d", hits.Load(), maxAttempts)
	}
	d, err := f.svc.Redeliver(ctx, f.actor, f.only(e).ID)
	if err != nil || d.Status != "pending" || d.Attempts != 0 {
		t.Errorf("redeliver: %+v, %v", d, err)
	}
}

func TestCrashedWorker(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	var hits atomic.Int32
	e := f.endpoint(server(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	f.event("transfer.posted")
	claims, err := f.svc.claim(ctx, 10, 10, nil, nil)
	if err != nil || len(claims) != 1 {
		t.Fatalf("%+v, %v", claims, err)
	}
	if f.deliver() != 0 {
		t.Fatal("a leased delivery was sent by a second worker")
	}
	if _, err := f.svc.Redeliver(ctx, f.actor, claims[0].id); !domain.IsCode(err, domain.CodeInvalidState) {
		t.Errorf("redelivering while it is being sent: %v", err)
	}
	f.sql(`UPDATE lf.webhook_deliveries SET next_attempt_at = now()`) // the lease runs out
	if f.deliver() != 1 || hits.Load() != 1 || f.only(e).Attempts != 2 {
		t.Errorf("not picked up after the lease: %+v", f.only(e))
	}
	// The first worker comes back late: its result must not overwrite the newer one.
	f.svc.client = &http.Client{Transport: broken{}}
	if _, err := f.svc.attempt(ctx, claims[0]); err != nil {
		t.Fatal(err)
	}
	if d := f.only(e); d.Status != "delivered" {
		t.Errorf("a stale result was recorded: %+v", d)
	}
	f.sql(`UPDATE lf.webhook_deliveries SET status = 'pending', attempts = 12, next_attempt_at = now(), last_error = NULL`)
	if f.deliver() != 0 || f.only(e).Status != "failed" {
		t.Errorf("interrupted last attempt: %+v", f.only(e))
	}
}

type broken struct{}

func (broken) RoundTrip(*http.Request) (*http.Response, error) { return nil, errors.New("broken") }

func TestShutdownGivesTheAttemptBack(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	arrived, release := make(chan struct{}), make(chan struct{})
	e := f.endpoint(server(t, func(http.ResponseWriter, *http.Request) { close(arrived); <-release }))
	defer close(release)
	f.event("transfer.posted")
	stopping, stop := context.WithCancel(ctx)
	go func() { <-arrived; stop() }()
	if _, err := f.svc.DeliverDue(stopping, 10); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if d := f.only(e); d.Status != "pending" || d.Attempts != 0 || d.NextAttemptAt.After(time.Now().Add(5*time.Second)) {
		t.Errorf("after shutdown: %+v", d)
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	var followed atomic.Bool
	target := server(t, func(http.ResponseWriter, *http.Request) { followed.Store(true) })
	e := f.endpoint(server(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	}))
	f.event("transfer.posted")
	f.deliver()
	if d := f.only(e); followed.Load() || d.Status != "pending" || d.ResponseStatus != 307 || !strings.Contains(d.LastError, "redirect") {
		t.Errorf("followed=%v, %+v", followed.Load(), d)
	}
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db)
	var reached atomic.Bool
	addr := server(t, func(http.ResponseWriter, *http.Request) { reached.Store(true) })
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(addr, "http://"))
	// Stored while private addresses were allowed, so only the dialer is left to refuse them.
	byIP, byName := f.endpoint(addr), f.endpoint("http://localhost:"+port+"/?token=hush")
	for name, client := range map[string]*http.Client{
		"default":       nil,
		"custom":        {Transport: &http.Transport{}},
		"proxy":         {Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "127.0.0.1:" + port})}},
		"round tripper": {Transport: passthrough{}},
	} {
		f.svc = New(db, Options{Client: client})
		f.sql(`DELETE FROM lf.webhook_deliveries`)
		f.event("transfer.posted")
		if n := f.deliver(); n != 2 {
			t.Fatalf("%s: %d attempts", name, n)
		}
		for _, e := range []domain.WebhookEndpoint{byIP, byName} {
			if d := f.only(e); d.Status != "pending" || d.LastError != errNotPublic.Error() {
				t.Errorf("%s: %s: %+v", name, e.URL, d)
			}
		}
	}
	if reached.Load() {
		t.Error("a private address was reached")
	}

	for _, bad := range []string{"127.0.0.1", "10.1.2.3", "172.31.0.1", "192.168.1.1", "169.254.169.254", "100.100.100.200", "0.0.0.0", "224.0.0.1", "255.255.255.255",
		"::1", "::", "fe80::1", "fd00:ec2::254", "::ffff:127.0.0.1", "64:ff9b::7f00:1", "2002:7f00:1::", "2001::1", "ff02::1"} {
		if !blocked(netip.MustParseAddr(bad)) {
			t.Errorf("%s is not blocked", bad)
		}
		host := bad
		if strings.Contains(bad, ":") {
			host = "[" + bad + "]"
		}
		if _, err := f.svc.CreateEndpoint(ctx, f.actor, domain.CreateWebhook{URL: "http://" + host + "/"}); !domain.IsCode(err, domain.CodeInvalidRequest) {
			t.Errorf("endpoint on %s: %v", bad, err)
		}
	}
	for _, good := range []string{"1.1.1.1", "8.8.8.8", "172.32.0.1", "2606:4700:4700::1111", "2a00:1450::1"} {
		if blocked(netip.MustParseAddr(good)) {
			t.Errorf("%s is blocked", good)
		}
	}
}

func TestInvalidEndpoints(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	for _, in := range []domain.CreateWebhook{
		{URL: ""}, {URL: "/x"}, {URL: "ftp://example.com"}, {URL: "https://user:pw@example.com"}, {URL: "https://example.com/#x"}, {URL: "https://example.com:0"},
		{URL: "https://example.com", EventTypes: []string{"transfer.*"}},
	} {
		if _, err := f.svc.CreateEndpoint(ctx, f.actor, in); !domain.IsCode(err, domain.CodeInvalidRequest) {
			t.Errorf("%+v: %v", in, err)
		}
	}
}

func TestTenantIsolationAndScopes(t *testing.T) {
	db := storetest.New(t)
	a, b := newFixture(t, db), newFixture(t, db)
	var hits atomic.Int32
	url := server(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	ea := a.endpoint(url)
	a.event("transfer.posted")
	da := a.only(ea)
	b.event("transfer.posted")
	if n := a.deliver(); n != 1 || hits.Load() != 1 {
		t.Errorf("workspace a received %d deliveries, want only its own", hits.Load())
	}
	if list, err := b.svc.ListEndpoints(ctx, b.actor); err != nil || len(list) != 0 {
		t.Errorf("b lists %+v, %v", list, err)
	}
	nobody := storetest.Actor(t, db, a.actor.WorkspaceID, domain.PrincipalAgent, nil, domain.ScopeTransfersWrite)
	for _, c := range []struct {
		actor domain.Actor
		want  domain.Code
	}{{b.actor, domain.CodeNotFound}, {nobody, domain.CodeForbidden}} {
		_, listErr := a.svc.ListDeliveries(ctx, c.actor, ea.ID, domain.ListOptions{})
		_, setErr := a.svc.SetEndpointEnabled(ctx, c.actor, ea.ID, false)
		_, sendErr := a.svc.Redeliver(ctx, c.actor, da.ID)
		for _, err := range []error{listErr, setErr, sendErr} {
			if !domain.IsCode(err, c.want) {
				t.Errorf("got %v, want %s", err, c.want)
			}
		}
	}
	if _, err := a.svc.CreateEndpoint(ctx, nobody, domain.CreateWebhook{URL: url}); !domain.IsCode(err, domain.CodeForbidden) {
		t.Errorf("create: %v", err)
	}
	if _, err := a.svc.ListEndpoints(ctx, nobody); !domain.IsCode(err, domain.CodeForbidden) {
		t.Errorf("list: %v", err)
	}
}

func TestDisabledEndpointWaits(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	e := f.endpoint(server(t, func(http.ResponseWriter, *http.Request) {}), "transfer.posted")
	f.event("transfer.posted")
	set := func(on bool) {
		t.Helper()
		if _, err := f.svc.SetEndpointEnabled(ctx, f.actor, e.ID, on); err != nil {
			t.Fatal(err)
		}
	}
	set(false)
	f.event("transfer.posted")
	if n := f.deliver(); n != 0 {
		t.Errorf("%d sent while disabled", n)
	}
	set(true)
	if n := f.deliver(); n != 1 {
		t.Errorf("%d sent after enabling, want the one queued before", n)
	}
}

func TestSlowEndpointDoesNotBlockOthers(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	release := make(chan struct{})
	var fast atomic.Int32
	const events = 60
	f.endpoint(server(t, func(http.ResponseWriter, *http.Request) { <-release }))
	f.endpoint(server(t, func(http.ResponseWriter, *http.Request) { fast.Add(1) }))
	for range events {
		f.event("transfer.posted")
	}
	done := make(chan error, 1)
	go func() { _, err := f.svc.DeliverDue(ctx, 8); done <- err }()
	wait := func(want int32) {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Second); fast.Load() < want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the fast endpoint got %d of %d while the slow one hangs", fast.Load(), want)
			}
		}
	}
	wait(events)
	f.event("transfer.posted") // arrives while the slow requests are still open
	wait(events + 1)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestWorkersNeverSendTheSameAttempt(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db)
	var mu sync.Mutex
	seen := map[string]int{}
	h := func(w http.ResponseWriter, r *http.Request) {
		var m message
		json.NewDecoder(r.Body).Decode(&m) //nolint:errcheck
		mu.Lock()
		seen[r.Host+m.ID]++
		mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	const endpoints, events = 5, 60
	for range endpoints {
		f.endpoint(server(t, h), "transfer.posted")
	}
	for range events {
		f.event("transfer.posted")
	}
	var total atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			svc := New(db, Options{AllowPrivate: true})
			for {
				n, err := svc.DeliverDue(ctx, 10)
				if err != nil {
					t.Error(err)
				}
				if n == 0 {
					return
				}
				total.Add(int64(n))
			}
		})
	}
	wg.Wait()
	f.deliver()
	if len(seen) != endpoints*events || total.Load() < endpoints*events*9/10 {
		t.Errorf("%d deliveries arrived, workers made %d attempts, want %d", len(seen), total.Load(), endpoints*events)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("%s was sent %d times", id, n)
		}
	}
}

type passthrough struct{}

func (passthrough) RoundTrip(r *http.Request) (*http.Response, error) {
	return http.DefaultTransport.RoundTrip(r)
}

func TestOneTenantCannotStarveAnother(t *testing.T) {
	db := storetest.New(t)
	bad, good := newFixture(t, db), newFixture(t, db)
	release := make(chan struct{})
	slow := server(t, func(http.ResponseWriter, *http.Request) { <-release })
	for range maxEndpoints {
		bad.endpoint(slow, "transfer.posted")
	}
	for range 10 {
		bad.event("transfer.posted")
	}
	served := make(chan struct{})
	good.endpoint(server(t, func(http.ResponseWriter, *http.Request) { close(served) }), "transfer.posted")
	good.event("transfer.posted") // behind 200 older deliveries
	done := make(chan error, 1)
	go func() { _, err := good.svc.DeliverDue(ctx, 20); done <- err }()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Error("the other workspace waited for slow endpoints")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEndpointLimit(t *testing.T) {
	f := newFixture(t, storetest.New(t))
	var wg sync.WaitGroup
	var created atomic.Int32
	var last atomic.Value
	for range maxEndpoints + 5 {
		wg.Go(func() {
			e, err := f.svc.CreateEndpoint(ctx, f.actor, domain.CreateWebhook{URL: "https://example.com"})
			if err == nil {
				created.Add(1)
				last.Store(e.ID)
			} else if !domain.IsCode(err, domain.CodeConflict) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if created.Load() != maxEndpoints {
		t.Errorf("%d endpoints were created, want %d", created.Load(), maxEndpoints)
	}
	id := last.Load().(string)
	if _, err := f.svc.SetEndpointEnabled(ctx, f.actor, id, false); err != nil {
		t.Fatal(err)
	}
	f.endpoint("https://example.com")
	if _, err := f.svc.SetEndpointEnabled(ctx, f.actor, id, true); !domain.IsCode(err, domain.CodeConflict) {
		t.Errorf("enabling one more: %v", err)
	}
}

func TestDeliveryNeverCrossesWorkspaces(t *testing.T) {
	db := storetest.New(t)
	a, b := newFixture(t, db), newFixture(t, db)
	var got atomic.Int32
	e := a.endpoint(server(t, func(http.ResponseWriter, *http.Request) { got.Add(1) }), "transfer.held")
	ev := b.event("transfer.posted")
	a.sql(`INSERT INTO lf.webhook_deliveries (id, workspace_id, endpoint_id, event_id) VALUES ('whd_x', $1, $2, $3)`, a.actor.WorkspaceID, e.ID, ev.ID)
	if n := a.deliver(); n != 0 || got.Load() != 0 {
		t.Error("workspace a received an event of workspace b")
	}
}

func TestErrorsRevealNothingInternal(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db)
	missing := f.endpoint("http://no-such-host.invalid/secret-token", "transfer.posted")
	private := f.endpoint("http://localhost:1/", "transfer.posted")
	f.svc = New(db, Options{})
	f.event("transfer.posted")
	f.deliver()
	if a, b := f.only(missing).LastError, f.only(private).LastError; a != b || a != errNotPublic.Error() {
		t.Errorf("unresolvable: %q, private: %q", a, b)
	}
	f.svc = New(db, Options{AllowPrivate: true})
	f.sql(`UPDATE lf.webhook_deliveries SET next_attempt_at = now()`)
	f.deliver()
	if got := f.only(private).LastError; got != errConnect.Error() {
		t.Errorf("refused connection: %q", got)
	}
}

func TestContentionIsUnavailable(t *testing.T) {
	db := storetest.New(t)
	f := newFixture(t, db)
	f.endpoint("https://example.com/", "transfer.posted")
	f.sql(`CREATE FUNCTION public.busy() RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'busy' USING ERRCODE = '40001'; END $$`)
	f.sql(`CREATE POLICY busy ON lf.webhook_endpoints AS RESTRICTIVE USING (public.busy())`)
	_, list := f.svc.ListEndpoints(ctx, f.actor)
	_, create := f.svc.CreateEndpoint(ctx, f.actor, domain.CreateWebhook{URL: "https://example.com/"})
	for name, err := range map[string]error{"list": list, "create": create} {
		if e := domain.AsError(err); e.Code != domain.CodeUnavailable || e.Status != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %v", name, e.Status, err)
		}
	}
}
