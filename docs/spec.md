# LedgerForge v2 specification

LedgerForge is a double-entry ledger where AI agents are first-class actors. This document
defines behaviour. The Go contracts in `internal/domain` define names and shapes, and the
schema in `internal/store/migrations` defines storage. If they disagree, fix the disagreement.

## Principles

1. **PostgreSQL decides.** Balances, budgets, approvals and idempotency are settled inside one
   database transaction. There is no queue, cache or lock service to disagree with it.
2. **Agents are denied by default.** An agent with no policy on its delegation path cannot
   move money.
3. **Unbalanced transfers cannot be expressed.** A leg is one debit and one equal credit.
4. **History is appended, never edited.** Corrections are new transfers.
5. **Every refusal explains itself:** which rule, whose rule, the limit, what is used, what is left.

## Money

- Amounts are integers in minor units, sent as JSON strings: `"1250"` is 12.50 USD.
  JSON numbers are rejected. At most 36 digits. Transfer amounts are greater than zero.
- An asset has a code and a scale (decimal places) per workspace. Scale never changes once set.
- An account has one asset. A leg's asset must match both of its accounts (`asset_mismatch`).
  Currency exchange is modelled as two legs through exchange accounts.

## Accounts

`balance = posted_credits - posted_debits`; `available = balance - held_debits`.

- A debit (posted or held) must leave `available >= floor`, else `insufficient_funds` (422) with
  details `account_id`, `available`, `requested`, `floor`. Floor defaults to 0; null is unbounded.
- Incoming held funds (`held_credits`) are never available.
- With several legs, the check applies to each account's net position after the whole transfer.
- A frozen account accepts no new debits or credits, but existing holds may be released.
  Only an account whose four counters net to zero, with nothing held, can be closed.
- Lowering `available` through a floor change is allowed; it only affects later debits.

## Transfers

| Status | Meaning | Next |
| --- | --- | --- |
| `scheduled` | Will execute at `execute_at`. Nothing is reserved. | posted, held, awaiting_approval, failed, released |
| `awaiting_approval` | Funds are reserved until an independent decision. | posted, held, rejected, expired, released |
| `held` | Funds are reserved. | posted, released, expired |
| `posted` | Some or all funds moved. | final |
| `released`, `rejected`, `expired`, `failed` | No funds moved. | final |

- **Entries.** Posting writes a `posted` debit and credit per leg. Holding writes `held` ones.
  Capturing writes negative `held` entries and positive `posted` ones. Releasing writes
  negative `held` entries. Account counters change by exactly the same amounts in the same
  transaction, and `version` increases by one per changed account.
- **Idempotency.** `reference` is unique per workspace. Repeating it with identical details
  returns the original transfer. Different details give `reference_conflict` (409). The
  fingerprint covers kind, mode, legs, reversed transfer, execute_at, expires_at and the
  initiating principal; it excludes description, metadata, intent and effective_at.
  Refused and failed requests do not consume the reference, except a scheduled transfer
  that failed at execution. Two simultaneous requests with one reference must yield one
  transfer, and both callers get it.
- **Capture** may be partial. The remainder is released unless `keep_open`. A final capture of
  any amount ends as `posted`; `legs[].captured` holds the true amounts. Over-capturing gives
  `capture_exceeds_hold` (422). A capture with `keep_open` must carry a `reference`, unique per
  transfer. Repeating it returns the transfer as it is now without capturing again; different
  legs under the same reference give `reference_conflict` (409).
- **Who may settle.** An agent may capture or release only transfers started by itself or its
  descendants, otherwise `policy_denied`. Services and people with `transfers:write` may settle any.
- **Effective time.** Entries carry the transfer's `effective_at` when it posts at once. A capture
  is always effective when it happens. A transfer posted by an approval is effective at the time of
  the decision, unless the caller backdated it by more than the allowed clock skew. So an entry's
  `effective_at` is either its transfer's or the `occurred_at` of the event that moved the funds.
- **Waiting reserves funds.** A transfer that passes money through an empty account in one step
  cannot wait for approval, because each source must have the funds to reserve. It is refused with
  `insufficient_funds`, and the message says so.
- **Reversal** is a new transfer with source and destination swapped, linked by `reverses_id`,
  and is subject to the caller's policy. The total reversed per leg cannot exceed what was
  captured (`reversal_exceeds_posted`, 422). Reversals cannot be reversed. A reversal may take
  the original destination below its floor only if that account's floor allows it. An agent may
  reverse, or preview reversing, only transfers it may settle: its own and those of its descendants.
- **Preview** runs the same decisions and changes nothing. `effects`, the balances before and after,
  is filled only for a caller with `ledger:read`, and is empty when policy refuses.
- **Balances in errors.** Without `ledger:read`, an `insufficient_funds` error names the account but not
  what it has or its floor, for a preview, transfer, batch or reversal, over HTTP and MCP alike. A
  scheduled transfer that fails stores only the code.
- **Expiry.** A hold past `expires_at` is released by the worker and cannot be captured, even
  if the worker has not run yet. The worker handles expiries before scheduled transfers.
- **Scheduled transfers** are admitted at execution, under the policy in force then. A transfer
  whose initiator is revoked or frozen, or whose workspace is halted at that moment fails for good,
  and the refusal is recorded in the same transaction. Scopes were checked when it was scheduled:
  taking a scope away from a person does not cancel what they scheduled, revoking or freezing them does.
  A malfunction, such as a lock that stays taken for 5 seconds or a policy that cannot be read, is not a
  refusal: the worker tries again after 2, 4, 8 seconds and so on, up to 10 minutes. Changing or deleting
  any policy in the workspace ends that wait; for any other repair it can take up to 10 minutes to show.
- **Batch** is one database transaction. One failure rolls back everything, and the error's
  details carry `index`. Policy denials in a batch are still recorded.
- **A stalled server does not keep its locks.** On every connection PostgreSQL ends a transaction that
  is idle for 10 seconds, and TCP keepalives notice a vanished host within about 30 seconds. A request
  waits at most 20 seconds for a lock, so a payment, freeze or halt gets through once the stalled
  session has ended; past that it fails with `unavailable` (503) and can be repeated. Read-only
  transactions, such as audit verification, and migrations have no idle limit, and the lock that
  elects the scheduler has one of 2 minutes.
- Transactions follow the lock order in `internal/domain/ports.go`.

## Principals, scopes and keys

- Kinds: `agent`, `service`, `human`. Delegation is a tree of at most 8 levels, fixed at creation.
- A caller with `agents:delegate` creates children under itself only. `agents:manage` creates
  roots or children of anyone. Child scopes must be a subset of the parent's
  (`scope_exceeds_parent`). `*` never includes `agents:manage` or `approvals:decide`.
  A caller cannot grant scopes it does not hold, unless it is an operator.
- **An agent can never hold `agents:manage` or `approvals:decide`.** Only services and humans can,
  so no agent can create authority outside its own tree or approve a payment. They are refused at
  creation, and ignored for every principal with an agent on its path.
- Only an operator can grant `approvals:decide`, or create a key for a principal that holds it.
  People get it through `Act-As`.
- **`Act-As` scopes belong to one request** and are not stored, so requests of one person with
  different scopes do not affect each other. They limit what the person can grant in that request,
  not what its children hold later. The stored scopes of a person, empty unless an operator created
  the person with some, apply only to keys that an operator creates for the person.
- Only an operator can create keys for a principal with an `external_id`, because a key acts as that
  person without the operator. For automation, create a service without one and use its key.
- Only an operator can revoke a person (a `human` with an `external_id`), directly or by revoking an
  ancestor, or change that person's policy. Everyone else, including the person, gets `forbidden`:
  people are managed by whoever runs LedgerForge. Freezing them stays allowed, because it can be lifted.
- A caller with a policy on its own path cannot create roots, and cannot create keys, change
  policies or create children outside its own subtree, even with `agents:manage`; otherwise it
  could escape its own limits. It may still freeze others, which only reduces authority.
- An action of a caller that is being frozen or revoked either finishes before the freeze or
  revocation returns, or is refused. The same holds for revoking a key and the requests that use it.
  This covers every write: money, accounts, ledgers, assets, principals, keys, policies and webhooks.
- Keys look like `lfk_<26 char id>_<43 char secret>`. Only a SHA-256 hash of the secret is
  stored; it has 256 random bits, so a slow hash adds nothing. Compare in constant time.
  Status, expiry and revocation are read from PostgreSQL on every request. A revoked
  ancestor disables all descendants. `last_used_at` is updated at most once a minute.
- Principals without `agents:read` can still read themselves and their own descendants,
  policies, budgets and approvals.

## Policy

A policy is an allowlist document attached to a principal. The **effective** policy is the
intersection along the path to the root: every ancestor must allow the transfer.

Evaluation order, which fixes the reported reason. The first failure wins, and within one
step the ancestor nearest the root is reported:

1. workspace halted: `policy_workspace_halted`
2. any principal on the path frozen: `policy_frozen`
3. an agent with no policy on its path, or any `deny_all`: `policy_denied`
4. `require_intent` without a rationale: `policy_intent_required`
5. no rule for the asset: `policy_asset_not_allowed`
6. account or ledger not in a non-empty allowlist: `policy_account_not_allowed`. Account and
   ledger lists for one side are alternatives: a leg passes if either list contains it.
7. total over `max_transfer`: `policy_max_transfer_exceeded`
8. hourly, daily, lifetime: `policy_hourly_limit_exceeded`, `policy_daily_limit_exceeded`,
   `policy_lifetime_limit_exceeded`
9. transfer count: `policy_velocity_exceeded`
10. total over `approval_above`: `approval_required`

- Totals are per asset over all legs of one transfer, so splitting gains nothing. One transfer
  counts once for velocity.
- Services and humans with no policy on their path are unrestricted, within their scopes.
- Windows are UTC clock hours and days. Usage is charged to **every principal on the path**, so
  children share their ancestors' budgets. Two concurrent transfers cannot both take the last
  of a budget.
- Released funds return to the windows they were charged to, for all ancestors. Reversals never
  give budget back.
- Refusal details: `principal_id` (whose rule), `rule`, `asset`, `limit`, `used`, `requested`,
  `remaining`. Amounts are strings in minor units. Messages are for people and models: they show
  amounts in the asset's scale (`30,000.00 USD`) and principals by name.
- A child policy may only narrow: every limit at most its parent's effective limit, every list
  a subset, no new asset. Otherwise `policy_exceeds_parent` (422) naming the field. Tightening a
  parent later is always allowed, because evaluation intersects anyway.
- Each save raises a policy's `version` by one. Numbers never repeat for a principal: after a deletion the
  next policy continues them. A change may name the `expected_version` it is based on, in the
  body of PUT or the query of DELETE; 0 means that no policy exists. If another one is in force, the change is
  refused with `version_conflict` (409) and `current_version`. Without it, the last save wins.
- `approval_ttl_seconds` defaults to 86400 and is capped at 30 days. The smallest on the path applies.

### Approvals

- Above the threshold, funds are reserved, the transfer is `awaiting_approval`, and a pending
  approval is created, all in one transaction.
- The decider needs `approvals:decide` and must be outside the requester's delegation tree
  (different `root_id`), else `policy_self_approval`. An operator token
  decides only with `Act-As`, so every decision names a person.
- Approving re-checks steps 1, 2, 3, 5, 6 and 7 against the policy in force now, without charging
  again. If it no longer passes, the decision fails with that policy code and stays pending.
- Repeating the same decision by the same actor returns the same result. A different decision
  after one was made gives `invalid_state` (409).
- Deadlines are enforced at decision time, not only by the worker.
- An agent's intent is its own claim. Interfaces must label it "stated by the agent, not verified".

### Freeze and halt

- Freezing a principal immediately blocks new transfers, captures and approvals for it and its
  descendants. **Open holds stay reserved** and may be released, but not captured, until it is
  unfrozen. Nobody can unfreeze themselves, or a freeze set by an ancestor or operator.
- Freezing needs `agents:manage`, or `agents:delegate` over one's own descendants. An agent may
  also freeze itself.
- The strongest freeze is kept. Freezing a principal that is already frozen takes the freeze over,
  and records an event, if the caller has authority over whoever set it: an operator over everyone,
  an ancestor over its descendants, `agents:manage` over a caller without it. Otherwise it fails with
  `invalid_state` (409) and `frozen_by`. Halts work the same way, with `halted_by`.
- `agents:manage` counts for lifting or taking over a stop only when no policy applies to the caller.
  A manager bound by a policy can lift only stops set by itself or its descendants, and any manager
  that is not bound can take over its stops.
- Halting stops the whole workspace in the same way, for every caller except releases and reads.
- LedgerForge cannot recall money already sent on an external payment rail.

## Audit

- Every change to a transfer, approval, account, ledger, asset, principal, key, policy, webhook endpoint
  or halt appends an event in the same transaction (`store.Append`), and so does every refusal by
  policy. Budget use, `last_used_at` and webhook deliveries change without an event of their own.
- Events are sealed in the order in which they were written (`pos`), which for changes to one row is the
  order of the changes, whatever the servers' clocks say. The sealer gives each the next `seq` in its
  workspace's chain. An event that commits late gets a later `seq`.
- Events reach webhooks, so they carry no secret: `key.created` has a digest of the stored key hash, and
  `webhook.created` one digest over the signing secret and the URL.
- **Event hash:** SHA-256 over, in order, each field as an 8-byte big-endian length then its bytes:
  `ledgerforge.event.v1`, workspace_id, seq (decimal), prev_hash (32 raw bytes, zero for seq 1),
  event id, type, subject_type, subject_id, actor_id, occurred_at (RFC 3339 UTC, exactly six
  fractional digits, `Z`), payload bytes exactly as stored.
- **Checkpoint:** one per sealed batch per workspace. Merkle leaf = SHA-256(0x00 || event hash);
  node = SHA-256(0x01 || left || right); an odd node moves up unchanged. If a signing key is
  configured, the checkpoint is signed with Ed25519 over the same length-prefixed encoding of
  `ledgerforge.checkpoint.v1`, workspace_id, from_seq, to_seq, merkle_root, head_hash, created_at.
- **Receipt:** an event, its Merkle path and its checkpoint. Whoever has the public key from a source
  they trust can verify it offline. It proves that the server signed this event, not that the event is true
  or that later ones do not change its meaning. Without a signature it proves nothing.
- **Verify** replays all entries against counters; checks that posted debits equal posted credits per
  asset, that each transfer's status, legs and entries agree, and that approvals and admissions match.
  It compares transfers, when each leg's entries took effect, captures, assets, ledgers, accounts,
  principals, keys, policies, approvals, refusals, webhook endpoints, and the workspace with its halt
  state with their events, and budgets with their charges and the transfers behind them. Then it
  recomputes every hash and root, and checks signatures if a key is known. An anchor file is a list of
  previously exported checkpoints; one that is missing or differs is a finding.
- One verification runs per workspace and two per server at a time; others get 429 with `Retry-After`.
- **What Verify does not check**, so a change there goes unnoticed:
  - a transfer, account or other record deleted or changed **together with its events** where they are not
    sealed yet, or where the chain was rewritten too; see the next points
  - forged events that are added with matching rows: the sealer seals and signs what it finds
  - the code, details and policy version of an admission that allowed a transfer, and the time of any
    admission that was not a refusal
  - charges deleted together with their budget use, the hour and day a charge is counted in, and whether
    the right principals were charged
  - request fingerprints of transfers and captures, which decide whether a repeated request is the same
  - `last_used_at` of keys, `updated_at` and `version` of accounts, `updated_at` of transfers, `created_at`
    of entries, and webhook deliveries
  - scheduling fields the workers keep for themselves, such as when to try again
- **Signing.** With a signing key or trusted key configured, an unsigned checkpoint after a signed one is a
  finding, and so is an unsigned newest checkpoint. A sealer that has a key and finds that a workspace's
  newest checkpoint is unsigned appends the event `audit.signing_started` with `unsigned_to_seq`, so the
  next checkpoint is signed. Signed checkpoints that follow unsigned ones without an announcement for
  exactly that point are a finding too. The report gives `signed_from_seq`. **This does not detect a
  rewrite of everything before that point**, nor of a whole chain whose signatures were all removed while
  no sealer was running: the next one would start signing the result. Only checkpoints kept elsewhere
  detect that.
- **Every server that seals needs the signing key**, that is, every `serve` with workers and every `worker`.
  A sealer without it seals nothing in a workspace whose newest checkpoint is signed, and logs an error.
  When events of such a workspace wait for long, `sealing_waits` in the audit status says so.
- **Stops.** A running sealer remembers every chain head, from its start on. If the database's chain goes
  back or changes, it logs an error and records a stop. Every sealer honours the stop, also one that starts
  later, `sealing_stopped` in the audit status shows it, and Verify reports it as a finding. A sealer looks
  when the workspace has a new event, so a quiet workspace stops at its next event.
- **Resuming.** Only an operator ends a stop, with `ledgerforge audit resume --workspace ID`. It prints the
  present chain head and, if there was a stop, the remembered one, and appends them as the event
  `audit.resumed`. **After restoring a backup on purpose, run it for each workspace**; it need not have
  stopped yet. Running sealers then compare the chain with the head in the newest such event (by `pos`)
  instead of the one they remember, so a later change still stops them, and so does an event they cannot
  read. Each logs the resume that it accepts.
- **Limits of stops.** Changes made while no sealer runs are not noticed this way. The stop is a row in the
  same database, so whoever can change the chain can also remove it, and can invent a well-formed
  `audit.resumed` event. That leaves a line in the log of every running sealer.
  A resume accepted while the workspace has no sealed event gives sealers nothing to compare with until
  they seal again.
- One response has at most 200 receipts and 4 MiB of payloads for a transfer, otherwise 413.
- Say **tamper-evident**, never tamper-proof. Without an external anchor, someone who can write to the
  database can also rewrite the chain, and a signing key does not prevent it. The docs must say so. An
  anchor vouches for the events up to its newest checkpoint (`anchored_seq`) and for nothing later.

## Webhooks

- An endpoint receives what `GET /v2/events` returns, so creating or enabling one needs
  `audit:read` besides `webhooks:manage`. Disabling one does not.
- Revoking a principal disables the endpoints that it or its descendants created, with a
  `webhook.updated` event, in the same transaction. Whoever has both scopes can enable them again.
- Deliveries are created by a database trigger with the event, so every enabled endpoint that wants the
  event gets one. A delivery that keeps failing is given up after the last attempt.
- Body: `{"id","type","subject_id","actor_id","occurred_at","data"}`. Header
  `LedgerForge-Signature: t=<unix>,v1=<hex HMAC-SHA256 of "<t>.<body>">`. Secrets start `whsec_`.
- Retry with exponential backoff and jitter, 12 attempts over about 24 hours, then `failed`.
  One workspace uses at most a quarter of the delivery slots and has at most 20 enabled endpoints.
  A crash mid-delivery may deliver twice; receivers deduplicate on `id`.
- Private, loopback, link-local and metadata addresses are refused at dial time, and redirects
  are not followed, unless `LF_WEBHOOK_ALLOW_PRIVATE=true`.

## HTTP API

Base path `/v2`. `Authorization: Bearer <key>`. Request bodies are at most 1 MiB, and unknown
fields are rejected. Lists take `limit` and `cursor` and return `{"data":[],"next_cursor":""}`.

Errors are `{"error":{"code","message","details","request_id"}}`. Status: 400 malformed, 401, 403
scopes and policy, 404, 405 with `Allow`, 409 conflicts and wrong state, 413 too much data, 422 funds and
limits on holds, 429 and 503 with `Retry-After`, 500.

Every request has a deadline: 15 seconds, or 30 for a batch, 60 for receipts and 270 for verification;
`/readyz` answers within 2. If the database cannot be reached, has no free connection, or does not answer
or grant a lock in time, the answer is 503 `unavailable`. Its message says whether nothing was changed or
the outcome is not known. A request with a `reference` can be repeated with the same one in either case.

| Method and path | Scope | Service call |
| --- | --- | --- |
| GET /healthz, GET /readyz | none | readyz checks the database |
| GET /metrics | operator | Prometheus text, see Metrics |
| GET /v2/me | any | the principal, its effective policy and budgets |
| GET /v2/workspace; POST /v2/workspace/halt, /resume | any; agents:manage | halt body `{"reason"}` |
| GET /v2/assets; PUT /v2/assets/{code} | ledger:read; ledger:write | body `{"scale"}` |
| POST, GET /v2/ledgers; GET /v2/ledgers/{id} | ledger:write / ledger:read | |
| POST, GET /v2/accounts; GET, PATCH /v2/accounts/{id} | ledger:write / ledger:read | `{id}` may be `@code` |
| GET /v2/accounts/{id}/balances?at= ; GET /v2/accounts/{id}/entries | ledger:read | |
| POST, GET /v2/transfers; GET /v2/transfers/{id} | transfers:write / transfers:read | 201 new, 200 replayed with `Idempotent-Replayed: true`, 202 awaiting approval |
| POST /v2/transfers/preview; POST /v2/transfers/batch | transfers:write | batch body `{"transfers":[]}` |
| POST /v2/transfers/{id}/capture, /release, /reverse, /reverse/preview | transfers:write | |
| GET /v2/transfers/{id}/receipts | audit:read | 409 `invalid_state` with `pending` until every event is sealed, normally a second or two |
| POST, GET /v2/agents; GET /v2/agents/{id} | agents:delegate or agents:manage / agents:read | all principal kinds |
| POST /v2/agents/{id}/freeze, /unfreeze, /revoke | see Freeze | |
| POST, GET /v2/agents/{id}/keys; DELETE /v2/keys/{id} | agents:manage, or own descendants | |
| GET, PUT, DELETE /v2/agents/{id}/policy; GET /v2/agents/{id}/effective-policy | agents:manage, or own descendants to write | |
| GET /v2/admissions | agents:read | includes refusals |
| GET /v2/approvals; GET /v2/approvals/{id} | approvals:read | includes the transfer |
| POST /v2/approvals/{id}/approve, /reject | approvals:decide | body `{"reason"}` |
| GET /v2/events; GET /v2/audit/status; GET /v2/audit/checkpoints | audit:read | |
| POST /v2/audit/verify | audit:read | body `{"anchor":[]}` optional |
| POST, GET /v2/webhooks; PATCH /v2/webhooks/{id}; GET /v2/webhooks/{id}/deliveries; POST /v2/webhook-deliveries/{id}/redeliver | webhooks:manage | |
| POST, GET /v2/operator/workspaces; GET /v2/operator/workspaces/{id}/usage?from=&to= | operator | |
| POST /mcp | per tool | Streamable HTTP MCP |

**Operator access.** The token from `LF_OPERATOR_TOKEN` (at least 32 characters) authenticates as
an operator. It chooses a workspace with `LedgerForge-Workspace: <id>`, and acts for a person with
`LedgerForge-Act-As: <base64url JSON {"id","name","scopes"}>`, which becomes `ActAsHuman`. Both
headers are rejected with 403 for any other credential. This is how Cloud records which human
approved a payment.

An operator without `Act-As` can administer a workspace, freeze and halt, but cannot create or capture
transfers or decide approvals: each belongs to a principal, so the audit trail always names one.

### Metrics

`GET /metrics` has request counts by method, route pattern and status, a latency histogram per route, use of
the connection pool, `ledgerforge_database_up`, and the work that is waiting: unsealed events and the age of
the oldest, workspaces where sealing stopped, overdue transfers by kind (`scheduled`, `held`, `approval`), and
deliveries pending for enabled webhook endpoints and the age of the oldest. Request and pool values are of
the server that answers; the others are of the whole deployment and the same on every server. Counts of
waiting work stop at 10,000, so that a scrape stays cheap. No label names a workspace, principal or account.

## MCP

Same credential, scopes and policy as HTTP, by calling the same services. Read tools: whoami with
remaining budget, find accounts, get account, list and get transfers, explain a transfer (its legs,
policy decision, approval and events), list approvals, audit status. Write tools appear only with
`transfers:write`: preview, create, capture, release, reverse. Creating **requires** a rationale,
and capturing always requires a reference. Every refusal returns the code, message and details, plus a
sentence on what the agent can do next.
There is no approve tool: an agent must not be able to approve.

## Configuration

Environment only: `LF_DATABASE_URL` (required), `LF_LISTEN` (`:8420`), `LF_OPERATOR_TOKEN`,
`LF_OPERATOR_LISTEN` (a second, private address: when set, the operator token works only there, and `LF_LISTEN`
refuses it like an unknown key), `LF_CLIENT_IP_HEADER` (a header in which the host itself puts the caller's address,
for the limit on failed authentication; only where callers can't reach the server directly),
`LF_SIGNING_KEY` (base64 Ed25519 seed), `LF_TRUSTED_KEYS` (comma-separated base64 Ed25519 public keys
that `verify` and `receipt verify` also accept, such as keys retired by rotation), `LF_MAX_CONNS` (at least 2),
`LF_LOG_LEVEL`, `LF_MCP_ENABLED` (`true`), `LF_WEBHOOK_ALLOW_PRIVATE`, `LF_RATE_LIMIT_RPS` (per API key,
and per client address for failed authentication; unset or 0 disables both).
`ledgerforge serve` migrates, serves HTTP and runs the workers. `--no-workers` and `ledgerforge worker` split them.

An environment variable that starts with `LF_` and is not known is named in a warning at startup.

**Clocks.** All servers must have synchronised clocks (NTP). Budget windows, schedules, and the expiry of
holds, approvals and keys use the clock of the server that handles the request, not the database's, so a
server whose clock is wrong charges the wrong hour or day and expires things too early or too late.

### Database access

The login needs to own the database and to have CREATEROLE; it need not be a superuser. Requests run as
a role that row-level security applies to. Every database has its own, named in `public.lf_tenant_role`,
so deployments that share a server cannot read each other's data if they use different logins. `migrate`
creates the role, creates it again after a restore, gives a copied database a new one, and repairs its
grants. It also revokes CONNECT on the database from PUBLIC: grant it by name to any other login that
needs it, such as one for backups. Dropping a database leaves its role behind.

## CLI

`serve`, `worker`, `migrate`, `workspace create`, `agent create` (prints a key), `verify`
(exit 0 clean, 1 findings, 2 could not run, 3 pending only), `audit export`, `audit resume`, `receipt verify <file>`
(offline), `import-v1`, `demo` (seeds a realistic workspace), `version`.
