const encoder = new TextEncoder();

export function utf8(s: string): Uint8Array<ArrayBuffer> { return encoder.encode(s) as Uint8Array<ArrayBuffer>; }

export function hex(b: Uint8Array): string {
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

/** Decodes exactly 32 bytes of lowercase hex, or returns null. */
export function parseHash(s: unknown): Uint8Array<ArrayBuffer> | null {
  if (typeof s !== "string" || !/^[0-9a-f]{64}$/.test(s)) return null;
  const out = new Uint8Array(32);
  for (let i = 0; i < 32; i++) out[i] = parseInt(s.slice(2 * i, 2 * i + 2), 16);
  return out;
}

/** Decodes canonical, padded base64 of a known length, or returns null. */
export function parseBase64(s: unknown, length: number): Uint8Array<ArrayBuffer> | null {
  if (typeof s !== "string") return null;
  try {
    const raw = atob(s);
    if (raw.length !== length || btoa(raw) !== s) return null;
    return Uint8Array.from(raw, (c) => c.charCodeAt(0));
  } catch {
    return null;
  }
}

export function concat(...parts: Uint8Array[]): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let at = 0;
  for (const p of parts) { out.set(p, at); at += p.length; }
  return out;
}

export async function sha256(b: Uint8Array<ArrayBuffer>): Promise<Uint8Array<ArrayBuffer>> {
  return new Uint8Array(await crypto.subtle.digest("SHA-256", b));
}
