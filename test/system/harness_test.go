// Package system tests the built binary from the outside, over HTTP, including crashes.
//
//	LF_SYSTEM_BINARY=$PWD/bin/ledgerforge go test ./test/system -v
package system

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const operatorToken = "system-test-operator-token-0123456789abcdef"

type server struct {
	t      *testing.T
	binary string
	dbURL  string
	addr   string
	client *http.Client

	mu  sync.Mutex
	cmd *exec.Cmd
	log *os.File
}

func newServer(t *testing.T) *server {
	t.Helper()
	binary, admin := os.Getenv("LF_SYSTEM_BINARY"), os.Getenv("LF_TEST_DATABASE_URL")
	if binary == "" || admin == "" {
		t.Skip("set LF_SYSTEM_BINARY and LF_TEST_DATABASE_URL to run system tests")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	name := fmt.Sprintf("lfs_%d", time.Now().UnixNano())
	adminExec := func(sql string) error {
		conn, err := pgx.Connect(ctx, admin)
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		_, err = conn.Exec(ctx, sql)
		return err
	}
	if err := adminExec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	logFile, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := &server{
		t: t, binary: binary, dbURL: u.String(), addr: addr, log: logFile,
		client: &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 256}},
	}
	t.Cleanup(func() {
		s.kill()
		if t.Failed() {
			if out, err := os.ReadFile(logFile.Name()); err == nil {
				t.Logf("last server output:\n%s", tail(out, 6000))
			}
		}
		logFile.Close()
		if err := adminExec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)"); err != nil {
			t.Logf("drop %s: %v", name, err)
		}
	})
	s.start()
	return s
}

func tail(b []byte, n int) []byte { return b[max(0, len(b)-n):] }

func (s *server) start() {
	s.t.Helper()
	s.mu.Lock()
	cmd := exec.Command(s.binary, "serve")
	cmd.Env = append(os.Environ(),
		"LF_DATABASE_URL="+s.dbURL, "LF_LISTEN="+s.addr, "LF_OPERATOR_TOKEN="+operatorToken,
		"LF_LOG_LEVEL=warn", "LF_MAX_CONNS=40", "LF_RATE_LIMIT_RPS=1000000",
		"LF_SIGNING_KEY=AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	cmd.Stdout, cmd.Stderr = s.log, s.log
	err := cmd.Start()
	s.cmd = cmd
	s.mu.Unlock()
	if err != nil {
		s.t.Fatalf("start server: %v", err)
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if resp, err := s.client.Get("http://" + s.addr + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
	}
	s.t.Fatal("server did not become ready in 30 seconds")
}

// kill sends SIGKILL: no shutdown code runs.
func (s *server) kill() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(syscall.SIGKILL)
		_ = s.cmd.Wait()
		s.cmd = nil
	}
}

type caller struct {
	s     *server
	token string
	ws    string // operator only
	actAs string // operator only: base64url JSON of the person it acts for
}

type response struct {
	status int
	body   map[string]any
}

func (r response) code() string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (r response) str(path string) string {
	var v any = r.body
	for _, p := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = m[p]
	}
	str, _ := v.(string)
	return str
}

// do returns an error only when no complete response arrived, so the outcome is unknown.
func (c caller) do(method, path string, in any) (response, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return response{}, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://"+c.s.addr+path, body)
	if err != nil {
		return response{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.ws != "" {
		req.Header.Set("LedgerForge-Workspace", c.ws)
	}
	if c.actAs != "" {
		req.Header.Set("LedgerForge-Act-As", c.actAs)
	}
	resp, err := c.s.client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return response{}, err
	}
	out := response{status: resp.StatusCode, body: map[string]any{}}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out.body); err != nil {
			return response{}, fmt.Errorf("%s %s: %d with invalid JSON %q", method, path, resp.StatusCode, raw)
		}
	}
	return out, nil
}

// must fails the test unless the call returns one of the given statuses.
func (c caller) must(method, path string, in any, statuses ...int) response {
	c.s.t.Helper()
	r, err := c.do(method, path, in)
	if err != nil {
		c.s.t.Fatalf("%s %s: %v", method, path, err)
	}
	for _, want := range statuses {
		if r.status == want {
			return r
		}
	}
	c.s.t.Fatalf("%s %s: got %d %v, want %v", method, path, r.status, r.body, statuses)
	return response{}
}

type obj = map[string]any

type world struct {
	op           caller // the bare operator, which cannot move money
	person       caller // the operator acting for a named person
	ledger       string
	bank, vendor string
}

// newWorld creates a workspace with an unbounded funding account.
func newWorld(s *server) world {
	op := caller{s: s, token: operatorToken}
	op.ws = op.must("POST", "/v2/operator/workspaces", obj{"name": "system test"}, 201).str("id")
	op.must("PUT", "/v2/assets/USD", obj{"scale": 2}, 200, 201)
	person := op
	raw, err := json.Marshal(obj{"id": "tester", "name": "System Tester", "scopes": []string{"ledger:read", "transfers:read", "transfers:write"}})
	if err != nil {
		s.t.Fatal(err)
	}
	person.actAs = base64.RawURLEncoding.EncodeToString(raw)
	w := world{op: op, person: person, ledger: op.must("POST", "/v2/ledgers", obj{"name": "main"}, 201).str("id")}
	w.bank = w.account("bank", true)
	w.vendor = w.account("vendor", false)
	return w
}

func (w world) account(name string, unbounded bool) string {
	return w.op.must("POST", "/v2/accounts", obj{"ledger_id": w.ledger, "asset": "USD", "name": name, "unbounded": unbounded}, 201).str("id")
}

func (w world) fund(account, amount, ref string) {
	w.person.must("POST", "/v2/transfers", obj{"reference": ref, "source": w.bank, "destination": account, "asset": "USD", "amount": amount}, 201)
}

// agent creates an agent with a policy, optionally under a parent, and returns it as a caller.
func (w world) agent(parent string, policy obj) (caller, string) {
	in := obj{"kind": "agent", "name": "worker", "scopes": []string{"ledger:read", "transfers:read", "transfers:write"}, "policy": policy}
	if parent != "" {
		in["parent_id"] = parent
	}
	id := w.op.must("POST", "/v2/agents", in, 201).str("id")
	key := w.op.must("POST", "/v2/agents/"+id+"/keys", obj{"name": "test"}, 201).str("secret")
	return caller{s: w.op.s, token: key}, id
}

func (w world) balance(account, field string) *big.Int {
	w.op.s.t.Helper()
	v, ok := new(big.Int).SetString(w.op.must("GET", "/v2/accounts/"+account, nil, 200).str("balances."+field), 10)
	if !ok {
		w.op.s.t.Fatalf("account %s has no %s", account, field)
	}
	return v
}

// verify waits for sealing to catch up, then requires a clean audit.
func (w world) verify() {
	t := w.op.s.t
	t.Helper()
	var r response
	for deadline := time.Now().Add(45 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		r = w.op.must("POST", "/v2/audit/verify", obj{}, 200)
		pending, _ := r.body["pending"].(float64)
		findings, _ := r.body["findings"].([]any)
		if len(findings) > 0 {
			t.Fatalf("audit found problems: %v", findings)
		}
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v events still unsealed after 45 seconds", pending)
		}
	}
	if r.body["ok"] != true {
		t.Fatalf("audit is not ok: %v", r.body)
	}
	t.Logf("audit clean: %v entries replayed, %v events and %v checkpoints checked",
		r.body["entries_replayed"], r.body["events_checked"], r.body["checkpoints_checked"])
}
