package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/store"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

// proxy forwards TCP until it is told to swallow everything, like a network that drops packets.
type proxy struct {
	net.Listener
	target string
	mu     sync.Mutex
	silent bool
	conns  []net.Conn
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{Listener: ln, target: target}
	t.Cleanup(p.shut)
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, client, server)
			p.mu.Unlock()
			go p.pipe(client, server)
			go p.pipe(server, client)
		}
	}()
	return p
}

func (p *proxy) pipe(from, to net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := from.Read(buf)
		p.mu.Lock()
		silent := p.silent
		p.mu.Unlock()
		if silent {
			if err != nil {
				return
			}
			continue
		}
		if n > 0 {
			_, _ = to.Write(buf[:n])
		}
		if err != nil {
			to.Close()
			return
		}
	}
}

func (p *proxy) silence(on bool) { p.mu.Lock(); p.silent = on; p.mu.Unlock() }

// shut refuses new connections and cuts the open ones.
func (p *proxy) shut() {
	p.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
}

func TestUnreachableDatabase(t *testing.T) {
	db := storetest.New(t)
	u, err := url.Parse(db.Pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	p := newProxy(t, u.Host)
	u.Host = p.Addr().String()
	base := startServeWith(t, map[string]string{"LF_DATABASE_URL": u.String(), "LF_OPERATOR_TOKEN": testOperatorToken},
		&app{open: open, requestTimeout: time.Second}, "--no-workers")
	op := client{t: t, base: base, token: testOperatorToken}
	op.ws = op.do("POST", "/v2/operator/workspaces", `{"name":"x"}`, 201)["id"].(string)
	op.do("GET", "/readyz", "", 200)
	if got := op.text("/metrics"); !strings.Contains(got, "\nledgerforge_database_up 1\n") {
		t.Errorf("metrics:\n%s", got)
	}

	check := func(when string) {
		t.Helper()
		for _, r := range []struct{ method, path, body string }{
			{"GET", "/readyz", ""}, {"GET", "/v2/ledgers", ""}, {"POST", "/v2/ledgers", `{"name":"main"}`},
		} {
			start := time.Now()
			e, _ := op.do(r.method, r.path, r.body, 503)["error"].(map[string]any)
			if took := time.Since(start); e["code"] != "unavailable" || took > 5*time.Second {
				t.Errorf("%s, %s %s: %v after %v", when, r.method, r.path, e, took)
			}
		}
		if got := op.text("/metrics"); !strings.Contains(got, "\nledgerforge_database_up 0\n") || !strings.Contains(got, "ledgerforge_http_requests_total{") {
			t.Errorf("%s, metrics:\n%s", when, got)
		}
	}
	p.silence(true)
	check("silent")
	p.silence(false)
	p.shut()
	check("refused")
}

func (c client) text(path string) string {
	c.t.Helper()
	r, _ := http.NewRequest("GET", c.base+path, nil)
	r.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		c.t.Fatalf("%s: %d %s", path, resp.StatusCode, b)
	}
	return string(b)
}

func TestDatabaseStats(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	ws := storetest.Workspace(t, db)
	agent := storetest.Actor(t, db, ws, domain.PrincipalAgent, nil).Principal.ID
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]float64 {
		t.Helper()
		list, err := databaseStats(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]float64{}
		for _, m := range list {
			key := strings.TrimPrefix(m.Name, "ledgerforge_")
			for _, l := range m.Labels {
				key += " " + l[1]
			}
			out[key] = m.Value
		}
		return out
	}
	waiting := []string{"unsealed_events", "oldest_unsealed_event_age_seconds", "sealing_stopped_workspaces", "overdue_transfers scheduled",
		"overdue_transfers held", "overdue_transfers approval", "pending_webhook_deliveries", "oldest_pending_webhook_delivery_age_seconds"}
	idle := read()
	for _, name := range waiting {
		if v, ok := idle[name]; !ok || v != 0 {
			t.Errorf("an idle database has %s = %v", name, v)
		}
	}

	exec(`INSERT INTO lf.webhook_endpoints (id, workspace_id, url, secret, enabled) VALUES ('whk_on', $1, 'x', 'x', true), ('whk_off', $1, 'x', 'x', true)`, ws)
	exec(`INSERT INTO lf.events (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at)
		SELECT 'evt_' || i, $1, 'transfer.posted', 'transfer', 'x', $2, '{}', now() - i * interval '100 seconds' FROM generate_series(1, 3) i`, ws, agent)
	exec(`UPDATE lf.webhook_deliveries SET created_at = now() - interval '500 seconds' WHERE event_id = 'evt_2'`)
	exec(`UPDATE lf.webhook_deliveries SET created_at = now() - interval '900 seconds' WHERE endpoint_id = 'whk_off'`)
	exec(`UPDATE lf.webhook_endpoints SET enabled = false WHERE id = 'whk_off'`)
	exec(`INSERT INTO lf.sealing_stops (workspace_id, problem, remembered_seq, remembered_hash) VALUES ($1, 'x', 1, '\x00')`, ws)
	// Due, put off after a failure, and not due yet: two of three count.
	for status, column := range map[string]string{"scheduled": "execute_at", "held": "expires_at"} {
		exec(`INSERT INTO lf.transfers (id, workspace_id, reference, fingerprint, kind, mode, status, initiated_by, effective_at, next_attempt_at, `+column+`)
			SELECT 'trf_' || $3::text || i, $1, $3::text || i, '\x00', 'transfer', 'post', $3::text, $2, now(),
				CASE WHEN i = 2 THEN now() + interval '9 minutes' END, now() + CASE WHEN i = 3 THEN interval '1 minute' ELSE interval '-1 minute' END
			FROM generate_series(1, 3) i`, ws, agent, status)
	}
	got := read()
	for name, want := range map[string]float64{"unsealed_events": 3, "sealing_stopped_workspaces": 1, "overdue_transfers scheduled": 2,
		"overdue_transfers held": 2, "overdue_transfers approval": 0, "pending_webhook_deliveries": 3} {
		if got[name] != want {
			t.Errorf("%s = %v, want %v", name, got[name], want)
		}
	}
	// The oldest by order of writing was written with the time of 100 seconds ago.
	if age := got["oldest_unsealed_event_age_seconds"]; age < 100 || age > 200 {
		t.Errorf("oldest event %v", age)
	}
	if age := got["oldest_pending_webhook_delivery_age_seconds"]; age < 500 || age > 800 {
		t.Errorf("oldest delivery %v", age)
	}
	if got["db_pool_max_connections"] < 1 {
		t.Errorf("pool %v", got)
	}
}

// Every waiting row must be found through a partial index, whatever the history holds.
func TestStatsUseIndexes(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only
	// The test database is tiny, so a scan would be right; ask whether the indexes can be used at all.
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off; SET LOCAL enable_sort = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+queueStats, maxCounted, store.Now())
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	var line string
	for rows.Next() {
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	for _, index := range []string{"events_unsealed", "transfers_due", "transfers_expiring", "approvals_expiring", "deliveries_waiting"} {
		if !strings.Contains(plan.String(), index) {
			t.Errorf("%s is not used:\n%s", index, &plan)
		}
	}
}

func TestUnknownVariables(t *testing.T) {
	var stderr bytes.Buffer
	a := &app{getenv: func(string) string { return "" }, stdout: io.Discard, stderr: &stderr,
		environ: func() []string {
			return []string{"LF_OPERATOR_TOKN=hunter2", "LF_LISTEN=:1", "PATH=/bin", "LF_DATABSE_URL=postgres://hunter2"}
		}}
	if code := a.run(context.Background(), []string{"serve"}); code != 1 {
		t.Errorf("exit %d", code)
	}
	var names []string
	for line := range strings.Lines(stderr.String()) {
		var entry struct{ Level, Name string }
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Level == "WARN" {
			names = append(names, entry.Name)
		}
	}
	if !slices.Equal(names, []string{"LF_DATABSE_URL", "LF_OPERATOR_TOKN"}) || strings.Contains(stderr.String(), "hunter2") {
		t.Errorf("names %v in %s", names, &stderr)
	}

	// Every variable that the command reads must be known.
	files, _ := filepath.Glob("*.go")
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`"(LF_[A-Z0-9_]+)"`).FindAllStringSubmatch(string(src), -1) {
			if !slices.Contains(knownVariables, m[1]) {
				t.Errorf("%s reads %s, which is not in knownVariables", file, m[1])
			}
		}
	}
}
