package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
	"github.com/devaccuracy/ledgerforge/v2/internal/proof"
	"github.com/devaccuracy/ledgerforge/v2/internal/store/storetest"
)

const testOperatorToken = "operator-token-0123456789-0123456789"

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// startServe runs the serve command until the test ends and returns its base URL.
func startServe(t *testing.T, env map[string]string, open func(context.Context, config) (services, error)) string {
	t.Helper()
	return startServeWith(t, env, &app{open: open})
}

func startServeWith(t *testing.T, env map[string]string, a *app, flags ...string) string {
	t.Helper()
	env["LF_LISTEN"] = "127.0.0.1:0"
	log := &syncBuffer{}
	a.getenv, a.stdout, a.stderr = func(k string) string { return env[k] }, io.Discard, log
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- a.run(ctx, append([]string{"serve"}, flags...)) }()
	t.Cleanup(func() {
		stop()
		if code := <-done; code != exitOK {
			t.Errorf("serve exited %d: %s", code, log)
		}
	})
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		for line := range strings.Lines(log.String()) {
			var entry struct{ Msg, Address string }
			if json.Unmarshal([]byte(line), &entry) == nil && entry.Msg == "listening" {
				return "http://" + entry.Address
			}
		}
	}
	t.Fatalf("serve does not listen: %s", log)
	return ""
}

type client struct {
	t     *testing.T
	base  string
	token string
	ws    string // sent as LedgerForge-Workspace
}

// do sends a request and decodes the reply into a map.
func (c client) do(method, path, body string, want int) map[string]any {
	c.t.Helper()
	r, err := http.NewRequest(method, c.base+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+c.token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if c.ws != "" {
		r.Header.Set("LedgerForge-Workspace", c.ws)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		c.t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, want, data)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		c.t.Fatalf("%s %s: %s", method, path, data)
	}
	return out
}

func TestServeAppliesItsOptions(t *testing.T) {
	c := newCLI()
	c.fake.Key("all", domain.AllScopes...)
	fake := func(context.Context, config) (services, error) {
		return services{ledger: c.fake, agents: c.fake, audit: c.fake, webhooks: c.fake,
			ready:   func(context.Context) error { return nil },
			migrate: func(context.Context) ([]string, error) { return nil, nil }, close: func() {}}, nil
	}
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	limited := client{t: t, token: "all", base: startServe(t, map[string]string{"LF_DATABASE_URL": "x", "LF_RATE_LIMIT_RPS": "0.001"}, fake)}
	limited.do("POST", "/mcp", ping, 200)
	limited.do("GET", "/v2/me", "", 429)
	limited.token = testOperatorToken
	limited.do("GET", "/v2/operator/workspaces", "", 401) // no operator token is configured

	open := client{t: t, token: "all", base: startServe(t, map[string]string{"LF_DATABASE_URL": "x", "LF_MCP_ENABLED": "false", "LF_OPERATOR_TOKEN": testOperatorToken}, fake)}
	open.do("POST", "/mcp", ping, 404)
	for range 5 {
		open.do("GET", "/v2/me", "", 200)
	}
	open.token = testOperatorToken
	open.do("GET", "/v2/operator/workspaces", "", 200)
}

// The address on the internet refuses the operator, and only it believes the host's header.
func TestServeKeepsTheOperatorPrivate(t *testing.T) {
	c := newCLI()
	c.fake.Key("all", domain.AllScopes...)
	a := &app{open: func(context.Context, config) (services, error) {
		return services{ledger: c.fake, agents: c.fake, audit: c.fake, webhooks: c.fake,
			ready:   func(context.Context) error { return nil },
			migrate: func(context.Context) ([]string, error) { return nil, nil }, close: func() {}}, nil
	}}
	public := startServeWith(t, map[string]string{"LF_DATABASE_URL": "x", "LF_OPERATOR_TOKEN": testOperatorToken, "LF_OPERATOR_LISTEN": "127.0.0.1:0",
		"LF_CLIENT_IP_HEADER": "X-Host-Client", "LF_RATE_LIMIT_RPS": "0.001"}, a)
	private := ""
	for line := range strings.Lines(a.stderr.(*syncBuffer).String()) {
		var entry struct{ Msg, Address string }
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Msg == "listening for the operator" {
			private = "http://" + entry.Address
		}
	}
	get := func(base, path, token, address string, want int) {
		t.Helper()
		r, err := http.NewRequest("GET", base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Host-Client", address)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s%s from %s = %d, want %d", base, path, address, resp.StatusCode, want)
		}
	}
	get(public, "/v2/operator/workspaces", testOperatorToken, "203.0.113.1", 401)
	get(public, "/metrics", testOperatorToken, "203.0.113.2", 401)
	get(public, "/v2/me", "wrong", "203.0.113.2", 429)
	get(private, "/v2/operator/workspaces", testOperatorToken, "203.0.113.1", 200)
	// The private address goes by the connection, whatever the header says.
	get(private, "/v2/me", "wrong", "203.0.113.3", 401)
	get(private, "/v2/me", "wrong", "203.0.113.4", 429)
	get(public, "/v2/me", "all", "203.0.113.5", 200)
	get(private, "/v2/me", "all", "203.0.113.5", 429) // one limit for both addresses
}

// The real server on a real database: the operator token, MCP and all three workers. While a
// webhook endpoint hangs, scheduled transfers must still run and events must still be sealed.
func TestServeEndToEnd(t *testing.T) {
	db := storetest.New(t)
	hit, release := make(chan struct{}, 100), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hit <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)

	base := startServe(t, map[string]string{"LF_DATABASE_URL": db.Pool.Config().ConnString(), "LF_OPERATOR_TOKEN": testOperatorToken,
		"LF_WEBHOOK_ALLOW_PRIVATE": "true", "LF_MAX_CONNS": "4"}, open)
	t.Cleanup(func() { close(release) }) // before serve stops, which waits for the delivery
	op := client{t: t, base: base, token: testOperatorToken}
	op.ws = op.do("POST", "/v2/operator/workspaces", `{"name":"e2e"}`, 201)["id"].(string)
	op.do("PUT", "/v2/assets/USD", `{"scale":2}`, 200)
	ledger := op.do("POST", "/v2/ledgers", `{"name":"main"}`, 201)["id"].(string)
	op.do("POST", "/v2/accounts", `{"ledger_id":"`+ledger+`","asset":"USD","name":"Bank","code":"bank","unbounded":true}`, 201)
	op.do("POST", "/v2/accounts", `{"ledger_id":"`+ledger+`","asset":"USD","name":"Cash","code":"cash"}`, 201)
	agent := op.do("POST", "/v2/agents", `{"name":"payer","scopes":["transfers:read","transfers:write"],"policy":{"rules":[{"asset":"USD"}]}}`, 201)["id"].(string)
	key := op.do("POST", "/v2/agents/"+agent+"/keys", `{"name":"e2e"}`, 201)["secret"].(string)
	op.do("POST", "/v2/webhooks", `{"url":"`+slow.URL+`","event_types":[]}`, 201)

	payer := client{t: t, base: base, token: key}
	call := func(tool, args string) map[string]any {
		t.Helper()
		reply := payer.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`, 200)
		result, _ := reply["result"].(map[string]any)
		out, _ := result["structuredContent"].(map[string]any)
		if out == nil || result["isError"] == true {
			t.Fatalf("%s: %v", tool, reply)
		}
		return out
	}
	if me := call("whoami", `{}`); me["can_pay"] != true {
		t.Errorf("whoami: %v", me)
	}
	if out := call("create_transfer", `{"reference":"now","source":"@bank","destination":"@cash","asset":"USD","amount":"100","rationale":"test"}`); out["outcome"] != "posted" {
		t.Errorf("payment: %v", out)
	}
	select {
	case <-hit:
	case <-time.After(20 * time.Second):
		t.Fatal("no webhook was delivered")
	}
	start := time.Now()
	at := start.Add(time.Second).UTC().Format(time.RFC3339Nano)
	if out := call("create_transfer", `{"reference":"later","source":"@bank","destination":"@cash","asset":"USD","amount":"5","rationale":"test","execute_at":"`+at+`"}`); out["outcome"] != "scheduled" {
		t.Fatalf("schedule: %v", out)
	}
	for {
		status := payer.do("GET", "/v2/transfers/ref:later", "", 200)["status"]
		unsealed := op.do("GET", "/v2/audit/status", "", 200)["unsealed"]
		if status == "posted" && unsealed == 0.0 {
			break
		}
		// One attempt may take 10 seconds, so a job that waited for it would be later than this.
		if time.Since(start) > 8*time.Second {
			t.Fatalf("while a webhook hangs, the transfer is %v and %v events are unsealed", status, unsealed)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func signingKey(t *testing.T) (seed, public string) {
	t.Helper()
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	s, err := proof.NewSigner(raw)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw), proof.EncodePublicKey(s.PublicKey())
}

func TestDemoThenVerifyThenRotateKeys(t *testing.T) {
	ctx := context.Background()
	oldSeed, oldPublic := signingKey(t)
	newSeed, _ := signingKey(t)
	env := map[string]string{"LF_DATABASE_URL": storetest.New(t).Pool.Config().ConnString(), "LF_SIGNING_KEY": oldSeed}
	var stdout, stderr bytes.Buffer
	run := func(want int, args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		a := &app{getenv: func(k string) string { return env[k] }, stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr, open: open}
		if got := a.run(ctx, args); got != want {
			t.Fatalf("%v exited %d, want %d\n%s%s", args, got, want, &stdout, &stderr)
		}
		return strings.TrimSpace(stdout.String())
	}
	run(exitUsage, "verify")
	if !strings.Contains(stderr.String(), "no workspaces") {
		t.Errorf("an empty database: %s", &stderr)
	}
	ws := run(exitOK, "demo")
	if !strings.HasPrefix(ws, "wsp_") || !strings.Contains(stderr.String(), "lfk_") {
		t.Fatalf("demo printed %q and %s", ws, &stderr)
	}
	run(exitPending, "verify")

	c, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	s, err := open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if n, err := s.audit.Seal(ctx, 1000); err != nil || n == 0 {
		t.Fatalf("sealed %d: %v", n, err)
	}
	if out := run(exitOK, "verify", "--workspace", ws); !strings.Contains(out, "findings: 0") || strings.Contains(out, " 0 transfers") {
		t.Errorf("verify: %s", out)
	}

	page, err := s.ledger.ListTransfers(ctx, operator(ws), domain.TransferFilter{Status: domain.StatusPosted})
	if err != nil || len(page.Data) == 0 {
		t.Fatalf("transfers: %d %v", len(page.Data), err)
	}
	receipts, err := s.audit.TransferReceipts(ctx, operator(ws), page.Data[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(receipts)
	file := filepath.Join(t.TempDir(), "receipts.json")
	write(t, file, string(data))

	env["LF_SIGNING_KEY"] = newSeed
	run(exitFailed, "verify")
	run(exitFailed, "receipt", "verify", file)
	env["LF_TRUSTED_KEYS"] = " " + oldPublic + ", "
	run(exitOK, "verify")
	run(exitOK, "receipt", "verify", file)
	env["LF_TRUSTED_KEYS"] = "AAAA"
	run(exitUsage, "verify")
	if !strings.Contains(stderr.String(), "LF_TRUSTED_KEYS") {
		t.Errorf("a bad key: %s", &stderr)
	}
	run(exitFailed, "receipt", "verify", file)
	if !strings.Contains(stderr.String(), "LF_TRUSTED_KEYS") {
		t.Errorf("a bad key: %s", &stderr)
	}
}

func TestDemoArguments(t *testing.T) {
	c := newCLI()
	c.want(t, 2, "demo", "extra")
	c.want(t, 2, "demo", "--nope")
	if calls := c.fake.Calls(); len(calls) != 0 {
		t.Errorf("calls %v", calls)
	}
	// Seeding stops at the first error, and an existing workspace is used instead of a new one.
	c.fake.Errors["ActAsHuman"] = domain.NotFound("workspace", "wsp_9")
	c.want(t, 1, "demo", "--workspace", "wsp_9")
	if calls := c.fake.Calls(); len(calls) != 1 || calls[0].Method != "ActAsHuman" || calls[0].Actor.WorkspaceID != "wsp_9" || c.out.Len() != 0 {
		t.Errorf("calls %v, stdout %q", calls, &c.out)
	}
}

func TestImportArguments(t *testing.T) {
	c := newCLI()
	c.want(t, 2, "import-v1")
	c.want(t, 2, "import-v1", "--workspace", "wsp_1") // no v1 URL
	c.env["LF_V1_DATABASE_URL"] = "postgres://v1:hunter2@127.0.0.1:1/v1?connect_timeout=2"
	c.want(t, 2, "import-v1") // no workspace
	c.want(t, 2, "import-v1", "--workspace", "wsp_1", "extra")
	c.want(t, 1, "import-v1", "--workspace", "wsp_1")
	if got := c.err.String(); !strings.Contains(got, "LF_V1_DATABASE_URL") || strings.Contains(got, "hunter2") {
		t.Errorf("stderr %s", got)
	}
	if calls := c.fake.Calls(); len(calls) != 0 {
		t.Errorf("calls %v", calls)
	}
}
