import type * as t from "./types.js";

/**
 * An error answer from LedgerForge. Branch on `code`; `details` says which rule, the limit and
 * what is left. Look at `outcomeUnknown` first: when it is true, this is only the last answer,
 * and an earlier attempt or this one may have taken effect.
 */
export class LedgerForgeError extends Error {
  override name = "LedgerForgeError";
  constructor(
    readonly status: number, readonly code: t.ErrorCode, message: string,
    readonly details: Record<string, unknown> = {}, readonly requestId = "",
    /** The write may have happened. Repeat it with the same reference; never pay again under a new one. */
    readonly outcomeUnknown = false,
  ) { super(message); }
  /** True if a spending policy refused the call and nothing moved. */
  get isPolicyRefusal(): boolean { return !this.outcomeUnknown && this.code.startsWith("policy_"); }
}

/** No usable answer arrived. */
export class ConnectionError extends Error {
  override name = "ConnectionError";
  constructor(
    message: string, options?: ErrorOptions,
    /** The write may have happened. False for reads, and if nothing was sent. */
    readonly outcomeUnknown = false,
  ) { super(message, options); }
}

export interface CallOptions {
  /** Per attempt. Default 30 seconds. */
  timeoutMs?: number | undefined;
  /** For a whole call with its retries and pauses. Default 2 minutes. */
  deadlineMs?: number | undefined;
  /** Extra attempts for calls that are safe to repeat. Default 2. */
  maxRetries?: number | undefined;
  /** Stops calls. A write that was already sent may still take effect. */
  signal?: AbortSignal | undefined;
}

export interface ClientOptions extends CallOptions {
  /** https, or http for this machine only, unless `allowInsecureHttp` is set. */
  baseUrl: string;
  apiKey: string;
  /** Sends the key and payments unencrypted to other hosts. Only for networks you trust. */
  allowInsecureHttp?: boolean | undefined;
  fetch?: typeof fetch | undefined;
}

/** The transfer, and whether the reference had been used for it before. */
export type TransferResult = t.Transfer & { readonly replayed: boolean };

type Query = object;
interface Call {
  query?: Query; body?: unknown;
  /** Set for calls that cannot take effect twice: reads, and writes with a reference. */
  repeat?: "read" | "transfer" | "capture";
  /** A field that every real answer has; null if the answer has no body. */
  want?: "id" | "data" | "principal_id" | "workspace_id" | "balance" | "would_succeed" | null;
}

const id = encodeURIComponent;

function advice(repeat: Call["repeat"]): string {
  if (repeat === "transfer") return "The transfer may have been made: repeat the call with the same reference, or look the reference up, before paying again.";
  if (repeat === "capture") return "The capture may have been made: repeat the call with the same reference.";
  return "The call may have taken effect: check the current state before repeating it.";
}

function milliseconds(name: string, n: number): number {
  if (typeof n !== "number" || !(n > 0 && n < 2 ** 31)) throw new RangeError(`${name} must be a positive number below 2^31`);
  return n;
}

function parseBase(text: string, allowInsecureHttp: boolean): string {
  let u: URL;
  try { u = new URL(text); } catch { throw new TypeError("baseUrl must be an https URL"); }
  if ((u.protocol !== "https:" && u.protocol !== "http:") || u.username || u.password || u.search || u.hash)
    throw new TypeError("baseUrl must be an https URL without credentials, query or fragment");
  const local = u.hostname === "localhost" || u.hostname === "[::1]" || /^127\.\d+\.\d+\.\d+$/.test(u.hostname);
  if (u.protocol === "http:" && !local && !allowInsecureHttp)
    throw new TypeError("baseUrl must use https, because http would send the API key unencrypted; allowInsecureHttp permits it");
  return u.origin + u.pathname.replace(/\/+$/, "");
}

/** Whether an answer is what the call returns, and not a proxy's page or an empty body. */
function hasField(data: unknown, want: string): boolean {
  if (typeof data !== "object" || data === null) return false;
  const v = (data as Record<string, unknown>)[want];
  return want === "data" ? Array.isArray(v) : want === "would_succeed" ? typeof v === "boolean" : typeof v === "string" && v !== "";
}

class Http {
  readonly #base: string;
  readonly #key: string;
  readonly #fetch: typeof fetch;
  readonly #timeout: number;
  readonly #deadline: number;
  readonly #retries: number;
  readonly #signal: AbortSignal | undefined;

  constructor(readonly options: () => ClientOptions) {
    const o = options();
    this.#base = parseBase(o.baseUrl, o.allowInsecureHttp === true);
    // An invalid header value would be quoted in the error of fetch, and so reach logs.
    if (typeof o.apiKey !== "string" || !/^[\x21-\x7e]+$/.test(o.apiKey)) throw new TypeError("apiKey is empty or has characters that a key cannot have");
    this.#key = o.apiKey;
    this.#fetch = o.fetch ?? globalThis.fetch.bind(globalThis);
    this.#timeout = milliseconds("timeoutMs", o.timeoutMs ?? 30_000);
    this.#deadline = milliseconds("deadlineMs", o.deadlineMs ?? 120_000);
    this.#retries = o.maxRetries ?? 2;
    if (!Number.isSafeInteger(this.#retries) || this.#retries < 0) throw new RangeError("maxRetries must be a whole number, 0 or more");
    this.#signal = o.signal;
  }

  async send<T>(method: string, path: string, call: Call = {}): Promise<{ data: T; replayed: boolean }> {
    const { repeat = method === "GET" ? "read" : undefined, want = "id" } = call;
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(call.query ?? {})) if (v !== undefined) params.set(k, String(v));
    const url = `${this.#base}${path}${params.size ? `?${params}` : ""}`;
    const headers: Record<string, string> = { Authorization: `Bearer ${this.#key}`, Accept: "application/json" };
    const init: RequestInit = { method, headers, redirect: "error" };
    if (call.body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(call.body); // once, so that every attempt sends the same bytes
    }
    const end = performance.now() + this.#deadline;
    const attempts = repeat ? this.#retries + 1 : 1;
    let unknown = false; // whether any attempt of a write may have taken effect
    const lost = (why: string, cause?: unknown) => {
      unknown = repeat !== "read";
      return new ConnectionError(`${method} ${path}: ${why}${unknown ? `. ${advice(repeat)}` : ""}`, { cause }, unknown);
    };
    if (this.#signal?.aborted) throw new ConnectionError(`${method} ${path} was not sent: aborted`, { cause: this.#signal.reason });
    for (let attempt = 1; ; attempt++) {
      let failure: Error, wait = Math.min(8000, 250 * 2 ** (attempt - 1)) * (0.5 + Math.random() / 2);
      try {
        const { r, text } = await this.#attempt(url, init, Math.min(this.#timeout, end - performance.now()));
        if (r.ok) {
          const data = want === null ? undefined : parse(text);
          if (want === null ? r.status === 204 : hasField(data, want)) return { data: data as T, replayed: r.headers.get("Idempotent-Replayed") === "true" };
          failure = lost(`the answer with status ${r.status} is not from LedgerForge`);
        } else {
          const e = readError(text);
          if (repeat !== "read" && (!e || r.status >= 500)) unknown = true;
          const message = e?.message ?? `unexpected response with status ${r.status}`;
          failure = new LedgerForgeError(r.status, e?.code ?? (r.status >= 500 ? "unavailable" : "invalid_request"), unknown ? `${message}. ${advice(repeat)}` : message,
            e?.details ?? {}, e?.request_id ?? r.headers.get("X-Request-Id") ?? "", unknown);
          if (r.status !== 429 && r.status < 500) throw failure;
          const after = Number(r.headers.get("Retry-After"));
          if (after > 0) wait = Math.min(after, 60) * 1000;
        }
      } catch (e) {
        if (e instanceof LedgerForgeError) throw e;
        failure = lost("no usable answer", e);
      }
      if (attempt >= attempts || this.#signal?.aborted || performance.now() + wait >= end) throw failure;
      await this.#pause(wait);
      if (this.#signal?.aborted) throw failure;
    }
  }

  /** One request with its whole answer, given up after `ms` or when the caller aborts. */
  async #attempt(url: string, init: RequestInit, ms: number): Promise<{ r: Response; text: string }> {
    const controller = new AbortController();
    let stop!: (reason: unknown) => void;
    const stopped = new Promise<never>((_, reject) => { stop = (reason) => { controller.abort(reason); reject(reason); }; });
    const onAbort = () => stop(this.#signal?.reason);
    const timer = setTimeout(() => stop(new Error("timed out")), Math.max(1, ms));
    this.#signal?.addEventListener("abort", onAbort, { once: true });
    const fetch = this.#fetch;
    const answer = async () => { const r = await fetch(url, { ...init, signal: controller.signal }); return { r, text: await r.text() }; };
    try {
      return await Promise.race([answer(), stopped]);
    } finally {
      clearTimeout(timer);
      this.#signal?.removeEventListener("abort", onAbort);
    }
  }

  #pause(ms: number): Promise<void> {
    return new Promise((resolve) => {
      const done = () => { clearTimeout(timer); this.#signal?.removeEventListener("abort", done); resolve(); };
      const timer = setTimeout(done, ms);
      this.#signal?.addEventListener("abort", done, { once: true });
    });
  }

  async get<T>(path: string, query?: Query, want: Call["want"] = "id"): Promise<T> { return (await this.send<T>("GET", path, { ...(query && { query }), want })).data; }
  page<T>(path: string, query?: Query): Promise<t.Page<T>> { return this.get(path, query, "data"); }
  async post<T>(path: string, body?: unknown): Promise<T> { return (await this.send<T>("POST", path, { body })).data; }

  async *each<T>(path: string, query: t.ListParams = {}): AsyncGenerator<T, void, undefined> {
    let cursor = query.cursor;
    const seen = new Set([cursor]);
    do {
      const page: t.Page<T> = await this.page(path, { ...query, cursor });
      yield* page.data;
      cursor = page.next_cursor;
      if (cursor && seen.has(cursor)) throw new ConnectionError(`GET ${path}: the server repeated a cursor`);
      seen.add(cursor);
    } while (cursor);
  }
}

function parse(text: string): unknown {
  try { return JSON.parse(text); } catch { return undefined; }
}

interface ErrorBody { code: string; message: string; details?: Record<string, unknown>; request_id?: string }

/** The error in an answer, or undefined if something else, such as a proxy, answered. */
function readError(text: string): ErrorBody | undefined {
  const e = (parse(text) as { error?: ErrorBody } | null | undefined)?.error;
  return typeof e?.code === "string" && e.code && typeof e.message === "string" ? e : undefined;
}

/** Client for one workspace. `list` returns one page; `each` iterates over all pages. */
export class LedgerForge {
  readonly #http: Http;
  readonly transfers: Transfers;
  readonly accounts: Accounts;
  readonly ledgers: Ledgers;
  readonly agents: Agents;
  readonly keys: Keys;
  readonly policies: Policies;
  readonly approvals: Approvals;
  readonly events: Events;
  readonly receipts: Receipts;

  constructor(options: ClientOptions) {
    const fixed = { ...options };
    const http = this.#http = new Http(() => fixed); // a function, so that printing the client does not show the key
    this.transfers = new Transfers(http);
    this.accounts = new Accounts(http);
    this.ledgers = new Ledgers(http);
    this.agents = new Agents(http);
    this.keys = new Keys(http);
    this.policies = new Policies(http);
    this.approvals = new Approvals(http);
    this.events = new Events(http);
    this.receipts = new Receipts(http);
  }

  /** The same client with other limits or an AbortSignal, for one call or many. */
  withOptions(options: CallOptions): LedgerForge { return new LedgerForge({ ...this.#http.options(), ...options }); }

  /** Who the key belongs to, its effective policy and remaining budgets. */
  me(): Promise<t.Me> { return this.#http.get("/v2/me", undefined, "workspace_id"); }
}

class Transfers {
  constructor(private readonly http: Http) {}
  /**
   * Moves money. Retried automatically, because the reference makes it safe. Check `status`:
   * "awaiting_approval" means that nothing has moved yet.
   */
  async create(input: t.CreateTransfer): Promise<TransferResult> { return this.#make("/v2/transfers", input); }
  /** Reserves money until capture or release. */
  hold(input: t.HoldTransfer): Promise<TransferResult> { return this.create({ ...input, mode: "hold" }); }
  async preview(input: t.CreateTransfer): Promise<t.Preview> {
    return (await this.http.send<t.Preview>("POST", "/v2/transfers/preview", { body: input, repeat: "read", want: "would_succeed" })).data;
  }
  /** Pays a hold. Retried only with a reference, which makes sure that it cannot pay twice. */
  async capture(transferId: string, input: t.CaptureTransfer = {}): Promise<t.Transfer> {
    return (await this.http.send<t.Transfer>("POST", `/v2/transfers/${id(transferId)}/capture`, { body: input, ...(input.reference && { repeat: "capture" as const }) })).data;
  }
  release(transferId: string): Promise<t.Transfer> { return this.http.post(`/v2/transfers/${id(transferId)}/release`); }
  /** Returns money. Retried automatically, because the reference makes it safe. */
  reverse(transferId: string, input: t.ReverseTransfer): Promise<TransferResult> { return this.#make(`/v2/transfers/${id(transferId)}/reverse`, input); }
  get(transferId: string): Promise<t.Transfer> { return this.http.get(`/v2/transfers/${id(transferId)}`); }
  getByReference(reference: string): Promise<t.Transfer> { return this.get(`ref:${reference}`); }
  list(filter: t.TransferFilter = {}): Promise<t.Page<t.Transfer>> { return this.http.page("/v2/transfers", filter); }
  each(filter: t.TransferFilter = {}): AsyncGenerator<t.Transfer> { return this.http.each("/v2/transfers", filter); }

  async #make(path: string, body: unknown): Promise<TransferResult> {
    const { data, replayed } = await this.http.send<t.Transfer>("POST", path, { body, repeat: "transfer" });
    return { ...data, replayed };
  }
}

/** Accounts can be named by ID or by "@code". */
class Accounts {
  constructor(private readonly http: Http) {}
  create(input: t.CreateAccount): Promise<t.Account> { return this.http.post("/v2/accounts", input); }
  get(account: string): Promise<t.Account> { return this.http.get(`/v2/accounts/${id(account)}`); }
  async update(account: string, input: t.UpdateAccount): Promise<t.Account> {
    return (await this.http.send<t.Account>("PATCH", `/v2/accounts/${id(account)}`, { body: input })).data;
  }
  /** Live balances, or those at a past time (without holds). */
  balances(account: string, at?: t.Time): Promise<t.Balances> { return this.http.get(`/v2/accounts/${id(account)}/balances`, { at }, "balance"); }
  list(filter: t.AccountFilter = {}): Promise<t.Page<t.Account>> { return this.http.page("/v2/accounts", filter); }
  each(filter: t.AccountFilter = {}): AsyncGenerator<t.Account> { return this.http.each("/v2/accounts", filter); }
  listEntries(account: string, params: t.ListParams = {}): Promise<t.Page<t.Entry>> { return this.http.page(`/v2/accounts/${id(account)}/entries`, params); }
  eachEntry(account: string, params: t.ListParams = {}): AsyncGenerator<t.Entry> { return this.http.each(`/v2/accounts/${id(account)}/entries`, params); }
}

class Ledgers {
  constructor(private readonly http: Http) {}
  create(input: t.CreateLedger): Promise<t.Ledger> { return this.http.post("/v2/ledgers", input); }
  get(ledgerId: string): Promise<t.Ledger> { return this.http.get(`/v2/ledgers/${id(ledgerId)}`); }
  list(params: t.ListParams = {}): Promise<t.Page<t.Ledger>> { return this.http.page("/v2/ledgers", params); }
  each(params: t.ListParams = {}): AsyncGenerator<t.Ledger> { return this.http.each("/v2/ledgers", params); }
}

/** Agents, and also services and humans. */
class Agents {
  constructor(private readonly http: Http) {}
  create(input: t.CreateAgent): Promise<t.Principal> { return this.http.post("/v2/agents", input); }
  get(agentId: string): Promise<t.Principal> { return this.http.get(`/v2/agents/${id(agentId)}`); }
  list(filter: t.AgentFilter = {}): Promise<t.Page<t.Principal>> { return this.http.page("/v2/agents", filter); }
  each(filter: t.AgentFilter = {}): AsyncGenerator<t.Principal> { return this.http.each("/v2/agents", filter); }
  /** Stops the agent and everything it delegated to, at once. */
  freeze(agentId: string, reason = ""): Promise<t.Principal> { return this.http.post(`/v2/agents/${id(agentId)}/freeze`, { reason }); }
  unfreeze(agentId: string): Promise<t.Principal> { return this.http.post(`/v2/agents/${id(agentId)}/unfreeze`); }
  /** Permanent, and includes descendants and keys. */
  revoke(agentId: string): Promise<t.Principal> { return this.http.post(`/v2/agents/${id(agentId)}/revoke`); }
}

class Keys {
  constructor(private readonly http: Http) {}
  /** The only response with `secret`. */
  create(agentId: string, input: t.CreateKey): Promise<t.APIKey> { return this.http.post(`/v2/agents/${id(agentId)}/keys`, input); }
  async list(agentId: string): Promise<t.APIKey[]> { return (await this.http.page<t.APIKey>(`/v2/agents/${id(agentId)}/keys`)).data; }
  async revoke(keyId: string): Promise<t.APIKey> { return (await this.http.send<t.APIKey>("DELETE", `/v2/keys/${id(keyId)}`)).data; }
}

class Policies {
  constructor(private readonly http: Http) {}
  get(agentId: string): Promise<t.Policy> { return this.http.get(`/v2/agents/${id(agentId)}/policy`, undefined, "principal_id"); }
  async put(agentId: string, document: t.PutPolicy): Promise<t.Policy> {
    return (await this.http.send<t.Policy>("PUT", `/v2/agents/${id(agentId)}/policy`, { body: document, want: "principal_id" })).data;
  }
  async delete(agentId: string, version: t.PolicyVersion = {}): Promise<void> {
    await this.http.send("DELETE", `/v2/agents/${id(agentId)}/policy`, { query: { expected_version: version.expected_version }, want: null });
  }
  /** What the agent may really do after its ancestors' policies, with remaining budgets. */
  effective(agentId: string): Promise<t.EffectivePolicy> { return this.http.get(`/v2/agents/${id(agentId)}/effective-policy`, undefined, "principal_id"); }
}

class Approvals {
  constructor(private readonly http: Http) {}
  get(approvalId: string): Promise<t.Approval> { return this.http.get(`/v2/approvals/${id(approvalId)}`); }
  list(filter: t.ApprovalFilter = {}): Promise<t.Page<t.Approval>> { return this.http.page("/v2/approvals", filter); }
  each(filter: t.ApprovalFilter = {}): AsyncGenerator<t.Approval> { return this.http.each("/v2/approvals", filter); }
  approve(approvalId: string, reason = ""): Promise<t.Approval> { return this.http.post(`/v2/approvals/${id(approvalId)}/approve`, { reason }); }
  reject(approvalId: string, reason = ""): Promise<t.Approval> { return this.http.post(`/v2/approvals/${id(approvalId)}/reject`, { reason }); }
}

class Events {
  constructor(private readonly http: Http) {}
  /** `type` may be exact, or a prefix such as "transfer.*". */
  list(filter: t.EventFilter = {}): Promise<t.Page<t.LedgerEvent>> { return this.http.page("/v2/events", filter); }
  each(filter: t.EventFilter = {}): AsyncGenerator<t.LedgerEvent> { return this.http.each("/v2/events", filter); }
}

class Receipts {
  constructor(private readonly http: Http) {}
  /** Fails with code "invalid_state" until every event of the transfer is sealed, usually seconds. */
  async forTransfer(transferId: string): Promise<t.Receipt[]> { return (await this.http.page<t.Receipt>(`/v2/transfers/${id(transferId)}/receipts`)).data; }
}
