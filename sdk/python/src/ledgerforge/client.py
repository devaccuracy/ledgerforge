"""The HTTP client."""

from __future__ import annotations

import contextlib
import functools
import http.client
import ipaddress
import json
import random
import re
import socket
import threading
import time
import urllib.error
import urllib.request
from collections.abc import Iterator, Mapping
from typing import Any, Unpack
from urllib.parse import quote, urlencode, urlsplit

from . import types as t


class LedgerForgeError(Exception):
    """An error answer from LedgerForge.

    Branch on code; details says which rule, the limit and what is left. Look at outcome_unknown
    first: when it is true, this is only the last answer, and an earlier attempt or this one may
    have taken effect. Then repeat the call with the same reference; never pay again under a new one.
    """

    def __init__(self, status: int, code: str, message: str, details: dict[str, Any] | None = None, request_id: str = "",
                 *, outcome_unknown: bool = False, advice: str = ""):
        super().__init__(f"{code}: {message}" + (f". {advice}" if advice else ""))
        self.status, self.code, self.message = status, code, message
        self.details = details or {}
        self.request_id = request_id
        self.outcome_unknown = outcome_unknown

    @property
    def is_policy_refusal(self) -> bool:
        """True if a spending policy refused the call and nothing moved."""
        return not self.outcome_unknown and self.code.startswith("policy_")


class ConnectionFailed(Exception):
    """No usable answer arrived.

    outcome_unknown is true if the call was a write that may have taken effect.
    """

    def __init__(self, message: str, *, outcome_unknown: bool = False):
        super().__init__(message)
        self.outcome_unknown = outcome_unknown


class TransferResult(t.Transfer):
    """The transfer, and whether the reference had been used for it before."""

    replayed: bool


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None  # a redirect could carry the key to another host


def _path(*parts: str) -> str:
    return "/v2/" + "/".join(quote(p, safe="") for p in parts)


class _Limit:
    """Ends one attempt on time, even if the server keeps sending a byte now and then."""

    def __init__(self, seconds: float):
        self._end = time.monotonic() + seconds
        self._lock = threading.Lock()
        self._socket: socket.socket | None = None
        self._timer: threading.Timer | None = None

    def _left(self) -> float:
        left = self._end - time.monotonic()
        if left <= 0:
            raise TimeoutError("timed out")
        return left

    def connect(self, address: tuple[str, int], timeout: Any = None, source: Any = None) -> socket.socket:
        """Like socket.create_connection, with one limit for all addresses of the host."""
        error: OSError = OSError("the host has no address")
        for *_, target in socket.getaddrinfo(*address, type=socket.SOCK_STREAM):
            try:
                connection = socket.create_connection(target[:2], self._left(), source)
            except OSError as e:
                error = e
                continue
            # The duplicate stays valid when TLS takes over the original.
            self._socket = connection.dup()
            self._timer = threading.Timer(self._left(), self._cut)
            self._timer.daemon = True
            self._timer.start()
            return connection
        raise error

    def _cut(self) -> None:
        with self._lock, contextlib.suppress(OSError):
            if self._socket:
                self._socket.shutdown(socket.SHUT_RDWR)

    def close(self) -> None:
        if self._timer:
            self._timer.cancel()
        with self._lock:
            if self._socket:
                self._socket.close()
                self._socket = None


class _Request(urllib.request.Request):
    limit: _Limit


def _connection(kind: Any, limit: _Limit, host: str, **options: Any) -> Any:
    connection = kind(host, **options)
    connection._create_connection = limit.connect
    return connection


class _HTTPHandler(urllib.request.HTTPHandler):
    def http_open(self, req: Any) -> Any:
        return self.do_open(functools.partial(_connection, http.client.HTTPConnection, req.limit), req)


class _HTTPSHandler(urllib.request.HTTPSHandler):
    def https_open(self, req: Any) -> Any:
        return self.do_open(functools.partial(_connection, http.client.HTTPSConnection, req.limit), req)


_ADVICE = {
    "transfer": "The transfer may have been made: repeat the call with the same reference, or look the reference up, before paying again.",
    "capture": "The capture may have been made: repeat the call with the same reference.",
    None: "The call may have taken effect: check the current state before repeating it.",
}


def _seconds(name: str, n: Any) -> float:
    if isinstance(n, bool) or not isinstance(n, (int, float)) or not 0 < n <= threading.TIMEOUT_MAX:
        raise ValueError(f"{name} must be a positive number of seconds")
    return n


def _parse_base(url: Any, allow_insecure_http: bool) -> str:
    problem = ValueError("base_url must be an https URL without credentials, query or fragment")
    if not isinstance(url, str) or not re.fullmatch(r"[\x21-\x7e]+", url) or any(c in url for c in "\\@?#"):
        raise problem
    try:
        u = urlsplit(url)
        host, _ = u.hostname, u.port
    except ValueError:
        raise problem from None
    if u.scheme not in ("http", "https") or not host:
        raise problem
    try:
        local = host == "localhost" or ipaddress.ip_address(host).is_loopback
    except ValueError:
        local = False
    if u.scheme == "http" and not local and not allow_insecure_http:
        raise ValueError("base_url must use https, because http would send the API key unencrypted; allow_insecure_http permits it")
    return url.rstrip("/")


def _json(text: bytes) -> Any:
    try:
        return json.loads(text)
    except ValueError:
        return None


def _has_field(data: Any, want: str) -> bool:
    """Whether an answer is what the call returns, and not a proxy's page or an empty body."""
    value = data.get(want) if isinstance(data, dict) else None
    kind = {"data": list, "would_succeed": bool}.get(want, str)
    return isinstance(value, kind) and value != ""


class _Http:
    def __init__(self, base_url: str, api_key: str, timeout: float, deadline: float, max_retries: int, allow_insecure_http: bool):
        self._base = _parse_base(base_url, allow_insecure_http)
        # An invalid header value would be quoted in the error of http.client, and so reach logs.
        if not isinstance(api_key, str) or not re.fullmatch(r"[\x21-\x7e]+", api_key):
            raise ValueError("api_key is empty or has characters that a key cannot have")
        if type(max_retries) is not int or max_retries < 0:
            raise ValueError("max_retries must be a whole number, 0 or more")
        self._key, self._retries = api_key, max_retries
        self._timeout, self._deadline = _seconds("timeout", timeout), _seconds("deadline", deadline)
        self._opener = urllib.request.build_opener(_NoRedirect, _HTTPHandler, _HTTPSHandler)
        self._sleep = time.sleep

    def send(self, method: str, path: str, *, query: Mapping[str, Any] | None = None, body: Any = None,
             repeat: str | None = None, want: str | None = "id") -> tuple[Any, bool]:
        """Repeats only calls that cannot take effect twice: reads, and writes with a reference.

        repeat is "read", "transfer" or "capture" for those. want is a field that every real
        answer has, or None if the answer has no body.
        """
        if method == "GET":
            repeat = "read"
        params = {k: v for k, v in (query or {}).items() if v is not None}
        url = self._base + path + ("?" + urlencode(params) if params else "")
        data = None if body is None else json.dumps(body, allow_nan=False).encode()
        end = time.monotonic() + self._deadline
        attempts = self._retries + 1 if repeat else 1
        unknown = False  # whether any attempt of a write may have taken effect
        for attempt in range(1, attempts + 1):
            wait = min(8.0, 0.25 * 2 ** min(attempt - 1, 10)) * random.uniform(0.5, 1)
            failure: Exception
            cause: Exception | None = None
            try:
                status, headers, text = self._attempt(method, url, data, min(self._timeout, max(0.001, end - time.monotonic())))
            except (OSError, http.client.HTTPException, ValueError) as e:
                status, cause = 0, e
            if 200 <= status < 300:
                answer = _json(text) if want else None
                if _has_field(answer, want) if want else status == 204:
                    return answer, headers.get("Idempotent-Replayed") == "true"
            if status < 300:
                unknown = repeat != "read"
                why = f"the answer with status {status} is not from LedgerForge" if status else "no usable answer"
                failure = ConnectionFailed(f"{method} {path}: {why}" + (f". {_ADVICE[repeat]}" if unknown else ""), outcome_unknown=unknown)
            else:
                error = _json(text)
                error = error.get("error") if isinstance(error, dict) else None
                if not isinstance(error, dict) or not all(isinstance(error.get(k), str) and error[k] for k in ("code", "message")):
                    error = None  # a proxy answered instead
                unknown = unknown or (repeat != "read" and (error is None or status >= 500))
                e = error or {"code": "unavailable" if status >= 500 else "invalid_request", "message": f"unexpected response with status {status}"}
                failure = LedgerForgeError(status, e["code"], e["message"], e.get("details"), e.get("request_id") or headers.get("X-Request-Id") or "",
                                           outcome_unknown=unknown, advice=_ADVICE[repeat] if unknown else "")
                if status != 429 and status < 500:
                    raise failure
                after = headers.get("Retry-After") or ""
                if re.fullmatch("[0-9]{1,9}", after) and int(after) > 0:
                    wait = min(int(after), 60)
            if attempt == attempts or time.monotonic() + wait >= end:
                raise failure from cause
            self._sleep(wait)
        raise AssertionError("unreachable")

    def _attempt(self, method: str, url: str, data: bytes | None, seconds: float) -> tuple[int, Any, bytes]:
        headers = {"Authorization": f"Bearer {self._key}", "Accept": "application/json"}
        if data is not None:
            headers["Content-Type"] = "application/json"
        request = _Request(url, data=data, method=method, headers=headers)
        request.limit = _Limit(seconds)
        try:
            try:
                response = self._opener.open(request, timeout=seconds)
            except urllib.error.HTTPError as e:
                response = e
            with response:
                try:
                    text = response.read()
                except (OSError, http.client.HTTPException, ValueError):
                    if response.status < 300:
                        raise
                    text = b""
                return response.status, response.headers, text
        finally:
            request.limit.close()

    def get(self, path: str, query: Mapping[str, Any] | None = None, want: str = "id") -> Any:
        return self.send("GET", path, query=query, want=want)[0]

    def page(self, path: str, query: Mapping[str, Any] | None = None) -> Any:
        return self.get(path, query, "data")

    def post(self, path: str, body: Any = None) -> Any:
        return self.send("POST", path, body=body)[0]

    def each(self, path: str, query: Mapping[str, Any]) -> Iterator[Any]:
        params = dict(query)
        seen = {params.get("cursor")}
        while True:
            page = self.page(path, params)
            yield from page["data"]
            cursor = page.get("next_cursor")
            if not cursor:
                return
            if cursor in seen:
                raise ConnectionFailed(f"GET {path}: the server repeated a cursor")
            seen.add(cursor)
            params["cursor"] = cursor


class LedgerForge:
    """Client for one workspace. list returns one page; each iterates over all pages.

    timeout limits one attempt, and deadline a whole call with its retries and pauses, both in
    seconds; only resolving the host name is outside them. base_url must use https, except for
    this machine or with allow_insecure_http, which sends the key and payments unencrypted.
    """

    def __init__(self, base_url: str, api_key: str, *, timeout: float = 30, deadline: float = 120, max_retries: int = 2,
                 allow_insecure_http: bool = False):
        self._options = {"timeout": timeout, "deadline": deadline, "max_retries": max_retries, "allow_insecure_http": allow_insecure_http}
        self._http = _Http(base_url, api_key, timeout, deadline, max_retries, allow_insecure_http)
        self.transfers = Transfers(self._http)
        self.accounts = Accounts(self._http)
        self.ledgers = Ledgers(self._http)
        self.agents = Agents(self._http)
        self.keys = Keys(self._http)
        self.policies = Policies(self._http)
        self.approvals = Approvals(self._http)
        self.events = Events(self._http)
        self.receipts = Receipts(self._http)

    def with_options(self, *, timeout: float | None = None, deadline: float | None = None, max_retries: int | None = None) -> LedgerForge:
        """The same client with other limits, for one call or many."""
        changes = {"timeout": timeout, "deadline": deadline, "max_retries": max_retries}
        options: dict[str, Any] = {**self._options, **{k: v for k, v in changes.items() if v is not None}}
        return LedgerForge(self._http._base, self._http._key, **options)

    def me(self) -> t.Me:
        """Who the key belongs to, its effective policy and remaining budgets."""
        return self._http.get("/v2/me", want="workspace_id")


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
        return self._http.send("POST", _path("transfers", "preview"), body=transfer, repeat="read", want="would_succeed")[0]

    def capture(self, transfer_id: str, capture: t.CaptureTransfer | None = None) -> t.Transfer:
        """Pays a hold. Retried only with a reference, which makes sure that it cannot pay twice."""
        body = capture or {}
        return self._http.send("POST", _path("transfers", transfer_id, "capture"), body=body, repeat="capture" if body.get("reference") else None)[0]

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
        return self._http.page(_path("transfers"), filter)

    def each(self, **filter: Unpack[t.TransferFilter]) -> Iterator[t.Transfer]:
        return self._http.each(_path("transfers"), filter)

    def _make(self, path: str, body: Any) -> TransferResult:
        transfer, replayed = self._http.send("POST", path, body=body, repeat="transfer")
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
        return self._http.get(_path("accounts", account, "balances"), {"at": at}, "balance")

    def list(self, **filter: Unpack[t.AccountFilter]) -> t.Page[t.Account]:
        return self._http.page(_path("accounts"), filter)

    def each(self, **filter: Unpack[t.AccountFilter]) -> Iterator[t.Account]:
        return self._http.each(_path("accounts"), filter)

    def list_entries(self, account: str, **params: Unpack[t.ListParams]) -> t.Page[t.Entry]:
        return self._http.page(_path("accounts", account, "entries"), params)

    def each_entry(self, account: str, **params: Unpack[t.ListParams]) -> Iterator[t.Entry]:
        return self._http.each(_path("accounts", account, "entries"), params)


class Ledgers(_Resource):
    def create(self, ledger: t.CreateLedger) -> t.Ledger:
        return self._http.post(_path("ledgers"), ledger)

    def get(self, ledger_id: str) -> t.Ledger:
        return self._http.get(_path("ledgers", ledger_id))

    def list(self, **params: Unpack[t.ListParams]) -> t.Page[t.Ledger]:
        return self._http.page(_path("ledgers"), params)

    def each(self, **params: Unpack[t.ListParams]) -> Iterator[t.Ledger]:
        return self._http.each(_path("ledgers"), params)


class Agents(_Resource):
    """Agents, and also services and humans."""

    def create(self, agent: t.CreateAgent) -> t.Principal:
        return self._http.post(_path("agents"), agent)

    def get(self, agent_id: str) -> t.Principal:
        return self._http.get(_path("agents", agent_id))

    def list(self, **filter: Unpack[t.AgentFilter]) -> t.Page[t.Principal]:
        return self._http.page(_path("agents"), filter)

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
    def create(self, agent_id: str, key: t.CreateKey) -> t.APIKey:
        """The only response with secret."""
        return self._http.post(_path("agents", agent_id, "keys"), key)

    def list(self, agent_id: str) -> _KeyList:
        return self._http.page(_path("agents", agent_id, "keys"))["data"]

    def revoke(self, key_id: str) -> t.APIKey:
        return self._http.send("DELETE", _path("keys", key_id))[0]


class Policies(_Resource):
    def get(self, agent_id: str) -> t.Policy:
        return self._http.get(_path("agents", agent_id, "policy"), want="principal_id")

    def put(self, agent_id: str, document: t.PutPolicy) -> t.Policy:
        return self._http.send("PUT", _path("agents", agent_id, "policy"), body=document, want="principal_id")[0]

    def delete(self, agent_id: str, *, expected_version: int | None = None) -> None:
        self._http.send("DELETE", _path("agents", agent_id, "policy"), query={"expected_version": expected_version}, want=None)

    def effective(self, agent_id: str) -> t.EffectivePolicy:
        """What the agent may really do after its ancestors' policies, with remaining budgets."""
        return self._http.get(_path("agents", agent_id, "effective-policy"), want="principal_id")


class Approvals(_Resource):
    def get(self, approval_id: str) -> t.Approval:
        return self._http.get(_path("approvals", approval_id))

    def list(self, **filter: Unpack[t.ApprovalFilter]) -> t.Page[t.Approval]:
        return self._http.page(_path("approvals"), filter)

    def each(self, **filter: Unpack[t.ApprovalFilter]) -> Iterator[t.Approval]:
        return self._http.each(_path("approvals"), filter)

    def approve(self, approval_id: str, reason: str = "") -> t.Approval:
        return self._http.post(_path("approvals", approval_id, "approve"), {"reason": reason})

    def reject(self, approval_id: str, reason: str = "") -> t.Approval:
        return self._http.post(_path("approvals", approval_id, "reject"), {"reason": reason})


class Events(_Resource):
    """type may be exact, or a prefix such as "transfer.*"."""

    def list(self, **filter: Unpack[t.EventFilter]) -> t.Page[t.LedgerEvent]:
        return self._http.page(_path("events"), filter)

    def each(self, **filter: Unpack[t.EventFilter]) -> Iterator[t.LedgerEvent]:
        return self._http.each(_path("events"), filter)


class Receipts(_Resource):
    def for_transfer(self, transfer_id: str) -> list[t.Receipt]:
        """Fails with code "invalid_state" until every event of the transfer is sealed, usually seconds."""
        return self._http.page(_path("transfers", transfer_id, "receipts"))["data"]
