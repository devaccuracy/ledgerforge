"""Offline verification of receipts and checkpoints."""

import base64
import hashlib
import json
import re
from collections.abc import Sequence
from typing import Any

from . import _ed25519
from .types import Checkpoint, ProofStep, Receipt


class ReceiptError(Exception):
    """The receipt does not prove what it says."""


def _sha256(b: bytes) -> bytes:
    return hashlib.sha256(b).digest()


def _hash(name: str, s: Any) -> bytes:
    if not isinstance(s, str) or not re.fullmatch("[0-9a-f]{64}", s):
        raise ReceiptError(f"{name} is not a hash of 64 lowercase hex digits")
    return bytes.fromhex(s)


def _integer(name: str, n: Any) -> int:
    if type(n) is not int or not 1 <= n < 2**63:
        raise ReceiptError(f"{name} is not a positive integer")
    return n


def _time(name: str, s: Any) -> str:
    """The hashed form of a time: UTC with exactly six fractional digits."""
    pattern = r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})(?:\.([0-9]{1,9}))?Z"
    m = re.fullmatch(pattern, s) if isinstance(s, str) else None
    fraction = ((m and m[2]) or "").ljust(6, "0")
    if not m or fraction[6:].strip("0"):
        raise ReceiptError(f"{name} is not a UTC time with at most microseconds")
    return f"{m[1]}.{fraction[:6]}Z"


def _encode(*fields: Any) -> bytes:
    """Each field is an 8-byte big-endian length and its bytes."""
    out = bytearray()
    for field in fields:
        if isinstance(field, str):
            try:
                field = field.encode()
            except UnicodeEncodeError:
                raise ReceiptError("a field of the receipt is not valid text") from None
        if not isinstance(field, bytes):
            raise ReceiptError("a field of the receipt is missing")
        out += len(field).to_bytes(8, "big") + field
    return bytes(out)


def _only(name: str, value: dict[str, Any], allowed: str) -> None:
    """Nothing vouches for other fields, so a receipt that has them could mislead its reader."""
    if not value.keys() <= set(allowed.split()):
        raise ReceiptError(f"{name} has an unknown field")


def _same(a: Any, b: Any) -> bool:
    """Same JSON value and order of members. Unlike ==, it tells True from 1."""
    if type(a) is not type(b):
        return False
    if isinstance(a, dict):
        return list(a) == list(b) and all(_same(v, b[k]) for k, v in a.items())
    if isinstance(a, list):
        return len(a) == len(b) and all(map(_same, a, b))
    return bool(a == b)


def _not_json(constant: str) -> Any:
    raise ValueError(f"{constant} is not JSON")


def _climb(event: bytes, index: int, size: int, path: Sequence[ProofStep]) -> bytes:
    h, used = _sha256(b"\0" + event), 0
    # Position and size fix the side and number of steps, so a path has one valid shape.
    while size > 1:
        if index % 2 == 1 or index + 1 < size:  # otherwise an odd last node moves up unchanged
            side = "left" if index % 2 == 1 else "right"
            if used == len(path) or path[used].get("side") != side:
                raise ReceiptError("the proof has the wrong shape")
            sibling = _hash("a proof step", path[used].get("hash"))
            h = _sha256(b"\1" + (sibling + h if side == "left" else h + sibling))
            used += 1
        index, size = index // 2, (size + 1) // 2
    if used != len(path):
        raise ReceiptError("the proof has the wrong shape")
    return h


def verify_checkpoint(checkpoint: Checkpoint, trusted_keys: Sequence[str]) -> None:
    """Checks the signature against keys you trust: base64 Ed25519, from the audit status."""
    if isinstance(trusted_keys, str):
        raise TypeError("trusted_keys is a list of keys")
    cp: Any = checkpoint
    message = _encode(
        "ledgerforge.checkpoint.v1", cp.get("workspace_id"),
        str(_integer("from_seq", cp.get("from_seq"))), str(_integer("to_seq", cp.get("to_seq"))),
        _hash("merkle_root", cp.get("merkle_root")), _hash("head_hash", cp.get("head_hash")),
        _time("created_at", cp.get("created_at")),
    )
    if not cp.get("key_id") and not cp.get("signature"):
        raise ReceiptError("the checkpoint is not signed")
    for text in trusted_keys:
        key = _base64(text)
        if key is None or len(key) != 32:
            raise ValueError("a public key is 32 bytes in base64")
        if _sha256(key)[:8].hex() != cp.get("key_id"):
            continue
        signature = _base64(cp.get("signature"))
        if signature is None or not _ed25519.verify(key, message, signature):
            raise ReceiptError("the checkpoint signature is not valid")
        return
    raise ReceiptError("the checkpoint is not signed by a trusted key")


def _base64(s: Any) -> bytes | None:
    try:
        raw = base64.b64decode(s, validate=True)
    except (TypeError, ValueError):
        return None
    return raw if base64.b64encode(raw).decode() == s else None


def verify_receipt(receipt: Receipt, trusted_keys: Sequence[str]) -> None:
    """Proves offline that the event happened as the receipt says, under a checkpoint signed by
    a key you trust. Raises ReceiptError otherwise.

    Get trusted keys once, over a channel you trust, and never from the receipt's sender.
    """
    r: Any = receipt
    if not isinstance(r, dict) or r.get("version") != "ledgerforge.receipt.v1":
        raise ReceiptError("unsupported receipt version")
    ev, cp, proof = r.get("event"), r.get("checkpoint"), r.get("proof")
    if not isinstance(ev, dict) or not isinstance(cp, dict) or not isinstance(proof, list):
        raise ReceiptError("the receipt is incomplete")
    if not all(isinstance(step, dict) for step in proof):
        raise ReceiptError("the proof has the wrong shape")
    _only("the receipt", r, "version workspace_id event event_payload proof checkpoint")
    _only("the event", ev, "id type subject_type subject_id actor_id payload occurred_at seq prev_hash hash")
    _only("the checkpoint", cp, "workspace_id from_seq to_seq merkle_root head_hash key_id signature created_at")
    for step in proof:
        _only("a proof step", step, "side hash")
    if not r.get("workspace_id") or r["workspace_id"] != cp.get("workspace_id"):
        raise ReceiptError("the receipt and its checkpoint name different workspaces")
    seq = _integer("seq", ev.get("seq"))
    first, last = _integer("from_seq", cp.get("from_seq")), _integer("to_seq", cp.get("to_seq"))
    if not first <= seq <= last:
        raise ReceiptError("the event is outside the checkpoint's range")
    try:
        payload = json.loads(r.get("event_payload"), parse_constant=_not_json)
    except (TypeError, ValueError):
        raise ReceiptError("event_payload is not valid JSON") from None
    if "payload" not in ev or not _same(payload, ev["payload"]):
        raise ReceiptError("event.payload differs from event_payload, which is what was hashed")
    prev = _hash("prev_hash", ev.get("prev_hash"))
    if seq == 1 and any(prev):
        raise ReceiptError("the first event must have a zero prev_hash")
    h = _sha256(_encode(
        "ledgerforge.event.v1", r["workspace_id"], str(seq), prev, ev.get("id"), ev.get("type"),
        ev.get("subject_type"), ev.get("subject_id"), ev.get("actor_id"),
        _time("occurred_at", ev.get("occurred_at")), r["event_payload"],
    ))
    if h.hex() != ev.get("hash"):
        raise ReceiptError("the event does not match its hash")
    if seq == last and cp.get("head_hash") != ev["hash"]:
        raise ReceiptError("head_hash is not the hash of the last event")
    if _climb(h, seq - first, last - first + 1, proof).hex() != cp.get("merkle_root"):
        raise ReceiptError("the proof does not lead to the checkpoint's root")
    verify_checkpoint(cp, trusted_keys)  # type: ignore[arg-type]
