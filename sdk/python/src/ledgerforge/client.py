"""The HTTP client."""

from __future__ import annotations

import http.client
import json
import random
import time
import urllib.error
import urllib.request
from collections.abc import Iterator, Mapping
from typing import Any, Unpack
from urllib.parse import quote, urlencode

from . import types as t


class LedgerForgeError(Exception):
    """A refusal from LedgerForge. Branch on code; details says which rule, the limit and what is left."""

    def __init__(self, status: int, code: str, message: str, details: dict[str, Any] | None = None, request_id: str = ""):
        super().__init__(f"{code}: {message}")
        self.status, self.code, self.message = status, code, message
        self.details = details or {}
        self.request_id = request_id

    @property
    def is_policy_refusal(self) -> bool:
        return self.code.startswith("policy_")


class ConnectionFailed(Exception):
    """No usable answer arrived. The request may or may not have taken effect."""


class TransferResult(t.Transfer):
    """The transfer, and whether the reference had been used for it before."""

    replayed: bool


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None  # a redirect could carry the key to another host


def _path(*parts: str) -> str:
    return "/v2/" + "/".join(quote(p, safe="") for p in parts)


class _Http:
    def __init__(self, base_url: str, api_key: str, timeout: float, max_retries: int):
        if not base_url.startswith(("http://", "https://")) or not api_key:
            raise ValueError("base_url and api_key are required")
        self._base, self._key = base_url.rstrip("/"), api_key
        self._timeout, self._retries = timeout, max_retries
        self._opener = urllib.request.build_opener(_NoRedirect)
        self._sleep = time.sleep

    def send(self, method: str, path: str, *, query: Mapping[str, Any] | None = None, body: Any = None, retry: bool = False) -> tuple[Any, bool]:
        """Repeats only calls that cannot take effect twice: reads, and those marked retry."""
        params = {k: v for k, v in (query or {}).items() if v is not None}
        url = self._base + path + ("?" + urlencode(params) if params else "")
        data = None if body is None else json.dumps(body, allow_nan=False).encode()
        headers = {"Authorization": f"Bearer {self._key}", "Accept": "application/json"}
        if data is not None:
            headers["Content-Type"] = "application/json"
        attempts = self._retries + 1 if retry or method == "GET" else 1
        for attempt in range(1, attempts + 1):
            wait = min(8.0, 0.25 * 2 ** (attempt - 1)) * random.uniform(0.5, 1)
            failure: Exception
            try:
                request = urllib.request.Request(url, data=data, method=method, headers=headers)
                with self._opener.open(request, timeout=self._timeout) as response:
                    text = response.read()
                    return json.loads(text) if text else None, response.headers.get("Idempotent-Replayed") == "true"
            except urllib.error.HTTPError as e:
                with e:
                    try:
                        text = e.read()
                    except (OSError, http.client.HTTPException):
                        text = b""
                failure = _error(e.code, text, e.headers.get("X-Request-Id") or "")
                if e.code != 429 and e.code < 500:
                    raise failure from None
                after = e.headers.get("Retry-After") or ""
                if after.isascii() and after.isdigit():
                    wait = min(int(after), 60)
            except (OSError, http.client.HTTPException, ValueError) as e:
                failure = ConnectionFailed(f"{method} {path} got no usable answer")
                failure.__cause__ = e
            if attempt == attempts:
                raise failure
            self._sleep(wait)
        raise AssertionError("unreachable")

    def get(self, path: str, query: Mapping[str, Any] | None = None) -> Any:
        return self.send("GET", path, query=query)[0]

    def post(self, path: str, body: Any = None) -> Any:
        return self.send("POST", path, body=body)[0]

    def each(self, path: str, query: Mapping[str, Any]) -> Iterator[Any]:
        params = dict(query)
        while True:
            page = self.get(path, params)
            yield from page["data"]
            if not page.get("next_cursor"):
                return
            params["cursor"] = page["next_cursor"]


def _error(status: int, text: bytes, request_id: str) -> LedgerForgeError:
    try:
        e = json.loads(text)["error"]
        return LedgerForgeError(status, str(e["code"]), str(e["message"]), e.get("details"), e.get("request_id") or request_id)
    except (ValueError, KeyError, TypeError, AttributeError):  # a proxy answered instead
        code = "unavailable" if status >= 500 else "invalid_request"
        return LedgerForgeError(status, code, f"unexpected response with status {status}", None, request_id)


class LedgerForge:
    """Client for one workspace. list returns one page; each iterates over all pages."""

    def __init__(self, base_url: str, api_key: str, *, timeout: float = 30, max_retries: int = 2):
        self._http = _Http(base_url, api_key, timeout, max_retries)
        self.transfers = Transfers(self._http)
        self.accounts = Accounts(self._http)
        self.ledgers = Ledgers(self._http)
        self.agents = Agents(self._http)
        self.keys = Keys(self._http)
        self.policies = Policies(self._http)
        self.approvals = Approvals(self._http)
        self.events = Events(self._http)
        self.receipts = Receipts(self._http)

    def me(self) -> t.Me:
        """Who the key belongs to, its effective policy and remaining budgets."""
        return self._http.get("/v2/me")


class _Resource:
    def __init__(self, http: _Http):
        self._http = http


class Transfers(_Resource):
    def create(self, transfer: t.CreateTransfer) -> TransferResult:
        """Moves money. Retried automatically, because the reference makes it safe.

        Check status: "awaiting_approval" means that nothing has moved yet.
        """
        return self._make(_path("transfers"), transfer)

    def hold(self, transfer: t.CreateTransfer) -> TransferResult:
        """Reserves money until capture or release."""
        return self.create({**transfer, "mode": "hold"})

    def preview(self, transfer: t.CreateTransfer) -> t.Preview:
        return self._http.send("POST", _path("transfers", "preview"), body=transfer, retry=True)[0]

    def capture(self, transfer_id: str, capture: t.CaptureTransfer | None = None) -> t.Transfer:
        """Pays a hold. Retried only with a reference, which makes sure that it cannot pay twice."""
        body = capture or {}
        return self._http.send("POST", _path("transfers", transfer_id, "capture"), body=body, retry=bool(body.get("reference")))[0]

    def release(self, transfer_id: str) -> t.Transfer:
        return self._http.post(_path("transfers", transfer_id, "release"))

    def reverse(self, transfer_id: str, reversal: t.ReverseTransfer) -> TransferResult:
        """Returns money. Retried automatically, because the reference makes it safe."""
        return self._make(_path("transfers", transfer_id, "reverse"), reversal)

    def get(self, transfer_id: str) -> t.Transfer:
        return self._http.get(_path("transfers", transfer_id))

    def get_by_reference(self, reference: str) -> t.Transfer:
        return self.get(f"ref:{reference}")

    def list(self, **filter: Unpack[t.TransferFilter]) -> t.Page[t.Transfer]:
        return self._http.get(_path("transfers"), filter)

    def each(self, **filter: Unpack[t.TransferFilter]) -> Iterator[t.Transfer]:
        return self._http.each(_path("transfers"), filter)

    def _make(self, path: str, body: Any) -> TransferResult:
        transfer, replayed = self._http.send("POST", path, body=body, retry=True)
        return {**transfer, "replayed": replayed}


class Accounts(_Resource):
    """Accounts can be named by ID or by "@code"."""

    def create(self, account: t.CreateAccount) -> t.Account:
        return self._http.post(_path("accounts"), account)

    def get(self, account: str) -> t.Account:
        return self._http.get(_path("accounts", account))

    def update(self, account: str, changes: t.UpdateAccount) -> t.Account:
        return self._http.send("PATCH", _path("accounts", account), body=changes)[0]

    def balances(self, account: str, at: t.Time | None = None) -> t.Balances:
        """Live balances, or those at a past time (without holds)."""
        return self._http.get(_path("accounts", account, "balances"), {"at": at})

    def list(self, **filter: Unpack[t.AccountFilter]) -> t.Page[t.Account]:
        return self._http.get(_path("accounts"), filter)

    def each(self, **filter: Unpack[t.AccountFilter]) -> Iterator[t.Account]:
        return self._http.each(_path("accounts"), filter)

    def list_entries(self, account: str, **params: Unpack[t.ListParams]) -> t.Page[t.Entry]:
        return self._http.get(_path("accounts", account, "entries"), params)

    def each_entry(self, account: str, **params: Unpack[t.ListParams]) -> Iterator[t.Entry]:
        return self._http.each(_path("accounts", account, "entries"), params)


class Ledgers(_Resource):
    def create(self, ledger: t.CreateLedger) -> t.Ledger:
        return self._http.post(_path("ledgers"), ledger)

    def get(self, ledger_id: str) -> t.Ledger:
        return self._http.get(_path("ledgers", ledger_id))

    def list(self, **params: Unpack[t.ListParams]) -> t.Page[t.Ledger]:
        return self._http.get(_path("ledgers"), params)

    def each(self, **params: Unpack[t.ListParams]) -> Iterator[t.Ledger]:
        return self._http.each(_path("ledgers"), params)


class Agents(_Resource):
    """Agents, and also services and humans."""

    def create(self, agent: t.CreateAgent) -> t.Principal:
        return self._http.post(_path("agents"), agent)

    def get(self, agent_id: str) -> t.Principal:
        return self._http.get(_path("agents", agent_id))

    def list(self, **filter: Unpack[t.AgentFilter]) -> t.Page[t.Principal]:
        return self._http.get(_path("agents"), filter)

    def each(self, **filter: Unpack[t.AgentFilter]) -> Iterator[t.Principal]:
        return self._http.each(_path("agents"), filter)

    def freeze(self, agent_id: str, reason: str = "") -> t.Principal:
        """Stops the agent and everything it delegated to, at once."""
        return self._http.post(_path("agents", agent_id, "freeze"), {"reason": reason})

    def unfreeze(self, agent_id: str) -> t.Principal:
        return self._http.post(_path("agents", agent_id, "unfreeze"))

    def revoke(self, agent_id: str) -> t.Principal:
        """Permanent, and includes descendants and keys."""
        return self._http.post(_path("agents", agent_id, "revoke"))


_KeyList = list[t.APIKey]


class Keys(_Resource):
    def create(self, agent_id: str, key: t.CreateKey | None = None) -> t.APIKey:
        """The only response with secret."""
        return self._http.post(_path("agents", agent_id, "keys"), key or {})

    def list(self, agent_id: str) -> _KeyList:
        return self._http.get(_path("agents", agent_id, "keys"))["data"]

    def revoke(self, key_id: str) -> t.APIKey:
        return self._http.send("DELETE", _path("keys", key_id))[0]


class Policies(_Resource):
    def get(self, agent_id: str) -> t.Policy:
        return self._http.get(_path("agents", agent_id, "policy"))

    def put(self, agent_id: str, document: t.PolicyDocument) -> t.Policy:
        return self._http.send("PUT", _path("agents", agent_id, "policy"), body=document)[0]

    def delete(self, agent_id: str) -> None:
        self._http.send("DELETE", _path("agents", agent_id, "policy"))

    def effective(self, agent_id: str) -> t.EffectivePolicy:
        """What the agent may really do after its ancestors' policies, with remaining budgets."""
        return self._http.get(_path("agents", agent_id, "effective-policy"))


class Approvals(_Resource):
    def get(self, approval_id: str) -> t.Approval:
        return self._http.get(_path("approvals", approval_id))

    def list(self, **filter: Unpack[t.ApprovalFilter]) -> t.Page[t.Approval]:
        return self._http.get(_path("approvals"), filter)

    def each(self, **filter: Unpack[t.ApprovalFilter]) -> Iterator[t.Approval]:
        return self._http.each(_path("approvals"), filter)

    def approve(self, approval_id: str, reason: str = "") -> t.Approval:
        return self._http.post(_path("approvals", approval_id, "approve"), {"reason": reason})

    def reject(self, approval_id: str, reason: str = "") -> t.Approval:
        return self._http.post(_path("approvals", approval_id, "reject"), {"reason": reason})


class Events(_Resource):
    """type may be exact, or a prefix such as "transfer.*"."""

    def list(self, **filter: Unpack[t.EventFilter]) -> t.Page[t.LedgerEvent]:
        return self._http.get(_path("events"), filter)

    def each(self, **filter: Unpack[t.EventFilter]) -> Iterator[t.LedgerEvent]:
        return self._http.each(_path("events"), filter)


class Receipts(_Resource):
    def for_transfer(self, transfer_id: str) -> list[t.Receipt]:
        """Fails with code "invalid_state" until every event of the transfer is sealed, usually seconds."""
        return self._http.get(_path("transfers", transfer_id, "receipts"))["data"]
