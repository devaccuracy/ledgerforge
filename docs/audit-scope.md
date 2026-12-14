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

# External security audit scope

This document defines the code boundaries, invariants, and verification harness
for an independent third-party security review of LedgerForge's differentiating
security and integrity subsystems.

## 1. Priority audit surfaces (in scope)

| Area | Primary files | Key invariants to test |
| --- | --- | --- |
| **Policy engine & delegation inheritance** | `internal/policy/engine.go`, `internal/policy/inheritance.go`, `internal/policy/validation.go`, `internal/policy/errors.go`, `internal/policy/principal.go`, `model/policy.go` | Monotonic narrowing (`ValidateNarrowing`), intersection fail-closed (`DenyAll` on empty intersection), canonical nonnegative integer parsing, UTF-8 sanitization and deterministic `intent_hash`, clearing `InflightCommitDate` on policy holds. |
| **PostgreSQL policy persistence & concurrency** | `database/policy.go`, `database/policy_delegation.go`, `internal/core/policy.go`, `internal/core/sql/1791504200.sql`, `internal/core/sql/1791504201.sql` | Atomic multi-window budget reservation (`hourly`, `daily`, `lifetime`) and velocity caps under concurrent load; ancestor budget charging across delegation trees; subtree freeze propagation; approval-family isolation (`POL_SELF_APPROVAL_DENIED`); idempotent conflict detection (`POL_IDENTITY_CONFLICT`). |
| **Authentication, API keys & `/mcp` boundary** | `api/middleware/auth.go`, `api/api_keys.go`, `api/policy.go`, `api/mcp.go`, `internal/mcpserver/http.go`, `internal/mcpserver/server.go`, `internal/mcpserver/policy.go`, `internal/mcpserver/tools_extra.go` | Authoritative PostgreSQL revocation checks; owner-bound delegation without scope or expiry escalation; fail-closed `/mcp` per-request auth (`X-LedgerForge-Key` and `Authorization: Bearer`); read-only vs. opt-in write tool registration; no database credential exposure to MCP clients. |
| **Monetary exactness & lifecycle durability** | `model/amount.go`, `model/transaction.go`, `model/execution_controls.go`, `internal/core/transaction_execution.go`, `internal/core/transaction_inflight.go`, `internal/core/transaction_refunds.go`, `internal/core/transaction_dryrun*.go` | Rejection of lossy/negative/NaN/round-to-zero amounts; conservation of minor units across split distributions; durable inflight partial commit/void serialization; durable refund ceilings; immutability of `execution_controls` against metadata updates. |
| **Cryptographic audit chain (v4 KYA) & replay** | `model/chain.go`, `database/chain.go`, `internal/core/chain_worker.go`, `internal/integrity/integrity.go`, `cmd/ledgerforge/verify_chain.go` | Domain separation and length-delimited canonicalization in `CanonicalChainV2/V3/V4`; byte-for-byte v1–v3 backward verification; `REPEATABLE READ` snapshot consistency in `ledgerforge verify`; external anchor verification (`audit verify --anchor`). |
| **Outbound webhooks & input sanitization** | `internal/notification/`, `internal/core/webhooks.go`, `internal/apierror/codes.go`, `api/errors.go` | Dedicated HMAC-SHA256 signing secret, private-IP egress blocking, redirect rejection, request body limits, and non-leakage of SQL/driver errors. |

## 2. Existing automated verification suite

Auditors can run every gate locally before manual code review and adversarial
testing:

```sh
# 1. Module hygiene, formatting, static analysis, readiness checks, unit tests, builds
make verify

# 2. Race detector across security, policy, integrity, MCP, API, and DB packages
go test -race -short ./model/... ./internal/policy/... ./internal/integrity/... ./internal/mcpserver/... ./api/... ./database/... ./internal/apierror/...

# 3. Full isolated PostgreSQL + Redis + Typesense integration tests (with race detector)
make test-integration TEST_ARGS="-race -count=1 ./..."

# 4. Vulnerability scan (reachable CVEs)
make vuln

# 5. Fuzz smoke tests (monetary parsing & deterministic split allocation)
.github/scripts/fuzz-smoke.sh

# 6. Mutation testing on money, filter, and policy packages (80% kill threshold)
make mutate

# 7. Core microbenchmarks
make bench
```

## 3. Specific adversarial scenarios requested for audit

1. **Multi-key budget amplification:** Attempt to exceed an ancestor's hourly,
   daily, lifetime, or velocity cap by spawning concurrent requests across
   sibling and grandchild delegated keys.
2. **Freeze bypass attempts:** Trigger `POST /policies/:id/freeze` on a parent
   key while concurrent transfers, bulk batches, refunds, queued transactions,
   and inflight commits from descendant keys are in flight.
3. **Approval bypass attempts:** Attempt self-approval, parent/child approval,
   `inflight_commit_date` auto-settlement, or approving an expired TTL hold.
4. **Dry-run side-effect isolation:** Confirm `dry_run: true` and MCP preview
   tools never mutate balances, budget usage counters, velocity counters, or
   audit records even under malformed or concurrent requests.
5. **Chain v4 canonicalization collisions:** Test `CanonicalChainV4` and
   `ComputeIntentHash` for delimiter ambiguity, empty-field collisions, and
   UTF-8 / NUL-byte smuggling in agent rationale/task/trace fields.
6. **MCP authentication & tool isolation:** Test `/mcp` with missing, revoked,
   expired, under-scoped, and frozen keys across tools, resources, and prompts.

## 4. Disclosure & contact

Security findings and audit coordination inquiries can be sent to
[security@ledgerforge.io](mailto:security@ledgerforge.io). See
[`SECURITY.md`](../SECURITY.md) for response timelines.
