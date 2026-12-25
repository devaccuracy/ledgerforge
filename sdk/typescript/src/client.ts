import type * as t from "./types.js";

/** A refusal from LedgerForge. Branch on `code`; `details` says which rule, the limit and what is left. */
export class LedgerForgeError extends Error {
  override name = "LedgerForgeError";
  constructor(
    readonly status: number, readonly code: t.ErrorCode, message: string,
    readonly details: Record<string, unknown> = {}, readonly requestId = "",
  ) { super(message); }
  /** True for refusals by a spending policy. */
  get isPolicyRefusal(): boolean { return this.code.startsWith("policy_"); }
}

/** No answer arrived. The request may or may not have taken effect. */
export class ConnectionError extends Error {
  override name = "ConnectionError";
}

export interface ClientOptions {
  baseUrl: string;
  apiKey: string;
  /** Per attempt. Default 30 seconds. */
  timeoutMs?: number;
  /** Extra attempts for calls that are safe to repeat. Default 2. */
  maxRetries?: number;
  fetch?: typeof fetch;
}

/** The transfer, and whether the reference had been used for it before. */
export type TransferResult = t.Transfer & { readonly replayed: boolean };

type Query = object;
interface Call { query?: Query; body?: unknown; retry?: boolean }

const id = encodeURIComponent;
const pause = (ms: number) => new Promise<void>((done) => setTimeout(done, ms));

class Http {
  readonly #o: Required<Omit<ClientOptions, "fetch">> & { fetch: typeof fetch };
  constructor(o: ClientOptions) {
    if (!o.baseUrl || !o.apiKey) throw new TypeError("baseUrl and apiKey are required");
    this.#o = { timeoutMs: 30_000, maxRetries: 2, fetch: globalThis.fetch.bind(globalThis), ...o, baseUrl: o.baseUrl.replace(/\/+$/, "") };
  }

  /** Repeats only calls that cannot take effect twice: reads, and those marked `retry`. */
  async send<T>(method: string, path: string, call: Call = {}): Promise<{ data: T; replayed: boolean }> {
    const params = new URLSearchParams();
    for (const [k, v] of Object.entries(call.query ?? {})) if (v !== undefined) params.set(k, String(v));
    const url = `${this.#o.baseUrl}${path}${params.size ? `?${params}` : ""}`;
    const attempts = method === "GET" || call.retry ? this.#o.maxRetries + 1 : 1;
    for (let attempt = 1; ; attempt++) {
      let failure: Error, wait = Math.min(8000, 250 * 2 ** (attempt - 1)) * (0.5 + Math.random() / 2);
      try {
        const r = await this.#o.fetch(url, {
          method, redirect: "error", signal: AbortSignal.timeout(this.#o.timeoutMs),
          headers: { Authorization: `Bearer ${this.#o.apiKey}`, Accept: "application/json", ...(call.body === undefined ? {} : { "Content-Type": "application/json" }) },
          ...(call.body === undefined ? {} : { body: JSON.stringify(call.body) }),
        });
        const text = await r.text();
        if (r.ok) return { data: (text ? JSON.parse(text) : undefined) as T, replayed: r.headers.get("Idempotent-Replayed") === "true" };
        const e = toError(r.status, text, r.headers.get("X-Request-Id") ?? "");
        if (r.status !== 429 && r.status < 500) throw e;
        failure = e;
        const after = Number(r.headers.get("Retry-After"));
        if (after > 0) wait = Math.min(after, 60) * 1000;
      } catch (e) {
        if (e instanceof LedgerForgeError) throw e;
        failure = new ConnectionError(`${method} ${path} got no usable answer`, { cause: e });
      }
      if (attempt >= attempts) throw failure;
      await pause(wait);
    }
  }

  async get<T>(path: string, query?: Query): Promise<T> { return (await this.send<T>("GET", path, query ? { query } : {})).data; }
  async post<T>(path: string, body?: unknown): Promise<T> { return (await this.send<T>("POST", path, { body })).data; }

  async *each<T>(path: string, query: t.ListParams = {}): AsyncGenerator<T, void, undefined> {
    let cursor = query.cursor;
    do {
      const page: t.Page<T> = await this.get(path, { ...query, cursor });
      yield* page.data;
      cursor = page.next_cursor;
    } while (cursor);
  }
}

function toError(status: number, text: string, requestId: string): LedgerForgeError {
  try {
    const { error: e } = JSON.parse(text) as { error: { code: string; message: string; details?: Record<string, unknown>; request_id?: string } };
    if (typeof e.code === "string") return new LedgerForgeError(status, e.code, e.message, e.details ?? {}, e.request_id ?? requestId);
  } catch { /* a proxy answered instead of LedgerForge */ }
  return new LedgerForgeError(status, status >= 500 ? "unavailable" : "invalid_request", `unexpected response with status ${status}`, {}, requestId);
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
    const http = this.#http = new Http(options);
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

  /** Who the key belongs to, its effective policy and remaining budgets. */
  me(): Promise<t.Me> { return this.#http.get("/v2/me"); }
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
    return (await this.http.send<t.Preview>("POST", "/v2/transfers/preview", { body: input, retry: true })).data;
  }
  /** Pays a hold. Retried only with a reference, which makes sure that it cannot pay twice. */
  async capture(transferId: string, input: t.CaptureTransfer = {}): Promise<t.Transfer> {
    return (await this.http.send<t.Transfer>("POST", `/v2/transfers/${id(transferId)}/capture`, { body: input, retry: !!input.reference })).data;
  }
  release(transferId: string): Promise<t.Transfer> { return this.http.post(`/v2/transfers/${id(transferId)}/release`); }
  /** Returns money. Retried automatically, because the reference makes it safe. */
  reverse(transferId: string, input: t.ReverseTransfer): Promise<TransferResult> { return this.#make(`/v2/transfers/${id(transferId)}/reverse`, input); }
  get(transferId: string): Promise<t.Transfer> { return this.http.get(`/v2/transfers/${id(transferId)}`); }
  getByReference(reference: string): Promise<t.Transfer> { return this.get(`ref:${reference}`); }
  list(filter: t.TransferFilter = {}): Promise<t.Page<t.Transfer>> { return this.http.get("/v2/transfers", filter); }
  each(filter: t.TransferFilter = {}): AsyncGenerator<t.Transfer> { return this.http.each("/v2/transfers", filter); }

  async #make(path: string, body: unknown): Promise<TransferResult> {
    const { data, replayed } = await this.http.send<t.Transfer>("POST", path, { body, retry: true });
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
  balances(account: string, at?: t.Time): Promise<t.Balances> { return this.http.get(`/v2/accounts/${id(account)}/balances`, { at }); }
  list(filter: t.AccountFilter = {}): Promise<t.Page<t.Account>> { return this.http.get("/v2/accounts", filter); }
  each(filter: t.AccountFilter = {}): AsyncGenerator<t.Account> { return this.http.each("/v2/accounts", filter); }
  listEntries(account: string, params: t.ListParams = {}): Promise<t.Page<t.Entry>> { return this.http.get(`/v2/accounts/${id(account)}/entries`, params); }
  eachEntry(account: string, params: t.ListParams = {}): AsyncGenerator<t.Entry> { return this.http.each(`/v2/accounts/${id(account)}/entries`, params); }
}

class Ledgers {
  constructor(private readonly http: Http) {}
  create(input: t.CreateLedger): Promise<t.Ledger> { return this.http.post("/v2/ledgers", input); }
  get(ledgerId: string): Promise<t.Ledger> { return this.http.get(`/v2/ledgers/${id(ledgerId)}`); }
  list(params: t.ListParams = {}): Promise<t.Page<t.Ledger>> { return this.http.get("/v2/ledgers", params); }
  each(params: t.ListParams = {}): AsyncGenerator<t.Ledger> { return this.http.each("/v2/ledgers", params); }
}

/** Agents, and also services and humans. */
class Agents {
  constructor(private readonly http: Http) {}
  create(input: t.CreateAgent): Promise<t.Principal> { return this.http.post("/v2/agents", input); }
  get(agentId: string): Promise<t.Principal> { return this.http.get(`/v2/agents/${id(agentId)}`); }
  list(filter: t.AgentFilter = {}): Promise<t.Page<t.Principal>> { return this.http.get("/v2/agents", filter); }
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
  create(agentId: string, input: t.CreateKey = {}): Promise<t.APIKey> { return this.http.post(`/v2/agents/${id(agentId)}/keys`, input); }
  async list(agentId: string): Promise<t.APIKey[]> { return (await this.http.get<t.Page<t.APIKey>>(`/v2/agents/${id(agentId)}/keys`)).data; }
  async revoke(keyId: string): Promise<t.APIKey> { return (await this.http.send<t.APIKey>("DELETE", `/v2/keys/${id(keyId)}`)).data; }
}

class Policies {
  constructor(private readonly http: Http) {}
  get(agentId: string): Promise<t.Policy> { return this.http.get(`/v2/agents/${id(agentId)}/policy`); }
  async put(agentId: string, document: t.PolicyDocument): Promise<t.Policy> {
    return (await this.http.send<t.Policy>("PUT", `/v2/agents/${id(agentId)}/policy`, { body: document })).data;
  }
  async delete(agentId: string): Promise<void> { await this.http.send("DELETE", `/v2/agents/${id(agentId)}/policy`); }
  /** What the agent may really do after its ancestors' policies, with remaining budgets. */
  effective(agentId: string): Promise<t.EffectivePolicy> { return this.http.get(`/v2/agents/${id(agentId)}/effective-policy`); }
}

class Approvals {
  constructor(private readonly http: Http) {}
  get(approvalId: string): Promise<t.Approval> { return this.http.get(`/v2/approvals/${id(approvalId)}`); }
  list(filter: t.ApprovalFilter = {}): Promise<t.Page<t.Approval>> { return this.http.get("/v2/approvals", filter); }
  each(filter: t.ApprovalFilter = {}): AsyncGenerator<t.Approval> { return this.http.each("/v2/approvals", filter); }
  approve(approvalId: string, reason = ""): Promise<t.Approval> { return this.http.post(`/v2/approvals/${id(approvalId)}/approve`, { reason }); }
  reject(approvalId: string, reason = ""): Promise<t.Approval> { return this.http.post(`/v2/approvals/${id(approvalId)}/reject`, { reason }); }
}

class Events {
  constructor(private readonly http: Http) {}
  /** `type` may be exact, or a prefix such as "transfer.*". */
  list(filter: t.EventFilter = {}): Promise<t.Page<t.LedgerEvent>> { return this.http.get("/v2/events", filter); }
  each(filter: t.EventFilter = {}): AsyncGenerator<t.LedgerEvent> { return this.http.each("/v2/events", filter); }
}

class Receipts {
  constructor(private readonly http: Http) {}
  /** Fails with code "invalid_state" until every event of the transfer is sealed, usually seconds. */
  async forTransfer(transferId: string): Promise<t.Receipt[]> { return (await this.http.get<t.Page<t.Receipt>>(`/v2/transfers/${id(transferId)}/receipts`)).data; }
}
