package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/servicetest"
)

type cli struct {
	fake     *servicetest.Fake
	env      map[string]string
	openErr  error
	out, err bytes.Buffer
	closed   bool
}

func newCLI() *cli {
	return &cli{fake: servicetest.New(), env: map[string]string{"LF_DATABASE_URL": "postgres://unused"}}
}

func (c *cli) run(ctx context.Context, args ...string) int {
	c.out.Reset()
	c.err.Reset()
	a := &app{getenv: func(k string) string { return c.env[k] }, stdin: strings.NewReader(""), stdout: &c.out, stderr: &c.err,
		open: func(context.Context, config) (services, error) {
			return services{ledger: c.fake, agents: c.fake, audit: c.fake, webhooks: c.fake,
				ready:   func(context.Context) error { return nil },
				migrate: func(context.Context) ([]string, error) { return []string{"0001_init.sql"}, nil },
				close:   func() { c.closed = true }}, c.openErr
		}}
	return a.run(ctx, args)
}

func (c *cli) want(t *testing.T, code int, args ...string) {
	t.Helper()
	if got := c.run(context.Background(), args...); got != code {
		t.Errorf("%v exited %d, want %d\nstdout: %s\nstderr: %s", args, got, code, &c.out, &c.err)
	}
}

func TestUsage(t *testing.T) {
	c := newCLI()
	c.want(t, 2)
	c.want(t, 0, "help")
	c.want(t, 0, "version")
	c.want(t, 0, "verify", "-h")
	c.want(t, 2, "nonsense")
	c.want(t, 2, "workspace")
	c.want(t, 2, "workspace", "delete")
	c.want(t, 2, "version", "extra")
	c.want(t, 2, "verify", "--nope")
	c.want(t, 2, "workspace", "create")
	c.want(t, 2, "agent", "create", "--name", "x")
	c.want(t, 2, "audit", "export", "--what", "everything")
	c.want(t, 2, "audit", "export", "--what", "events")
	c.want(t, 2, "receipt", "verify")
	c.want(t, 0, "migrate")
	if !strings.Contains(c.out.String(), "0001_init.sql") || !c.closed {
		t.Errorf("migrate: %s", &c.out)
	}
}

func TestConfig(t *testing.T) {
	load := func(env map[string]string) (config, error) {
		return loadConfig(func(k string) string { return env[k] })
	}
	c, err := load(map[string]string{"LF_DATABASE_URL": "x"})
	if err != nil || c.listen != ":8420" || !c.mcpEnabled || c.webhookAllowPrivate || c.rateLimit != 0 {
		t.Errorf("defaults %+v %v", c, err)
	}
	c, err = load(map[string]string{"LF_DATABASE_URL": "x", "LF_LISTEN": ":1", "LF_OPERATOR_TOKEN": strings.Repeat("a", 32), "LF_MAX_CONNS": "5",
		"LF_LOG_LEVEL": "debug", "LF_MCP_ENABLED": "false", "LF_WEBHOOK_ALLOW_PRIVATE": "true", "LF_RATE_LIMIT_RPS": "2.5"})
	if err != nil || c.maxConns != 5 || c.logLevel != slog.LevelDebug || c.mcpEnabled || !c.webhookAllowPrivate || c.rateLimit != 2.5 {
		t.Errorf("values %+v %v", c, err)
	}
	for name, value := range map[string]string{"LF_DATABASE_URL": "", "LF_OPERATOR_TOKEN": "short-secret", "LF_MAX_CONNS": "0",
		"LF_LOG_LEVEL": "loud", "LF_MCP_ENABLED": "maybe", "LF_RATE_LIMIT_RPS": "NaN"} {
		env := map[string]string{"LF_DATABASE_URL": "x"}
		env[name] = value
		if _, err := load(env); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "short-secret") {
			t.Errorf("%s=%q: %v", name, value, err)
		}
	}
}

func TestCreate(t *testing.T) {
	c := newCLI()
	c.fake.Results["CreateWorkspace"] = domain.Workspace{ID: "wsp_1", Name: "acme"}
	c.want(t, 0, "workspace", "create", "--name", "acme")
	if c.out.String() != "wsp_1\n" {
		t.Errorf("stdout %q", &c.out)
	}

	policy := filepath.Join(t.TempDir(), "policy.json")
	write(t, policy, `{"rules":[{"asset":"USD"}]}`)
	c.fake.Results["CreatePrincipal"] = domain.Principal{ID: "prn_1", Kind: domain.PrincipalAgent, Name: "buyer"}
	c.fake.Results["CreateKey"] = domain.APIKey{Secret: "lfk_x_y"}
	c.want(t, 0, "agent", "create", "--workspace", "wsp_1", "--name", "buyer", "--scopes", "transfers:write, ledger:read", "--policy", policy, "--expires-in", "1h")
	if c.out.String() != "lfk_x_y\n" {
		t.Errorf("stdout %q", &c.out)
	}
	call, _ := c.fake.Last("CreatePrincipal")
	want := domain.CreatePrincipal{Kind: "agent", Name: "buyer", Scopes: []string{"transfers:write", "ledger:read"}, Policy: &domain.PolicyDocument{Rules: []domain.Rule{{Asset: "USD"}}}}
	if !reflect.DeepEqual(call.Args[0], want) || !call.Actor.Operator || call.Actor.WorkspaceID != "wsp_1" {
		t.Errorf("call %+v", call)
	}
	if call, _ := c.fake.Last("CreateKey"); call.Args[1].(domain.CreateKey).ExpiresAt == nil {
		t.Error("the key does not expire")
	}

	write(t, policy, `{"rules":[],"max":1}`)
	c.want(t, 1, "agent", "create", "--workspace", "wsp_1", "--name", "buyer", "--policy", policy)
	c.fake.Errors["CreateKey"] = errors.New("down")
	c.want(t, 1, "agent", "create", "--workspace", "wsp_1", "--name", "buyer")
	if !strings.Contains(c.err.String(), "prn_1 was created") {
		t.Errorf("stderr %s", &c.err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyExitCodes(t *testing.T) {
	c := newCLI()
	c.fake.Results["ListWorkspaces"] = domain.Page[domain.Workspace]{Data: []domain.Workspace{{ID: "wsp_1"}}}
	c.fake.Results["GetWorkspace"] = domain.Workspace{ID: "wsp_1"}
	finding := []domain.Finding{{Kind: "hash", Subject: "evt_1", Message: "changed"}}
	for _, tc := range []struct {
		report domain.AuditReport
		code   int
	}{
		{domain.AuditReport{OK: true}, 0},
		{domain.AuditReport{Findings: finding}, 1},
		{domain.AuditReport{Findings: finding, Pending: 2}, 1},
		{domain.AuditReport{OK: true, Pending: 2}, 3},
		{domain.AuditReport{OK: false}, 1},
	} {
		c.fake.Results["Verify"] = tc.report
		c.want(t, tc.code, "verify")
		c.want(t, tc.code, "verify", "--json", "--workspace", "wsp_1")
		var reports []map[string]any
		if err := json.Unmarshal(c.out.Bytes(), &reports); err != nil || reports[0]["workspace_id"] != "wsp_1" {
			t.Errorf("json %s", &c.out)
		}
	}

	c.fake.Results["Verify"] = domain.AuditReport{OK: true}
	anchor := filepath.Join(t.TempDir(), "anchor.json")
	c.want(t, 2, "verify", "--anchor", anchor)
	for _, bad := range []string{"{}", "[]", "x"} {
		write(t, anchor, bad)
		c.want(t, 2, "verify", "--anchor", anchor)
	}
	write(t, anchor, `[{"workspace_id":"wsp_1","to_seq":4,"created_at":"2026-01-01T00:00:00Z"}]`)
	c.want(t, 0, "verify", "--anchor", anchor)
	if call, _ := c.fake.Last("Verify"); len(call.Args[0].([]domain.Checkpoint)) != 1 {
		t.Errorf("anchor %v", call.Args)
	}
	write(t, anchor, `[{"workspace_id":"wsp_gone","to_seq":4,"created_at":"2026-01-01T00:00:00Z"}]`)
	c.want(t, 1, "verify", "--anchor", anchor)
	c.want(t, 2, "verify", "--anchor", anchor, "--workspace", "wsp_1")

	c.fake.Errors["Verify"] = errors.New("timeout")
	c.want(t, 2, "verify")
	c.openErr = errors.New("no database")
	c.want(t, 2, "verify")
	c.env = nil
	c.want(t, 2, "verify")
}

func TestAuditExport(t *testing.T) {
	c := newCLI()
	c.fake.Results["GetWorkspace"] = domain.Workspace{ID: "wsp_1"}
	c.fake.Results["ListCheckpoints"] = domain.Page[domain.Checkpoint]{Data: []domain.Checkpoint{{WorkspaceID: "wsp_1", ToSeq: 9}, {WorkspaceID: "wsp_1", ToSeq: 4}}}
	c.want(t, 0, "audit", "export", "--workspace", "wsp_1")
	var got []domain.Checkpoint
	if err := json.Unmarshal(c.out.Bytes(), &got); err != nil || len(got) != 2 || got[0].ToSeq != 4 {
		t.Errorf("checkpoints %s", &c.out)
	}
	c.fake.Results["ListEvents"] = domain.Page[domain.Event]{Data: []domain.Event{{ID: "evt_2", Payload: json.RawMessage(`{"a":"\u003c"}`)}, {ID: "evt_1", Payload: json.RawMessage(`{}`)}}}
	c.want(t, 0, "audit", "export", "--workspace", "wsp_1", "--what", "events")
	if lines := strings.Split(strings.TrimSpace(c.out.String()), "\n"); len(lines) != 2 || !strings.Contains(lines[0], `{"a":"\u003c"}`) {
		t.Errorf("events %s", &c.out)
	}
}

func TestAuditResume(t *testing.T) {
	c := newCLI()
	c.want(t, 2, "audit", "resume")
	c.fake.Results["ResumeSealing"] = domain.SealingResume{Problem: "the chain went back", StoppedAt: new(time.Now()), RememberedSeq: 9, RememberedHash: "aa", CurrentSeq: 4, CurrentHash: "bb"}
	c.want(t, 0, "audit", "resume", "--workspace", "wsp_1")
	for _, want := range []string{"the chain went back", "event 9, hash aa", "event 4, hash bb"} {
		if !strings.Contains(c.out.String(), want) {
			t.Errorf("%q is missing from %s", want, &c.out)
		}
	}
	c.fake.Results["ResumeSealing"] = domain.SealingResume{CurrentSeq: 4, CurrentHash: "bb"}
	c.want(t, 0, "audit", "resume", "--workspace", "wsp_1")
	if out := c.out.String(); !strings.Contains(out, "sealing had not stopped") || strings.Contains(out, "remembered") || !strings.Contains(out, "event 4, hash bb") {
		t.Errorf("without a stop: %s", out)
	}
	if call, ok := c.fake.Last("ResumeSealing"); !ok || call.Actor.WorkspaceID != "wsp_1" {
		t.Errorf("%+v", call)
	}
}

func TestSplitReceipts(t *testing.T) {
	for in, want := range map[string]int{`{"version":"x"}`: 1, `[{},{}]`: 2, `{"data":[{}],"next_cursor":""}`: 1, `[]`: 0, `{"data":[]}`: 0, `{"data":[{}],"event":{}}`: 0, `x`: 0, ``: 0} {
		got, err := splitReceipts([]byte(in))
		if len(got) != want || (err != nil) != (want == 0) {
			t.Errorf("%q: %d %v", in, len(got), err)
		}
	}
	file := filepath.Join(t.TempDir(), "r.json")
	write(t, file, `{"version":"x"}`)
	c := newCLI()
	c.want(t, 1, "receipt", "verify", file, "--public-key", "AAAA")
	c.want(t, 1, "receipt", "verify", file+"missing")
}

func TestShutdownFinishesRequests(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, finish := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-finish
		if r.Context().Err() != nil {
			t.Error("the request was cancelled")
		}
		_, _ = io.WriteString(w, "done")
	})
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serveHTTP(ctx, ln, h, slog.New(slog.DiscardHandler), 5*time.Second) }()
	body := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			body <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		body <- string(b)
	}()
	<-started
	stop()
	select {
	case err := <-served:
		t.Fatalf("stopped before the request finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(finish)
	if got := <-body; got != "done" {
		t.Errorf("body %q", got)
	}
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func TestServeCommand(t *testing.T) {
	c := newCLI()
	c.env["LF_LISTEN"] = "127.0.0.1:0"
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if code := c.run(ctx, "serve"); code != 0 || !strings.Contains(c.err.String(), `"msg":"stopped"`) {
		t.Errorf("exit %d: %s", code, &c.err)
	}
	c.env["LF_LISTEN"] = "nowhere:x"
	c.want(t, 1, "serve")
}

func TestWorkerLoop(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var waits []time.Duration
	step := 0
	results := []struct {
		n   int
		err error
	}{{100, nil}, {3, nil}, {0, nil}, {0, errors.New("a")}, {0, errors.New("b")}, {0, errors.New("c")}, {1, nil}, {0, errors.New("d")}, {0, nil}}
	j := job{"test", 7, func(_ context.Context, limit int) (int, error) {
		if limit != 7 {
			t.Errorf("limit %d", limit)
		}
		r := results[step]
		step++
		if r.err != nil && r.err.Error() == "b" {
			panic("b")
		}
		return r.n, r.err
	}}
	loop(ctx, ctx, slog.New(slog.DiscardHandler), j, func(_ context.Context, d time.Duration) {
		waits = append(waits, d)
		if step == len(results) {
			stop()
		}
	})
	want := []time.Duration{time.Second, time.Second, 2 * time.Second, 4 * time.Second, time.Second, time.Second}
	if len(waits) != len(want) {
		t.Fatalf("waits %v", waits)
	}
	for i, w := range want {
		if waits[i] < w*3/4 || waits[i] > w*5/4 {
			t.Errorf("wait %d was %v, want about %v", i, waits[i], w)
		}
	}
	if d := backoff(1000); d > maxBackoff*5/4 || d < maxBackoff/2 {
		t.Errorf("backoff %v", d)
	}
}

func TestWorkersFinishTheirBatch(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	var finished atomic.Bool
	runWorkers(ctx, slog.New(slog.DiscardHandler), []job{{"slow", 1, func(work context.Context, _ int) (int, error) {
		stop()
		time.Sleep(20 * time.Millisecond)
		finished.Store(work.Err() == nil)
		return 1, nil
	}}})
	if !finished.Load() {
		t.Error("the batch was cancelled or abandoned")
	}
}

func TestAllServersStopTogether(t *testing.T) {
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	a, b := listen(), listen()
	done := make(chan error, 1)
	go func() {
		done <- serveAll(context.Background(), []server{{a, http.NotFoundHandler()}, {b, http.NotFoundHandler()}}, slog.New(slog.DiscardHandler), time.Second)
	}()
	for _, ln := range []net.Listener{a, b} {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	_ = a.Close() // one server fails
	select {
	case err := <-done:
		if err == nil {
			t.Error("the failure was not reported")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the other server kept running")
	}
}

func TestTheOperatorAddressNeedsAToken(t *testing.T) {
	env := map[string]string{"LF_DATABASE_URL": "x", "LF_OPERATOR_LISTEN": ":1"}
	if _, err := loadConfig(func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), "LF_OPERATOR_LISTEN") {
		t.Errorf("got %v", err)
	}
}
