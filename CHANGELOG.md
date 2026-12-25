# Changelog

Versions follow [Semantic Versioning](https://semver.org).

## 2.0.0 (2026-12-25)

A new engine with a new API and database schema. Version 1 databases are imported, not upgraded: see
[Moving from v1](docs/migrating-from-v1.md). Version 1 is no longer developed and gets no more fixes.

### Added

- Agents, services and people as principals, with keys, scopes and delegation. Children can only have less authority
  than their parents.
- Spending policies checked and charged in the transfer's own transaction: limits per transfer, hour, day and lifetime,
  transfer counts, allowed accounts and ledgers, required reasons, and approval thresholds.
- Approvals that reserve funds until someone outside the requester's delegation tree decides.
- Freezing an agent with everything it delegated to, and halting a workspace.
- Atomic transfers with several legs and assets, batches, holds with repeated partial captures, reversals, scheduled
  transfers, and previews that change nothing.
- Balances and entries as of any date.
- A sealed event chain with signed checkpoints, receipts that can be checked offline, and `ledgerforge verify` with
  comparison against checkpoints kept elsewhere.
- `audit resume`, the only way to continue sealing after a chain went back or changed.
- Workspaces isolated by PostgreSQL row-level security, with a database role of their own per deployment.
- An MCP server with 13 tools at `/mcp`, under the same keys and limits as the HTTP API.
- Signed webhooks with retries, refused for private network addresses.
- `expected_version` when saving a policy, so that nobody overwrites a change they have not seen.
- `LF_OPERATOR_LISTEN`, a separate private address for the operator, and `LF_CLIENT_IP_HEADER` for hosts with a proxy.
- `/metrics` in Prometheus format, limits on every lock wait and request, and clear answers when the database is away.
- An OpenAPI 3.1 document and SDKs for TypeScript, Python and Go.
- `import-v1`, which copies a v1 database and compares every account, and `demo`, which fills a sample workspace.

### Changed

- PostgreSQL is the only dependency. Redis, Typesense and separate worker processes are gone.
- Amounts are strings of integer minor units everywhere.
- Repeating a request with the same reference returns the original result instead of an error.
- An agent without a policy cannot move money.
- Overdrafts are a property of the account, not of each transfer.

### Removed

- Reconciliation, identities and tokenization, balance monitors, and full-text search.
