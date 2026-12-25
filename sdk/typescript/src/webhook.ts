import { concat, parseHash, utf8 } from "./crypto.js";
import type { WebhookEvent } from "./types.js";

export class WebhookSignatureError extends Error {
  override name = "WebhookSignatureError";
}

export interface VerifyWebhookOptions {
  /** Largest accepted difference between the signature's time and now. Default 300 seconds. */
  toleranceSeconds?: number;
  /** Current time in Unix seconds, for tests. */
  now?: number;
}

/**
 * Checks the LedgerForge-Signature header and returns the event. Pass the body exactly as it
 * was received: parsing and serializing it again changes the bytes that were signed.
 */
export async function verifyWebhook(
  body: string | Uint8Array, signature: string | null | undefined, secret: string, options: VerifyWebhookOptions = {},
): Promise<WebhookEvent> {
  if (!secret) throw new TypeError("a webhook secret is required");
  let time = "";
  const candidates: Uint8Array<ArrayBuffer>[] = [];
  for (const part of (signature ?? "").split(",")) {
    const i = part.indexOf("=");
    const name = part.slice(0, i).trim(), value = part.slice(i + 1).trim();
    if (name === "t") {
      if (time !== "") throw new WebhookSignatureError("the signature header is malformed");
      time = value;
    }
    const mac = name === "v1" ? parseHash(value) : null;
    if (mac) candidates.push(mac);
  }
  if (!/^[0-9]{1,12}$/.test(time) || candidates.length === 0) throw new WebhookSignatureError("the signature header is missing or malformed");
  const bytes = typeof body === "string" ? utf8(body) : body;
  const key = await crypto.subtle.importKey("raw", utf8(secret), { name: "HMAC", hash: "SHA-256" }, false, ["verify"]);
  const message = concat(utf8(time + "."), bytes);
  let ok = false;
  // subtle.verify compares in constant time.
  for (const mac of candidates) ok = (await crypto.subtle.verify("HMAC", key, mac, message)) || ok;
  if (!ok) throw new WebhookSignatureError("the signature does not match");
  const now = options.now ?? Date.now() / 1000;
  if (!(Math.abs(now - Number(time)) <= (options.toleranceSeconds ?? 300))) throw new WebhookSignatureError("the signature is too old");
  return JSON.parse(new TextDecoder().decode(bytes)) as WebhookEvent;
}
