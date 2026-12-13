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

# Changelog

All notable changes to LedgerForge are documented here. This file follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and release tags use
semantic versions.

## [Unreleased]

## [1.1.0] - 2026-12-13

AI-native money movement release: remote Streamable HTTP MCP with per-request
scoped identity, policy-aware dry-run simulation, canonical `POL_*` error codes,
directional allowlists, multi-window and velocity limits, a subtree freeze kill
switch, event-driven policy webhooks with agent intent and approval hold TTLs,
and cryptographic Know-Your-Agent (KYA) provenance sealed into canonical v4 hash
chains. Upgrades from `1.0.0` apply two additive zero-heap-rewrite migrations
(`1791504200.sql` and `1791504201.sql`).

### Added

- **Remote Streamable HTTP MCP (`/mcp`):** opt-in stateless Streamable HTTP MCP
  transport mounted directly on the LedgerForge HTTP server (`mcp.enabled`,
  `mcp.path`, `mcp.allow_writes`), authenticated per request via
  `X-LedgerForge-Key` or `Authorization: Bearer <key>` with fail-closed
  `RequireAuth` across tools, resources and prompts.
- **Policy-aware dry-run simulation:** read-only `SimulatePolicy` wired into
  `PreviewTransaction` (single and split), `PreviewRefund`,
  `PreviewBulkTransactions` (aggregate), and `PreviewInflightAction` before
  balance projection so agents see `allowed`, `approval_required` (with exact
  `INFLIGHT` balance deltas), or `denied` (`POL_*` code and unchanged balances)
  before submitting.
- **Canonical `POL_*` error catalog:** 14 structured `POL_*` error codes
  (`POL_DENIED`, `POL_MAX_TXN_EXCEEDED`, `POL_DAILY_LIMIT_EXCEEDED`,
  `POL_HOURLY_LIMIT_EXCEEDED`, `POL_LIFETIME_LIMIT_EXCEEDED`,
  `POL_VELOCITY_EXCEEDED`, `POL_CURRENCY_NOT_ALLOWED`,
  `POL_BALANCE_NOT_ALLOWED`, `POL_APPROVAL_REQUIRED`,
  `POL_SELF_APPROVAL_DENIED`, `POL_IDENTITY_CONFLICT`, `POL_FROZEN`,
  `POL_VALIDATION_ERROR`, `POL_NOT_FOUND`) with exact minor-unit `details` on
  HTTP `error_detail` and spec-compliant MCP tool error payloads.
- **Six new read-only MCP tools:** `ledgerforge_preview_transfer`,
  `ledgerforge_preview_refund`, `ledgerforge_preview_bulk_transfers`,
  `ledgerforge_filter_transactions`, `ledgerforge_filter_balances`, and
  `ledgerforge_get_audit_status` (`verify: true` bounded by timeout,
  single-flight concurrency limit and administrator authority over HTTP).
- **Directional allowlists, multi-window budgets and velocity caps:**
  `source_balance_ids`, `destination_balance_ids`, `source_ledger_ids`,
  `destination_ledger_ids`, `hourly_limit`, `lifetime_limit`,
  `max_txns_per_hour`, and `max_txns_per_day` intersected across delegation
  ancestry and enforced atomically per leg in PostgreSQL, with automatic
  capacity release across daily, hourly and lifetime windows on void/failure.
- **Subtree kill switch:** `POST /policies/:id/freeze` and
  `POST /policies/:id/unfreeze` halt an API key and all of its delegated
  descendants immediately without revoking credentials, blocking new transfers,
  bulk batches, refunds, `@indicator` auto-creation and inflight commits
  (`POL_FROZEN`), with strict freezer-authority hierarchy enforcement.
- **Event-driven human-in-the-loop approvals:** signed policy webhooks
  (`policy.approval_required`, `policy.approved`, `policy.rejected`,
  `policy.denied`, `policy.frozen`, `policy.unfrozen`), UTF-8-safe agent intent
  headers/fields (`rationale`, `task_id`, `trace_id`) with server-computed
  SHA-256 `intent_hash`, approver `decision_reason`, and `approval_ttl_seconds`
  enforced both server-side in `DecidePolicyApproval` and via per-leg inflight
  expiry scheduling.
- **Canonical Chain v4 KYA provenance:** immutable `TransactionProvenance`
  (`initiator_key_id`, `delegation_root_id`, `policy_admission_id`,
  `policy_version`, `approver_key_id`, `intent_hash`, `task_id`) sealed into
  `execution_controls` and canonical Chain v4 (`chain_version = 4`), while
  keeping v1/v2/v3 verification byte-for-byte compatible and cross-checking
  sealed v4 provenance against `policy_admissions` during
  `VerifyChainSnapshotWithAnchors`.

### Changed

- Upgraded Go toolchain to **1.26.12**, `golang.org/x/net` to `0.64.0`,
  `golang.org/x/sync` to `0.25.0`, `golang.org/x/crypto` to `0.60.0`,
  `github.com/prometheus/client_golang` to `1.25.0`,
  `github.com/alicebob/miniredis/v2` to `2.40.0`, and
  `github.com/jarcoal/httpmock` to `1.4.2`, resolving all 7 `govulncheck`
  standard library and `x/net` CVEs.
- Optimized GitHub Actions workflows to eliminate duplicate workflow executions,
  add PR concurrency cancellation, enable Go build/module caching across jobs,
  combine full integration and race testing into a single atomic coverage pass,
  and pre-filter fuzz discovery.

### Documentation

- Reworked the README with use cases, an open-source and LedgerForge Cloud
  comparison and links to the website, documentation, changelog and roadmap.
- Added `ROADMAP.md`, `SUPPORT.md`, `GOVERNANCE.md` and a documentation index
  at `docs/README.md`.
- Updated `docs/mcp.md`, `docs/agent-safety.md` and `docs/verification.md` for
  remote Streamable HTTP MCP, directional/velocity policies, subtree freeze,
  policy webhooks, agent intent and Chain v4 KYA verification.
- Replaced the Markdown issue templates with bug report, feature request and
  question forms, added contact links for security reports, documentation and support,
  and added `CODEOWNERS`.
- `SECURITY.md` now lists `1.1.x` as the active release line alongside `1.0.x`.
- Added a pull request checklist, a README wordmark and a repository social
  preview image under `docs/assets/`.

## [1.0.0] - 2026-10-10

The first LedgerForge release: a double-entry ledger with exact integer money
handling, durable transaction lifecycles, read-only replay verification and a
versioned audit chain, server-enforced spending policies and approval holds for
API keys and AI agents, and a hardened HTTP API. Upgrades are supported from
fresh installs and from the previous `main` schema; see the upgrade notes.

### Added

- `ledgerforge version` and `--version` report the release version, commit and
  build date stamped into release binaries and container images.

- `model.ParseAmount` and checked exact amount conversion, raw decimal-token
  preservation for HTTP transaction/inflight requests, and amount/distribution
  fuzz tests with independent arithmetic oracles.
- Read-only `ledgerforge verify` accounting replay with JSON issue reports and
  repeatable-read PostgreSQL snapshots of balances and lifecycle evidence.
- Canonical v3 hash chains, persistent checkpoint roots, `ledgerforge audit verify`,
  `audit export`, external
  `--anchor` comparison, and separate pending-coverage/tampering reports.
- Generated PostgreSQL operation-sequence tests, concurrent snapshot/chainer
  tests, and property tests for mutation, deletion, truncation and retained roots.
- Seeded historical-main migration fixtures and no-op rerun checks, with lifecycle
  rollback tests targeting the intended migration by ID.
- Per-key currency/precision spending rules, aggregate transaction caps, ledger
  and balance allowlists, UTC daily capacity, durable admissions and reservations.
- Policy approval holds, independent approval/rejection endpoints, effective
  policy/capacity inspection and persistence checks for queued execution.
- Immutable API-key delegation ancestry, intersected inherited policies, shared
  ancestor budgets, per-budget capacity reports and approval-family checks.
- Immutable transaction execution controls, economic schema and grouping evidence;
  v3 audit commitments include those controls, overdraft caps, queue actions,
  scheduling and original historical rate evidence.
- MCP API-key identity binding through `--api-key` / `LEDGERFORGE_MCP_API_KEY`,
  policy/capacity/approval tools and resources, and identity-bound submission.
- Import-graph architecture tests; private reconciliation and search services
  with consumer-defined dependencies and instance-owned background jobs.
- CI vulnerability scanning, full-suite coverage artifacts, short fuzz smoke,
  Dependabot updates, and test-gated main/release image publication.
- Tag releases with both CLIs for Linux/macOS/Windows on amd64/arm64, checksums,
  multi-platform images, SPDX source/container SBOMs and image attestations.
- Isolated `make test-integration`, `make vuln` and `make cover`; authenticated
  local transfer and agent-policy examples; accounting, verification, security,
  deployment and contribution guides.

### Changed

- Monetary posting arithmetic uses the same exact integer amount for source and
  destination; retained `rate` and `currency_multiplier` do not apply FX conversion.
- Inflight decimal conversion resolves stored precision through the injected
  datasource instead of global configuration/cache state, including bulk paths.
- Reconciliation orchestration moved into `internal/reconciliation`; reindex
  admission, progress and cancellation moved into an instance-owned search service.
- `LedgerForge.Close` cancels/waits for owned jobs and closes owned resources;
  callers retain ownership of injected datasource connections.
- Audit migrations and lifecycle immutability protection share a compatible
  transaction-update policy; sealed commitments and deletes remain protected.
- Audit/control migrations avoid transaction-table backfills, use a concurrent
  journal index and validate constraints separately; upgrade maintenance is
  documented for fresh installs and upgrades from main (`feda9b1`) or earlier
  published releases. This release introduces v3 directly; intermediate v1/v2
  migration sets were unreleased and are outside the supported upgrade paths.
  Retained v1/v2 decoders verify explicitly supplied older-format records only.
- Example configuration explicitly enables authentication. Compose requires a
  config file, binds published ports to loopback and starts workers after readiness.
- Go minimum is 1.26 with toolchain 1.26.9 selected. CI, Docker/release builds and
  the local compose test runner use Go 1.26.9.

### Fixed

- Rejected nonfinite/negative monetary controls, invalid integral precision,
  nonpositive precise amounts and positive amounts that round to zero units
  before execution; removed signed-int64 narrowing from large integer conversion.
- Deterministic decimal split allocation conserves units and rejects mixed or
  malformed distributions; leftover attribution no longer depends on float sums.
- Durable refund claims prevent concurrent duplicate reversals. Refunds preserve
  exact original units and apply only to `APPLIED` originals.
- Durable inflight remaining-capacity claims serialize partial commits, voids
  and accepted queued settlements; database updates fail atomically when invalid.
- Queue acceptance persists intent and action before dispatch, recovery preserves
  lifecycle meaning, and enqueue/settlement failure releases claims safely.
- Bulk saturation returns a controlled error without dereferencing a nil result.
- Bulk partial inflight commit reports missing/invalid items independently while
  valid items proceed in synchronous, queued and dry-run modes.
- Monetary JSON decoding preserves exact tokens across later `null` fields and
  rejects underflowing positive requests and lossy precision/overdraft controls.
- Replay compares intent and completion amounts and terminal cardinality,
  distinguishes grouping parents, and includes accepted pending commitments when
  validating remainder voids. New schema-marked ignored rates no longer cause
  false legacy failures.
- Audit upgrades retain historical rates and account for a recorded legacy
  column transition without rewriting INSERT-journal evidence or permitting
  later mutations.
- Legacy customer metadata with nonboolean flags or nonstring execution keys
  retains historical defaults during transaction reads and recovery. Raw INSERT
  evidence and canonical bytes remain unchanged; current controls stay strict.
- Notification/notifier setup and delivery use the originating instance's
  configuration, receiver and signing secret; borrowed datasource resources
  remain caller-owned.
- Outbox tests use isolated databases and verify cleanup, avoiding changes to
  pending lineage rows belonging to parallel package tests.
- Published main-branch tags include `:main`, matching compose and Makefile.

### Security

- Authentication preserves monetary JSON tokens while adding trusted metadata.
  Non-master key creation is owner-bound and cannot broaden scopes or expiry;
  listing/revocation derive ownership from the authenticated principal.
- Authentication checks authoritative PostgreSQL state rather than cached key
  validity; list responses hide stored hashes and successful legacy-key use can
  backfill its lookup prefix. Active-only legacy fallback is capped at two
  concurrent scans per process, returns 429 under saturation and can be disabled
  after rotation with `server.allow_legacy_api_keys`.
- API errors sanitize backend details across compatible response shapes; explicit
  body/upload bounds and route-resource mappings cover operational endpoints.
- Inflight commit/void preserves the exact safe `precise_amount must be positive`
  validation message; unstructured backend prefixes/suffixes remain sanitized.
- Delegation cannot remove inherited spending restrictions or multiply ancestor
  allowances. Descendants, siblings and intermediate delegated ancestors cannot
  manufacture approval authority within the initiator's family; explicit root
  or independent-family reviewers and master authority retain their defined roles.
- Public metadata updates reject reserved execution, lineage, policy and recovery
  keys; worker/recovery execution reads immutable controls instead of customer
  metadata.
- Dedicated webhook signing secrets with legacy fallback, protected HMAC headers,
  validated URLs, configurable private-destination controls, redirect rejection,
  delivery timeouts and bounded hook response bodies. Public-only mode rejects
  shared/internal special-purpose ranges at registration and connection time.
- Non-2xx notification/hook responses remain retryable instead of being acknowledged
  as successful delivery; signing uses the timestamp and exact raw JSON bytes.
- Built with Go 1.26.9 and `golang.org/x/net` 0.60.0. OpenTelemetry modules are
  aligned on 1.47, including the now-stable log API and SDK, with the Prometheus
  exporter at 0.69.0. Also updated: gin 1.12 (via otelgin 0.72), lib/pq 1.12.3,
  go-sqlite3 1.14.52 and ozzo-validation 4.4.1. `make vuln` reports no known
  vulnerabilities and remains a publication gate.

[Unreleased]: https://github.com/devaccuracy/ledgerforge/compare/v1.1.0...HEAD
[1.1.0]: https://github.com/devaccuracy/ledgerforge/releases/tag/v1.1.0
[1.0.0]: https://github.com/devaccuracy/ledgerforge/releases/tag/v1.0.0
