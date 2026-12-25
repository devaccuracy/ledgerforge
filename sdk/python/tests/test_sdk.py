import copy
import hashlib
import hmac
import json
import threading
import time
import traceback
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from ledgerforge import (
    ConnectionFailed, LedgerForge, LedgerForgeError, ReceiptError, WebhookSignatureError,
    _ed25519, from_minor_units, to_minor_units, verify_checkpoint, verify_receipt, verify_webhook,
)

ANY = (200, {"id": "x", "principal_id": "x", "workspace_id": "x", "balance": "0", "would_succeed": True, "data": [], "next_cursor": ""}, {})


class Stub(BaseHTTPRequestHandler):
    requests: list = []
    replies: list = []

    def handle_any(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        Stub.requests.append((f"{self.command} {self.path}", json.loads(body) if body else None, self.headers["Authorization"]))
        status, reply, headers = Stub.replies.pop(0) if Stub.replies else ANY
        if status <= 0:
            self.close_connection = True
            try:
                for _ in range(-status):  # drips a header, one byte at a time
                    self.wfile.write(b"H")
                    time.sleep(0.05)
            except OSError:
                pass
            return
        data = b"" if reply is None else reply.encode() if isinstance(reply, str) else json.dumps(reply).encode()
        self.send_response(status)
        for k, v in {**headers, **({"Content-Length": str(len(data))} if status != 204 else {})}.items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = handle_any

    def log_message(self, *args):
        pass


def refusal(status, code, **details):
    return status, {"error": {"code": code, "message": "no", "details": details, "request_id": "req_1"}}, {}


class ClientTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), Stub)
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()
        cls.server.server_close()

    def setUp(self):
        Stub.requests, Stub.replies = [], []
        self.lf = LedgerForge(f"http://127.0.0.1:{self.server.server_port}/", "lfk_x")
        self.waits = []
        self.lf._http._sleep = self.waits.append

    def test_every_method_calls_its_endpoint(self):
        lf = self.lf
        pay = {"reference": "r", "source": "@a", "destination": "@b", "asset": "USD", "amount": "1250"}
        for call, want, body in [
            (lambda: lf.me(), "GET /v2/me", None),
            (lambda: lf.transfers.create(pay), "POST /v2/transfers", pay),
            (lambda: lf.transfers.hold(pay), "POST /v2/transfers", {**pay, "mode": "hold"}),
            (lambda: lf.transfers.preview(pay), "POST /v2/transfers/preview", pay),
            (lambda: lf.transfers.capture("t1", {"reference": "c", "keep_open": True}), "POST /v2/transfers/t1/capture", {"reference": "c", "keep_open": True}),
            (lambda: lf.transfers.release("t1"), "POST /v2/transfers/t1/release", None),
            (lambda: lf.transfers.reverse("t1", {"reference": "x"}), "POST /v2/transfers/t1/reverse", {"reference": "x"}),
            (lambda: lf.transfers.get("t1"), "GET /v2/transfers/t1", None),
            (lambda: lf.transfers.get_by_reference("a/b?c"), "GET /v2/transfers/ref%3Aa%2Fb%3Fc", None),
            (lambda: lf.transfers.list(status="held", limit=5), "GET /v2/transfers?status=held&limit=5", None),
            (lambda: lf.accounts.create({"ledger_id": "l", "asset": "USD", "name": "n"}), "POST /v2/accounts", {"ledger_id": "l", "asset": "USD", "name": "n"}),
            (lambda: lf.accounts.get("@cash"), "GET /v2/accounts/%40cash", None),
            (lambda: lf.accounts.update("a1", {"status": "frozen"}), "PATCH /v2/accounts/a1", {"status": "frozen"}),
            (lambda: lf.accounts.balances("a1"), "GET /v2/accounts/a1/balances", None),
            (lambda: lf.accounts.balances("a1", "2026-01-01T00:00:00Z"), "GET /v2/accounts/a1/balances?at=2026-01-01T00%3A00%3A00Z", None),
            (lambda: lf.accounts.list(search="x y"), "GET /v2/accounts?search=x+y", None),
            (lambda: lf.accounts.list_entries("a1"), "GET /v2/accounts/a1/entries", None),
            (lambda: lf.ledgers.create({"name": "n"}), "POST /v2/ledgers", {"name": "n"}),
            (lambda: lf.ledgers.get("l1"), "GET /v2/ledgers/l1", None),
            (lambda: lf.ledgers.list(), "GET /v2/ledgers", None),
            (lambda: lf.agents.create({"name": "n"}), "POST /v2/agents", {"name": "n"}),
            (lambda: lf.agents.get("p1"), "GET /v2/agents/p1", None),
            (lambda: lf.agents.list(kind="agent"), "GET /v2/agents?kind=agent", None),
            (lambda: lf.agents.freeze("p1", "odd"), "POST /v2/agents/p1/freeze", {"reason": "odd"}),
            (lambda: lf.agents.unfreeze("p1"), "POST /v2/agents/p1/unfreeze", None),
            (lambda: lf.agents.revoke("p1"), "POST /v2/agents/p1/revoke", None),
            (lambda: lf.keys.create("p1", {"name": "k"}), "POST /v2/agents/p1/keys", {"name": "k"}),
            (lambda: lf.keys.list("p1"), "GET /v2/agents/p1/keys", None),
            (lambda: lf.keys.revoke("k1"), "DELETE /v2/keys/k1", None),
            (lambda: lf.policies.get("p1"), "GET /v2/agents/p1/policy", None),
            (lambda: lf.policies.put("p1", {"rules": []}), "PUT /v2/agents/p1/policy", {"rules": []}),
            (lambda: lf.policies.put("p1", {"rules": [], "expected_version": 0}), "PUT /v2/agents/p1/policy", {"rules": [], "expected_version": 0}),
            (lambda: lf.policies.effective("p1"), "GET /v2/agents/p1/effective-policy", None),
            (lambda: lf.approvals.get("x1"), "GET /v2/approvals/x1", None),
            (lambda: lf.approvals.list(status="pending"), "GET /v2/approvals?status=pending", None),
            (lambda: lf.approvals.approve("x1", "ok"), "POST /v2/approvals/x1/approve", {"reason": "ok"}),
            (lambda: lf.approvals.reject("x1"), "POST /v2/approvals/x1/reject", {"reason": ""}),
            (lambda: lf.events.list(type="transfer.*"), "GET /v2/events?type=transfer.%2A", None),
            (lambda: lf.receipts.for_transfer("t1"), "GET /v2/transfers/t1/receipts", None),
        ]:
            with self.subTest(want):
                Stub.requests = []
                call()
                self.assertEqual(Stub.requests, [(want, body, "Bearer lfk_x")])
        Stub.replies = [(204, None, {})]
        self.assertIsNone(lf.policies.delete("p1"))
        self.assertEqual(Stub.requests[-1][0], "DELETE /v2/agents/p1/policy")
        Stub.replies = [(204, None, {})]
        lf.policies.delete("p1", expected_version=0)
        self.assertEqual(Stub.requests[-1][0], "DELETE /v2/agents/p1/policy?expected_version=0")

    def test_errors_carry_code_and_details(self):
        Stub.replies = [refusal(403, "policy_daily_limit_exceeded", remaining="300")]
        with self.assertRaises(LedgerForgeError) as caught:
            self.lf.transfers.create({"reference": "r"})
        e = caught.exception
        self.assertEqual((e.status, e.code, e.details, e.request_id, e.is_policy_refusal), (403, "policy_daily_limit_exceeded", {"remaining": "300"}, "req_1", True))
        self.assertEqual(len(Stub.requests), 1)
        Stub.replies = [(404, "<html>proxy</html>", {})]
        with self.assertRaises(LedgerForgeError) as caught:
            self.lf.me()
        self.assertEqual(caught.exception.status, 404)

    def test_retries_only_where_it_is_safe(self):
        Stub.replies = [refusal(500, "internal"), (0, None, {}), (200, {"id": "t1"}, {"Idempotent-Replayed": "true"})]
        self.assertEqual(self.lf.transfers.create({"reference": "r"}), {"id": "t1", "replayed": True})
        self.assertEqual(len(Stub.requests), 3)
        self.assertEqual(Stub.requests[0], Stub.requests[2])

        Stub.requests, Stub.replies = [], [refusal(500, "internal")] * 3
        self.assertRaises(LedgerForgeError, self.lf.me)
        self.assertEqual(len(Stub.requests), 3)

        lf = self.lf
        for call in (lambda: lf.transfers.capture("t"), lambda: lf.transfers.release("t"), lambda: lf.keys.create("p", {"name": "k"}),
                     lambda: lf.approvals.approve("a"), lambda: lf.accounts.update("a", {})):
            Stub.requests, Stub.replies = [], [(0, None, {})]
            self.assertRaises(ConnectionFailed, call)
            Stub.replies = [refusal(500, "internal")]
            self.assertRaises(LedgerForgeError, call)
            self.assertEqual(len(Stub.requests), 2)

        Stub.requests, Stub.replies = [], [(0, None, {}), (200, {"id": "t1"}, {})]
        self.assertEqual(lf.transfers.capture("t1", {"reference": "c"})["id"], "t1")
        self.assertEqual(len(Stub.requests), 2)

        self.waits.clear()
        status, body, _ = refusal(429, "rate_limited")
        Stub.replies = [(status, body, {"Retry-After": "7"})]
        self.lf.me()
        self.assertEqual(self.waits, [7])

    def test_a_lost_answer_is_never_reported_as_a_refusal(self):
        lf, pay = self.lf, {"reference": "r"}
        for first in [(0, None, {}), refusal(502, "unavailable"), (502, "<html>", {}), (200, "", {})]:
            for status, code in [(429, "rate_limited"), (401, "unauthenticated"), (403, "policy_frozen"), (500, "internal")]:
                with self.subTest(first=first, code=code):
                    Stub.replies = [first] + [refusal(status, code)] * 3
                    with self.assertRaises(LedgerForgeError) as caught:
                        lf.transfers.create(pay)
                    e = caught.exception
                    self.assertEqual((e.code, e.outcome_unknown, e.is_policy_refusal), (code, True, False))
                    self.assertIn("same reference", str(e))
        for call in (lambda: lf.transfers.release("t"), lambda: lf.transfers.capture("t"), lambda: lf.keys.create("p", {"name": "k"})):
            Stub.replies = [(0, None, {})]
            with self.assertRaises(ConnectionFailed) as lost:
                call()
            self.assertTrue(lost.exception.outcome_unknown)
            self.assertIn("current state", str(lost.exception))
        Stub.replies = [refusal(403, "policy_frozen")]
        with self.assertRaises(LedgerForgeError) as caught:
            lf.transfers.create(pay)
        self.assertEqual((caught.exception.outcome_unknown, caught.exception.is_policy_refusal), (False, True))
        for call in (lf.me, lambda: lf.transfers.preview(pay)):
            Stub.replies = [(0, None, {})] * 3
            with self.assertRaises(ConnectionFailed) as lost:
                call()
            self.assertFalse(lost.exception.outcome_unknown)

    def test_an_answer_without_the_resource_is_not_a_success(self):
        lf = self.lf
        for body in ["", "null", "[]", "{}", '{"id":""}', '{"id":5}', "<html>", '"x"']:
            with self.subTest(body):
                Stub.replies = [(200, body, {})] * 3
                with self.assertRaises(ConnectionFailed) as caught:
                    lf.transfers.create({"reference": "r"})
                self.assertTrue(caught.exception.outcome_unknown)
                for call in (lf.transfers.list, lf.me, lambda: lf.keys.list("p"), lambda: lf.accounts.balances("a"), lambda: lf.transfers.preview({"reference": "r"})):
                    Stub.replies = [(200, body, {})] * 3
                    self.assertRaises(ConnectionFailed, call)
        Stub.replies = [(200, "<html>", {})]
        self.assertRaises(ConnectionFailed, lf.policies.delete, "p")

    def test_options_are_checked(self):
        for options in ({"max_retries": -1}, {"max_retries": None}, {"max_retries": 1.5}, {"max_retries": True}, {"timeout": 0}, {"timeout": None},
                        {"timeout": float("nan")}, {"timeout": float("inf")}, {"deadline": 0}, {"deadline": None}):
            with self.subTest(options):
                self.assertRaises(ValueError, LedgerForge, "http://localhost", "k", **options)
        for key in ("SECRET\n", "SEC\nRET", "SECRET\u200b", "SEC RET", "", None):
            with self.assertRaises(ValueError) as caught:
                LedgerForge("http://localhost", key)
            self.assertNotIn("SEC", "".join(traceback.format_exception_only(caught.exception)))
        for url in ("http://example.com", "http://127.evil.com", "http://localhost.evil.com", "http://user:pw@localhost", "ftp://localhost", "x", "", "http://",
                    "https://example.com?a=1", "https://example.com#a", "http://localhost\\@evil.com", "http://localhost:x"):
            with self.subTest(url):
                self.assertRaises(ValueError, LedgerForge, url, "k")
        for url in ("https://example.com", "https://example.com/ledger/", "http://localhost:1", "http://127.0.0.2:1", "http://[::1]:1"):
            LedgerForge(url, "k")
        LedgerForge("http://ledgerforge:8420", "k", allow_insecure_http=True)

    def test_timeout_and_deadline_limit_the_whole_call(self):
        url = f"http://127.0.0.1:{self.server.server_port}"
        for options in ({"timeout": 0.2, "max_retries": 0}, {"timeout": 0.2, "max_retries": 9, "deadline": 0.5}):
            Stub.requests, Stub.replies = [], [(-40, None, {})] * 10
            start = time.monotonic()
            with self.assertRaises(ConnectionFailed) as caught:
                LedgerForge(url, "k", **options).transfers.create({"reference": "r"})
            self.assertLess(time.monotonic() - start, 1)
            self.assertTrue(caught.exception.outcome_unknown)
        status, body, _ = refusal(429, "rate_limited")
        Stub.replies = [(status, body, {"Retry-After": "30"})]
        start = time.monotonic()
        self.assertRaises(LedgerForgeError, self.lf.with_options(deadline=0.5).me)
        self.assertLess(time.monotonic() - start, 1)

    def test_a_repeated_cursor_stops_iteration(self):
        for cursors in (["a", "a"], ["a", "b", "a"]):
            Stub.replies = [(200, {"data": [{"id": 1}], "next_cursor": c}, {}) for c in cursors]
            seen = []
            with self.assertRaisesRegex(ConnectionFailed, "repeated a cursor"):
                for item in self.lf.transfers.each():
                    seen.append(item)
            self.assertEqual(len(seen), len(cursors))

    def test_redirects_are_not_followed(self):
        Stub.replies = [(302, None, {"Location": "/v2/elsewhere"})]
        self.assertRaises(LedgerForgeError, self.lf.me)
        self.assertEqual(len(Stub.requests), 1)

    def test_iterators_follow_cursors(self):
        Stub.replies = [(200, {"data": [{"id": 1}, {"id": 2}], "next_cursor": "c2"}, {}), (200, {"data": [{"id": 3}], "next_cursor": ""}, {})]
        self.assertEqual([x["id"] for x in self.lf.transfers.each(status="held")], [1, 2, 3])
        self.assertEqual([r[0] for r in Stub.requests], ["GET /v2/transfers?status=held", "GET /v2/transfers?status=held&cursor=c2"])


class AmountTest(unittest.TestCase):
    def test_conversion(self):
        for decimal, scale, units in [
            ("12.50", 2, "1250"), ("12.5", 2, "1250"), ("12", 2, "1200"), ("0.01", 2, "1"), ("-0.05", 2, "-5"), ("0", 2, "0"), ("-0.00", 2, "0"),
            ("1.500", 1, "15"), ("7", 0, "7"), ("90071992547409.93", 2, "9007199254740993"), ("007.10", 2, "710"), ("1.000000000000000001", 18, "1000000000000000001"),
        ]:
            self.assertEqual(to_minor_units(decimal, scale), units)
        for units, scale, decimal in [("1250", 2, "12.50"), ("5", 2, "0.05"), ("-5", 2, "-0.05"), ("0", 2, "0.00"), ("7", 0, "7"), ("9007199254740993", 2, "90071992547409.93")]:
            self.assertEqual(from_minor_units(units, scale), decimal)
        for bad in ["12.505", "", ".", ".5", "1.", "1e3", "1,000", "+1", " 1", "1\n", "٣", 12.5, "9" * 36]:
            self.assertRaises(ValueError, to_minor_units, bad, 2)
        for bad in ["1.5", "", "01", "-0", "x", 5]:
            self.assertRaises(ValueError, from_minor_units, bad, 2)
        for scale in [-1, 1.5, 19, True]:
            self.assertRaises(ValueError, to_minor_units, "1", scale)


class WebhookTest(unittest.TestCase):
    def test_signatures(self):
        body, secret, now = '{"id":"evt_1","data":{"n":"ż"}}', "whsec_test", 1_800_000_000

        def sign(t, b=body, s=secret):
            return f"t={t},v1=" + hmac.new(s.encode(), f"{t}.{b}".encode(), hashlib.sha256).hexdigest()

        self.assertEqual(verify_webhook(body, sign(now), secret, now=now)["id"], "evt_1")
        self.assertEqual(verify_webhook(body.encode(), sign(now) + ",v1=" + "0" * 64, secret, now=now)["id"], "evt_1")
        for header in [None, "", "t=1", sign(now, body + " "), sign(now, s="whsec_other"), sign(now - 301), sign(now + 301),
                       sign(now).replace(f"t={now}", f"t={now + 1}"), f"t={now}," + sign(now), sign(now).upper(), sign("x")]:
            with self.subTest(header):
                self.assertRaises(WebhookSignatureError, verify_webhook, body, header, secret, now=now)


class ReceiptTest(unittest.TestCase):
    def setUp(self):
        self.v = json.loads((Path(__file__).parents[2] / "testdata" / "vectors.json").read_text(encoding="utf-8"))
        self.keys = [self.v["signing"]["public_key_base64"]]

    def test_vectors(self):
        verify_receipt(self.v["receipt"], self.keys)
        verify_checkpoint(self.v["signing"]["checkpoint"], self.keys)
        for keys in ([], ["A" * 43 + "="]):
            with self.assertRaisesRegex(ReceiptError, "trusted key"):
                verify_receipt(self.v["receipt"], keys)
        checked = 0
        for tree in self.v["merkle"]:
            for i, path in enumerate(tree["paths"]):
                event = {k: v for k, v in self.v["events"][i].items() if k != "message_hex"}
                payload = event.pop("payload")
                workspace = event.pop("workspace_id")
                hashes = tree["event_hashes"]
                receipt = {
                    "version": "ledgerforge.receipt.v1", "workspace_id": workspace, "event": {**event, "payload": json.loads(payload)},
                    "event_payload": payload, "proof": path,
                    "checkpoint": {"workspace_id": workspace, "from_seq": 1, "to_seq": len(hashes), "merkle_root": tree["root"],
                                   "head_hash": hashes[-1], "created_at": "2026-01-02T03:04:06Z"},
                }
                with self.assertRaisesRegex(ReceiptError, "not signed$"):  # everything before the signature passed
                    verify_receipt(receipt, self.keys)
                checked += 1
        self.assertEqual(checked, 28)

    def test_changes_are_found(self):
        zero = "0" * 64
        for path in ([], ["event"], ["proof", 0], ["checkpoint"]):
            r = copy.deepcopy(self.v["receipt"])
            target = r
            for step in path:
                target = target[step]
            target["amount"] = "1"
            self.assertRaises(ReceiptError, verify_receipt, r, self.keys)
        for where, key, value in [
            ("", "version", "v2"), ("", "workspace_id", "wsp_x"), ("", "event_payload", "x"), ("", "event_payload", "NaN"), ("", "proof", None), ("", "proof", [1]),
            ("event", "id", "x"), ("event", "type", "transfer.held"), ("event", "actor_id", None), ("event", "actor_id", "\ud800"), ("event", "seq", 4), ("event", "seq", 99),
            ("event", "seq", None), ("event", "seq", True), ("event", "occurred_at", "2026-01-02T03:04:05.120005Z"),
            ("event", "occurred_at", "2026-01-02T03:04:05.1200041Z"), ("event", "payload", None), ("event", "hash", zero), ("event", "prev_hash", zero),
            ("checkpoint", "to_seq", 8), ("checkpoint", "merkle_root", zero), ("checkpoint", "head_hash", zero), ("checkpoint", "created_at", "2026-01-02T03:04:07Z"),
            ("checkpoint", "signature", ""), ("checkpoint", "signature", "A" * 86 + "=="), ("checkpoint", "key_id", "0" * 16),
        ]:
            with self.subTest(f"{where}.{key}={value!r}"):
                r = copy.deepcopy(self.v["receipt"])
                (r[where] if where else r)[key] = value
                self.assertRaises(ReceiptError, verify_receipt, r, self.keys)
        for change in (lambda r: r["proof"].pop(), lambda r: r["proof"].append(r["proof"][0]), lambda r: r["proof"][0].update(side="left"),
                       lambda r: r["proof"][0].update(hash=zero), lambda r: r["event"]["payload"].update(dup=1), lambda r: r["event"]["payload"].update(neg=False)):
            r = copy.deepcopy(self.v["receipt"])
            change(r)
            self.assertRaises(ReceiptError, verify_receipt, r, self.keys)

    def test_ed25519(self):
        # RFC 8032, section 7.1, test 1: an empty message.
        key = bytes.fromhex("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a")
        sig = bytes.fromhex("e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b")
        self.assertTrue(_ed25519.verify(key, b"", sig))
        self.assertFalse(_ed25519.verify(key, b"x", sig))
        for i in range(0, 64, 7):
            self.assertFalse(_ed25519.verify(key, b"", sig[:i] + bytes([sig[i] ^ 1]) + sig[i + 1:]))
        high_s = (int.from_bytes(sig[32:], "little") + _ed25519._L).to_bytes(32, "little")
        self.assertFalse(_ed25519.verify(key, b"", sig[:32] + high_s))


if __name__ == "__main__":
    unittest.main()
