"""Verification of webhook deliveries."""

import hashlib
import hmac
import json
import re
import time
from typing import cast

from .types import WebhookEvent


class WebhookSignatureError(Exception):
    """The delivery cannot be trusted."""


def verify_webhook(
    body: bytes | str, signature: str | None, secret: str, *, tolerance: float = 300, now: float | None = None
) -> WebhookEvent:
    """Checks the LedgerForge-Signature header and returns the event.

    Pass the body exactly as it was received: parsing and serializing it again changes the bytes
    that were signed. tolerance is the largest accepted age in seconds.
    """
    if not secret:
        raise ValueError("a webhook secret is required")
    raw = body.encode() if isinstance(body, str) else bytes(body)
    times, macs = [], []
    for part in (signature or "").split(","):
        name, _, value = part.strip().partition("=")
        if name == "t":
            times.append(value)
        elif name == "v1" and re.fullmatch("[0-9a-f]{64}", value):
            macs.append(value)
    if len(times) != 1 or not re.fullmatch("[0-9]{1,12}", times[0]) or not macs:
        raise WebhookSignatureError("the signature header is missing or malformed")
    want = hmac.new(secret.encode(), times[0].encode() + b"." + raw, hashlib.sha256).hexdigest()
    ok = False
    for mac in macs:
        ok |= hmac.compare_digest(mac, want)  # constant time
    if not ok:
        raise WebhookSignatureError("the signature does not match")
    if not abs((time.time() if now is None else now) - int(times[0])) <= tolerance:
        raise WebhookSignatureError("the signature is too old")
    return cast(WebhookEvent, json.loads(raw))
