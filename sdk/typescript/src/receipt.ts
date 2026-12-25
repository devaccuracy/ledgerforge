import { concat, hex, parseBase64, parseHash, sha256, utf8 } from "./crypto.js";
import type { Checkpoint, Receipt } from "./types.js";

export class ReceiptError extends Error {
  override name = "ReceiptError";
}

type Bytes = Uint8Array<ArrayBuffer>;

function hash(name: string, s: unknown): Bytes {
  const h = parseHash(s);
  if (!h) throw new ReceiptError(`${name} is not a hash of 64 lowercase hex digits`);
  return h;
}

function integer(name: string, n: unknown): number {
  if (!Number.isSafeInteger(n) || (n as number) < 1) throw new ReceiptError(`${name} is not a positive integer`);
  return n as number;
}

/** The hashed form of a time: UTC with exactly six fractional digits. */
function time(name: string, s: unknown): string {
  const m = typeof s === "string" ? /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z$/.exec(s) : null;
  const fraction = (m?.[2] ?? "").padEnd(6, "0");
  if (!m || /[1-9]/.test(fraction.slice(6))) throw new ReceiptError(`${name} is not a UTC time with at most microseconds`);
  return `${m[1]}.${fraction.slice(0, 6)}Z`;
}

/** Each field is an 8-byte big-endian length and its bytes. */
function encode(...fields: (string | Bytes)[]): Bytes {
  return concat(...fields.flatMap((f) => {
    if (typeof f !== "string" && !(f instanceof Uint8Array)) throw new ReceiptError("a field of the receipt is missing");
    const bytes = typeof f === "string" ? utf8(f) : f;
    const length = new Uint8Array(8);
    new DataView(length.buffer).setBigUint64(0, BigInt(bytes.length));
    return [length, bytes];
  }));
}

/** Nothing vouches for other fields, so a receipt that has them could mislead its reader. */
function only(name: string, o: object, ...allowed: string[]): void {
  if (Object.keys(o).some((k) => !allowed.includes(k))) throw new ReceiptError(`${name} has an unknown field`);
}

/** Same JSON value, including the order of members, as JSON.parse sees it. */
function same(a: unknown, b: unknown): boolean {
  if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) return Object.is(a, b);
  if (Array.isArray(a) !== Array.isArray(b)) return false;
  const x = Object.entries(a), y = Object.entries(b);
  return x.length === y.length && x.every(([k, v], i) => k === y[i]![0] && same(v, y[i]![1]));
}

async function climb(event: Bytes, index: number, size: number, path: Receipt["proof"]): Promise<Bytes> {
  let h = await sha256(concat(Uint8Array.of(0), event));
  let used = 0;
  // Position and size fix the side and number of steps, so a path has one valid shape.
  for (; size > 1; index = Math.floor(index / 2), size = Math.ceil(size / 2)) {
    if (index % 2 === 0 && index + 1 === size) continue; // an odd last node moves up unchanged
    const side = index % 2 === 0 ? "right" : "left";
    const step = path[used++];
    if (!step || step.side !== side) throw new ReceiptError("the proof has the wrong shape");
    const sibling = hash("a proof step", step.hash);
    h = await sha256(side === "left" ? concat(Uint8Array.of(1), sibling, h) : concat(Uint8Array.of(1), h, sibling));
  }
  if (used !== path.length) throw new ReceiptError("the proof has the wrong shape");
  return h;
}

/** Checks a checkpoint's signature against keys you trust (base64 Ed25519, from the audit status). */
export async function verifyCheckpoint(cp: Checkpoint, trustedKeys: readonly string[]): Promise<void> {
  const message = encode("ledgerforge.checkpoint.v1", cp.workspace_id, String(integer("from_seq", cp.from_seq)), String(integer("to_seq", cp.to_seq)),
    hash("merkle_root", cp.merkle_root), hash("head_hash", cp.head_hash), time("created_at", cp.created_at));
  if (!cp.key_id && !cp.signature) throw new ReceiptError("the checkpoint is not signed");
  for (const text of trustedKeys) {
    const raw = parseBase64(text, 32);
    if (!raw) throw new TypeError("a public key is 32 bytes in base64");
    if (hex((await sha256(raw)).slice(0, 8)) !== cp.key_id) continue;
    const signature = parseBase64(cp.signature, 64);
    const key = await crypto.subtle.importKey("raw", raw, { name: "Ed25519" }, false, ["verify"]);
    if (signature && await crypto.subtle.verify({ name: "Ed25519" }, key, signature, message)) return;
    throw new ReceiptError("the checkpoint signature is not valid");
  }
  throw new ReceiptError("the checkpoint is not signed by a trusted key");
}

/**
 * Proves offline that the event happened as the receipt says, under a checkpoint signed by a key
 * you trust. It throws ReceiptError otherwise. Get trusted keys once, over a channel you trust,
 * and never from the receipt's sender.
 */
export async function verifyReceipt(r: Receipt, trustedKeys: readonly string[]): Promise<void> {
  const ev = r?.event, cp = r?.checkpoint;
  if (r?.version !== "ledgerforge.receipt.v1") throw new ReceiptError("unsupported receipt version");
  if (!ev || !cp || !Array.isArray(r.proof)) throw new ReceiptError("the receipt is incomplete");
  only("the receipt", r, "version", "workspace_id", "event", "event_payload", "proof", "checkpoint");
  only("the event", ev, "id", "type", "subject_type", "subject_id", "actor_id", "payload", "occurred_at", "seq", "prev_hash", "hash");
  only("the checkpoint", cp, "workspace_id", "from_seq", "to_seq", "merkle_root", "head_hash", "key_id", "signature", "created_at");
  for (const step of r.proof) only("a proof step", step ?? {}, "side", "hash");
  if (!r.workspace_id || r.workspace_id !== cp.workspace_id) throw new ReceiptError("the receipt and its checkpoint name different workspaces");
  const seq = integer("seq", ev.seq), from = integer("from_seq", cp.from_seq), to = integer("to_seq", cp.to_seq);
  if (seq < from || seq > to) throw new ReceiptError("the event is outside the checkpoint's range");
  let payload: unknown;
  try {
    payload = JSON.parse(r.event_payload);
  } catch {
    throw new ReceiptError("event_payload is not valid JSON");
  }
  if (!same(payload, ev.payload)) throw new ReceiptError("event.payload differs from event_payload, which is what was hashed");
  const prev = hash("prev_hash", ev.prev_hash);
  if (seq === 1 && prev.some((b) => b !== 0)) throw new ReceiptError("the first event must have a zero prev_hash");
  const h = await sha256(encode("ledgerforge.event.v1", r.workspace_id, String(seq), prev, ev.id, ev.type, ev.subject_type,
    ev.subject_id, ev.actor_id, time("occurred_at", ev.occurred_at), r.event_payload));
  if (hex(h) !== ev.hash) throw new ReceiptError("the event does not match its hash");
  if (seq === to && cp.head_hash !== ev.hash) throw new ReceiptError("head_hash is not the hash of the last event");
  if (hex(await climb(h, seq - from, to - from + 1, r.proof)) !== cp.merkle_root) throw new ReceiptError("the proof does not lead to the checkpoint's root");
  await verifyCheckpoint(cp, trustedKeys);
}
