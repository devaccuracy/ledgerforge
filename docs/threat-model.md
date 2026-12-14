<!--
Copyright 2026 LedgerForge Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->

# Threat model

This document defines LedgerForge's security assets, trust boundaries, threat
scenarios, enforced controls, and explicit residual assumptions. It complements
[`ARCHITECTURE.md`](../ARCHITECTURE.md), [`docs/security.md`](security.md),
[`docs/agent-safety.md`](agent-safety.md), and
[`docs/verification.md`](verification.md).

## 1. Protected assets

1. **Monetary conservation and balance integrity** — double-entry postings,
   integer minor-unit balances, inflight reservations, and refund ceilings.
2. **Spending-policy enforcement** — per-key currency/precision allowlists,
   directional source/destination allowlists, per-transaction caps, hourly /
   daily / lifetime budgets, velocity limits, subtree freeze state, and
   independent approval holds.
3. **API-key authority and delegation hierarchy** — master secret, scoped API
   keys, immutable parent-child ancestry, and revocation state.
4. **Historical audit evidence** — immutable `execution_controls`, Know-Your-Agent
   (KYA) provenance, canonical v4 hash-chain commitments, and external
   checkpoint anchors.
5. **Outbound delivery integrity** — signed webhook payloads and egress
   destination controls.

## 2. Trust boundaries

| Boundary | Untrusted side | Trusted enforcement point |
| --- | --- | --- |
| **HTTP API & remote `/mcp`** | External apps, cloud AI agents, prompt-injected tool callers | `api/middleware/auth.go`, `api/mcp.go`, `internal/mcpserver/http.go`, `internal/policy`, PostgreSQL |
| **Local stdio MCP (`ledgerforge-mcp`)** | Local agent host / MCP client | Process operator boundary; must bind `--api-key` or `LEDGERFORGE_MCP_API_KEY` for scoped enforcement |
| **Key delegation** | Non-master API key creating child keys | `api/api_keys.go`, `database/api_keys.go`, `internal/policy/inheritance.go` |
| **Approval decision** | Initiating agent key or any key in its delegation family | `database/policy.go` (`DecidePolicyApproval`, family isolation checks) |
| **Audit verification** | Potentially compromised operator or database snapshot | Read-only `ledgerforge verify`, `ledgerforge audit verify --anchor` against externally stored/signed roots |
| **Outbound webhooks / hooks** | Untrusted destination URLs or external receivers | Dedicated `notification.webhook.signing_secret`, SSRF destination blocking, redirect rejection |

## 3. Threats and mitigations

### T1 — Prompt-injected or runaway AI agent attempts to drain funds
- **Attack:** An agent controlled via untrusted tool output attempts large
  transfers, rapid micro-transfers, unauthorized destination accounts, wrong
  currency/precision, or bypassing client-side checks.
- **Mitigations:**
  - Server-side admission on the shared HTTP and `/mcp` path (`internal/policy`,
    `database/policy.go`). Prompts and client code have zero authority.
  - Multi-window limits (`hourly_limit`, `daily_limit`, `lifetime_limit`),
    per-transaction caps (`max_transaction`), and velocity caps
    (`max_txns_per_hour`, `max_txns_per_day`) reserved atomically in PostgreSQL
    before posting or queuing.
  - Directional allowlists (`source_balance_ids`, `destination_balance_ids`,
    `source_ledger_ids`, `destination_ledger_ids`) block fund exfiltration even
    when a balance is readable.
  - Instant reversible subtree kill switch (`POST /policies/:id/freeze`) halts
    the key and all descendants across new transfers, refunds, and inflight
    commits without losing key history.

### T2 — Privilege escalation via API-key delegation
- **Attack:** A compromised scoped key delegates a child key with broader
  scopes, longer expiry, wider balance allowlists, higher budgets, or separate
  spending quotas.
- **Mitigations:**
  - Non-master keys can create keys only for their own owner, with concrete
    scopes they already possess, and expiry no later than their own.
  - Delegation ancestry is immutable in PostgreSQL.
  - `policy.Intersect` and `policy.ValidateNarrowing` enforce monotonic
    narrowing: child policies can only restrict ancestor rules, never widen
    them. Empty intersections collapse to `deny_all: true`.
  - Delegated keys charge every ancestor's budget window simultaneously;
    splitting spend across 100 child keys cannot multiply an ancestor's budget.

### T3 — Self-approval or collusion within a delegation family
- **Attack:** An agent triggers an `approval_above` hold and approves its own
  transaction, uses a child/parent key to approve it, or schedules
  `inflight_commit_date` to auto-settle the hold.
- **Mitigations:**
  - Wildcard scopes do not grant approval or policy-management authority.
  - `DecidePolicyApproval` rejects any approver key that is the initiator or
    shares the initiator's delegation family.
  - `policy.Apply` explicitly clears `InflightCommitDate` on policy-held
    transactions so scheduled auto-commit cannot bypass human review.
  - `approval_ttl_seconds` caps hold lifetime and expires unreviewed holds.

### T4 — Concurrent race conditions on budgets, inflight commits, or refunds
- **Attack:** Parallel requests race to double-spend a daily budget, over-commit
  an inflight reservation, or double-refund an applied transaction.
- **Mitigations:**
  - Budget reservations, durable inflight claims, and durable refund claims
    execute inside PostgreSQL transactions with row-level serialization, not
    in-memory counters or Redis locks alone.
  - Idempotency references reject conflicting payloads (`POL_IDENTITY_CONFLICT`,
    `TXN_DUPLICATE_REFERENCE`).
  - Covered by concurrent PostgreSQL integration tests and `go test -race`.

### T5 — Tampering with transaction history or agent provenance
- **Attack:** A party alters historical amounts, status, execution controls,
  metadata, or who/why an agent authorized a posting.
- **Mitigations:**
  - Financial postings and `execution_controls` are separated from mutable
    customer metadata; metadata endpoints cannot overwrite reserved execution,
    lineage, policy, or recovery fields.
  - Canonical Chain v4 seals financial postings, execution controls, and KYA
    provenance (`initiator_key_id`, `delegation_root_id`, `policy_admission_id`,
    `policy_version`, `approver_key_id`, `intent_hash`, `task_id`) using
    domain-separated, length-delimited SHA-256 commitments.
  - `ledgerforge verify` replays balances in a single `REPEATABLE READ`
    snapshot; `ledgerforge audit verify --anchor` validates the database chain
    against checkpoint roots stored outside PostgreSQL.

### T6 — Stale revocation, malformed monetary inputs, and SSRF via webhooks
- **Attack:** Reusing a revoked API key from cache, submitting floating-point
  rounding traps (`0.001` at precision `100`, `NaN`, overflow), or pointing
  webhooks at cloud metadata endpoints (`169.254.169.254`).
- **Mitigations:**
  - API-key hash, scope, expiry, and revocation are checked authoritatively
    against PostgreSQL on every request.
  - `model.ParseAmount` and exact JSON decimal-token preservation reject
    nonfinite, negative, lossy, and round-to-zero inputs before execution.
  - Webhook delivery validates URLs, supports blocking private/special-purpose
    IP ranges, disables HTTP redirects, enforces timeouts and response size
    bounds, and signs raw bodies with HMAC-SHA256 using a dedicated signing
    secret.

## 4. Explicit out-of-scope threats & residual assumptions

LedgerForge states these limits plainly so operators design defense in depth:

1. **Compromised master key or PostgreSQL superuser:** A master key bypasses
   scoped spending policies; a PostgreSQL superuser can rewrite both data and
   unanchored chain tables. **Control:** restrict master-key use to bootstrap
   and break-glass operations, and export/sign audit checkpoints to an external
   immutable store (`audit export` / `audit verify --anchor`).
2. **Unbound local stdio MCP:** Running `ledgerforge-mcp` without `--api-key`
   or `LEDGERFORGE_MCP_API_KEY` grants direct datasource authority with no
   policy principal. **Control:** always bind a scoped API key or connect over
   authenticated remote `/mcp`.
3. **Compromised approver credentials or bad business decisions:** An
   independent API key proves separation of principals, not that a human
   verified off-ledger business facts.
4. **Real-world payment rail settlement:** LedgerForge is a system of record,
   not a bank or payment rail. Hash chains and replay prove internal ledger
   integrity; external reconciliation proves agreement with payment providers.
5. **External security audit status:** LedgerForge has not yet completed a
   third-party cryptographic or penetration audit. See
   [`docs/audit-scope.md`](audit-scope.md) for the prepared external audit
   package.
