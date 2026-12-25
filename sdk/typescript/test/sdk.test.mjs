import assert from "node:assert/strict";
import { createHmac } from "node:crypto";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { after, before, beforeEach, test } from "node:test";
import { ConnectionError, LedgerForge, LedgerForgeError, fromMinorUnits, toMinorUnits, verifyCheckpoint, verifyReceipt, verifyWebhook } from "../dist/index.js";

let server, lf, requests, replies;
const reply = (status, body, headers = {}) => replies.push({ status, body, headers });
const refusal = (status, code, details = {}) => reply(status, { error: { code, message: "no", details, request_id: "req_1" } });

before(async () => {
  server = createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    requests.push({ method: req.method, url: req.url, body: body && JSON.parse(body), auth: req.headers.authorization });
    const r = replies.shift() ?? { status: 200, body: { data: [], next_cursor: "" }, headers: {} };
    if (r.status === 0) return req.socket.destroy();
    res.writeHead(r.status, r.headers).end(typeof r.body === "string" ? r.body : r.body && JSON.stringify(r.body));
  });
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  lf = new LedgerForge({ baseUrl: `http://127.0.0.1:${server.address().port}/`, apiKey: "lfk_x" });
});
after(() => { server.closeAllConnections(); server.close(); });
beforeEach(() => { requests = []; replies = []; });

test("every method calls its endpoint", async () => {
  const payment = { reference: "r", source: "@a", destination: "@b", asset: "USD", amount: "1250" };
  const calls = [
    [() => lf.me(), "GET /v2/me"],
    [() => lf.transfers.create(payment), "POST /v2/transfers", payment],
    [() => lf.transfers.hold(payment), "POST /v2/transfers", { ...payment, mode: "hold" }],
    [() => lf.transfers.preview(payment), "POST /v2/transfers/preview", payment],
    [() => lf.transfers.capture("t1", { reference: "c", keep_open: true }), "POST /v2/transfers/t1/capture", { reference: "c", keep_open: true }],
    [() => lf.transfers.release("t1"), "POST /v2/transfers/t1/release"],
    [() => lf.transfers.reverse("t1", { reference: "x" }), "POST /v2/transfers/t1/reverse", { reference: "x" }],
    [() => lf.transfers.get("t1"), "GET /v2/transfers/t1"],
    [() => lf.transfers.getByReference("a/b?c"), "GET /v2/transfers/ref%3Aa%2Fb%3Fc"],
    [() => lf.transfers.list({ status: "held", limit: 5, cursor: undefined }), "GET /v2/transfers?status=held&limit=5"],
    [() => lf.accounts.create({ ledger_id: "l", asset: "USD", name: "n" }), "POST /v2/accounts", { ledger_id: "l", asset: "USD", name: "n" }],
    [() => lf.accounts.get("@cash"), "GET /v2/accounts/%40cash"],
    [() => lf.accounts.update("a1", { status: "frozen" }), "PATCH /v2/accounts/a1", { status: "frozen" }],
    [() => lf.accounts.balances("a1"), "GET /v2/accounts/a1/balances"],
    [() => lf.accounts.balances("a1", "2026-01-01T00:00:00Z"), "GET /v2/accounts/a1/balances?at=2026-01-01T00%3A00%3A00Z"],
    [() => lf.accounts.list({ search: "x y" }), "GET /v2/accounts?search=x+y"],
    [() => lf.accounts.listEntries("a1"), "GET /v2/accounts/a1/entries"],
    [() => lf.ledgers.create({ name: "n" }), "POST /v2/ledgers", { name: "n" }],
    [() => lf.ledgers.get("l1"), "GET /v2/ledgers/l1"],
    [() => lf.ledgers.list(), "GET /v2/ledgers"],
    [() => lf.agents.create({ name: "n" }), "POST /v2/agents", { name: "n" }],
    [() => lf.agents.get("p1"), "GET /v2/agents/p1"],
    [() => lf.agents.list({ kind: "agent" }), "GET /v2/agents?kind=agent"],
    [() => lf.agents.freeze("p1", "odd"), "POST /v2/agents/p1/freeze", { reason: "odd" }],
    [() => lf.agents.unfreeze("p1"), "POST /v2/agents/p1/unfreeze"],
    [() => lf.agents.revoke("p1"), "POST /v2/agents/p1/revoke"],
    [() => lf.keys.create("p1", { name: "k" }), "POST /v2/agents/p1/keys", { name: "k" }],
    [() => lf.keys.list("p1"), "GET /v2/agents/p1/keys"],
    [() => lf.keys.revoke("k1"), "DELETE /v2/keys/k1"],
    [() => lf.policies.get("p1"), "GET /v2/agents/p1/policy"],
    [() => lf.policies.put("p1", { rules: [] }), "PUT /v2/agents/p1/policy", { rules: [] }],
    [() => lf.policies.effective("p1"), "GET /v2/agents/p1/effective-policy"],
    [() => lf.approvals.get("x1"), "GET /v2/approvals/x1"],
    [() => lf.approvals.list({ status: "pending" }), "GET /v2/approvals?status=pending"],
    [() => lf.approvals.approve("x1", "ok"), "POST /v2/approvals/x1/approve", { reason: "ok" }],
    [() => lf.approvals.reject("x1"), "POST /v2/approvals/x1/reject", { reason: "" }],
    [() => lf.events.list({ type: "transfer.*" }), "GET /v2/events?type=transfer.*"],
    [() => lf.receipts.forTransfer("t1"), "GET /v2/transfers/t1/receipts"],
  ];
  for (const [call, want, body = ""] of calls) {
    requests = [];
    await call();
    assert.equal(requests.length, 1, want);
    assert.equal(`${requests[0].method} ${requests[0].url}`, want);
    assert.deepEqual(requests[0].body, body, want);
    assert.equal(requests[0].auth, "Bearer lfk_x");
  }
  reply(204);
  assert.equal(await lf.policies.delete("p1"), undefined);
});

test("errors carry code and details", async () => {
  refusal(403, "policy_daily_limit_exceeded", { remaining: "300" });
  await assert.rejects(lf.transfers.create({ reference: "r", legs: [] }), (e) =>
    e instanceof LedgerForgeError && e.status === 403 && e.code === "policy_daily_limit_exceeded" && e.isPolicyRefusal &&
    e.details.remaining === "300" && e.requestId === "req_1");
  assert.equal(requests.length, 1); // refusals are never retried
  reply(404, "<html>proxy</html>");
  await assert.rejects(lf.me(), (e) => e instanceof LedgerForgeError && e.status === 404);
});

test("retries only where it is safe", async () => {
  refusal(500, "internal"); reply(0); reply(200, { id: "t1" }, { "Idempotent-Replayed": "true" });
  const t = await lf.transfers.create({ reference: "r", legs: [] });
  assert.equal(t.id, "t1");
  assert.equal(t.replayed, true);
  assert.equal(requests.length, 3);
  assert.deepEqual(requests[0].body, requests[2].body);

  requests = []; refusal(500, "internal"); refusal(500, "internal"); refusal(500, "internal");
  await assert.rejects(lf.me(), LedgerForgeError);
  assert.equal(requests.length, 3);

  for (const call of [() => lf.transfers.capture("t"), () => lf.transfers.release("t"), () => lf.keys.create("p", { name: "k" }), () => lf.approvals.approve("a"), () => lf.accounts.update("a", {})]) {
    requests = []; replies = [];
    reply(0);
    await assert.rejects(call(), ConnectionError);
    refusal(500, "internal");
    await assert.rejects(call(), LedgerForgeError);
    assert.equal(requests.length, 2);
  }

  requests = []; replies = []; reply(0); reply(200, { id: "t1" });
  assert.equal((await lf.transfers.capture("t1", { reference: "c" })).id, "t1");
  assert.equal(requests.length, 2);

  requests = []; reply(429, { error: { code: "rate_limited", message: "", details: {} } }, { "Retry-After": "1" }); reply(200, {});
  const start = Date.now();
  await lf.me();
  assert.ok(Date.now() - start >= 900, "Retry-After is respected");
});

test("iterators follow cursors", async () => {
  reply(200, { data: [{ id: 1 }, { id: 2 }], next_cursor: "c2" });
  reply(200, { data: [{ id: 3 }], next_cursor: "" });
  const ids = [];
  for await (const t of lf.transfers.each({ status: "held" })) ids.push(t.id);
  assert.deepEqual(ids, [1, 2, 3]);
  assert.deepEqual(requests.map((r) => r.url), ["/v2/transfers?status=held", "/v2/transfers?status=held&cursor=c2"]);
});

test("amounts convert without floats", () => {
  for (const [decimal, scale, units] of [["12.50", 2, "1250"], ["12.5", 2, "1250"], ["12", 2, "1200"], ["0.01", 2, "1"], ["-0.05", 2, "-5"], ["0", 2, "0"],
    ["-0.00", 2, "0"], ["1.500", 1, "15"], ["7", 0, "7"], ["90071992547409.93", 2, "9007199254740993"], ["007.10", 2, "710"], ["1.000000000000000001", 18, "1000000000000000001"]])
    assert.equal(toMinorUnits(decimal, scale), units, decimal);
  for (const [units, scale, decimal] of [["1250", 2, "12.50"], ["5", 2, "0.05"], ["-5", 2, "-0.05"], ["0", 2, "0.00"], ["7", 0, "7"], ["9007199254740993", 2, "90071992547409.93"]])
    assert.equal(fromMinorUnits(units, scale), decimal);
  for (const bad of ["12.505", "", ".", ".5", "1.", "1e3", "1,000", "+1", " 1", "1\n", "٣", 12.5, "9".repeat(36)]) assert.throws(() => toMinorUnits(bad, 2), RangeError, String(bad));
  for (const bad of ["1.5", "", "01", "-0", "x", 5]) assert.throws(() => fromMinorUnits(bad, 2), RangeError, String(bad));
  for (const scale of [-1, 1.5, 19, NaN]) assert.throws(() => toMinorUnits("1", scale), RangeError);
});

test("webhook signatures", async () => {
  const body = '{"id":"evt_1","type":"transfer.posted","data":{"n":"ż"}}', secret = "whsec_test", now = 1_800_000_000;
  const sign = (t, b = body, s = secret) => `t=${t},v1=${createHmac("sha256", s).update(`${t}.${b}`).digest("hex")}`;
  assert.equal((await verifyWebhook(body, sign(now), secret, { now })).id, "evt_1");
  assert.equal((await verifyWebhook(Buffer.from(body), sign(now), secret, { now })).id, "evt_1");
  assert.equal((await verifyWebhook(body, `${sign(now)},v1=${"0".repeat(64)}`, secret, { now })).id, "evt_1");
  for (const header of [undefined, "", "t=1", sign(now, body + " "), sign(now, body, "whsec_other"), sign(now - 301), sign(now + 301),
    sign(now).replace(`t=${now}`, `t=${now + 1}`), `t=${now},${sign(now)}`, sign(now).toUpperCase(), sign("x")])
    await assert.rejects(verifyWebhook(body, header, secret, { now }), { name: "WebhookSignatureError" }, header);
});

test("receipts verify against the server's vectors", async () => {
  const text = readFileSync(new URL("../../testdata/vectors.json", import.meta.url), "utf8");
  const load = () => JSON.parse(text);
  const { receipt, signing } = load();
  const keys = [signing.public_key_base64];
  await verifyReceipt(receipt, keys);
  await verifyCheckpoint(signing.checkpoint, keys);
  await assert.rejects(verifyReceipt(receipt, []), /trusted key/);
  await assert.rejects(verifyReceipt(receipt, ["A".repeat(43) + "="]), /trusted key/);

  // Every event at every tree size, built from the published hashes and paths.
  const v = load();
  let checked = 0;
  for (const tree of v.merkle) {
    for (const [i, path] of tree.paths.entries()) {
      const e = v.events[i];
      const { workspace_id, payload, message_hex, ...event } = e;
      const r = { version: receipt.version, workspace_id, event: { ...event, payload: JSON.parse(payload) }, event_payload: payload, proof: path,
        checkpoint: { workspace_id, from_seq: 1, to_seq: tree.event_hashes.length, merkle_root: tree.root, head_hash: tree.event_hashes.at(-1), created_at: "2026-01-02T03:04:06Z" } };
      await assert.rejects(verifyReceipt(r, keys), /not signed$/); // everything before the signature passed
      checked++;
    }
  }
  assert.equal(checked, 28);

  const changes = [
    (r) => { r.version = "v2"; }, (r) => { r.workspace_id = "wsp_x"; }, (r) => { r.event.id += "x"; }, (r) => { r.event.type = "transfer.held"; },
    (r) => { r.event.actor_id = "prn_2"; }, (r) => { r.event.subject_id = "trf_2"; }, (r) => { delete r.event.actor_id; }, (r) => { r.event.seq = 4; },
    (r) => { r.event.seq = 99; }, (r) => { delete r.event.seq; }, (r) => { r.event.occurred_at = "2026-01-02T03:04:05.120005Z"; }, (r) => { r.event.occurred_at = "2026-01-02T03:04:05.1200041Z"; },
    (r) => { r.event.payload.dup = 1; }, (r) => { r.event.payload = null; }, (r) => { r.event_payload += " "; }, (r) => { r.event_payload = "x"; }, (r) => { r.event.hash = "0".repeat(64); }, (r) => { r.event.prev_hash = "0".repeat(64); },
    (r) => { r.proof.pop(); }, (r) => { r.proof.push(r.proof[0]); }, (r) => { r.proof[0].side = "left"; }, (r) => { r.proof[0].hash = "0".repeat(64); }, (r) => { r.proof = null; },
    (r) => { r.checkpoint.to_seq = 8; }, (r) => { r.checkpoint.merkle_root = r.event.hash; }, (r) => { r.checkpoint.head_hash = r.event.hash; },
    (r) => { r.checkpoint.created_at = "2026-01-02T03:04:07Z"; }, (r) => { delete r.checkpoint.signature; }, (r) => { r.checkpoint.signature = "A".repeat(86) + "=="; }, (r) => { r.checkpoint.key_id = "0".repeat(16); },
  ];
  for (const change of changes) {
    const r = load().receipt;
    change(r);
    await assert.rejects(verifyReceipt(r, keys), { name: "ReceiptError" }, String(change));
  }
});
