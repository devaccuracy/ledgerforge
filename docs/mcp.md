# LedgerForge MCP server

LedgerForge exposes its financial workflows through the Model Context Protocol
(MCP) in two ways:

1. **Remote Streamable HTTP (`/mcp`)** mounted directly on the LedgerForge HTTP
   server (`mcp.enabled: true`), authenticated per request with scoped API keys
   (`X-LedgerForge-Key` or `Authorization: Bearer <key>`) so cloud agents never
   need database credentials.
2. **Local stdio (`ledgerforge-mcp`)**, a local subprocess using the same
   LedgerForge configuration and database connection as the main service.

## Remote Streamable HTTP (recommended for production agents)

Enable the HTTP MCP endpoint in `ledgerforge.json` (or via environment variables
`LEDGERFORGE_MCP_ENABLED=true`, `LEDGERFORGE_MCP_PATH=/mcp`,
`LEDGERFORGE_MCP_ALLOW_WRITES=false`):

```json
{
  "server": {
    "secure": true,
    "secret_key": "<master secret>"
  },
  "mcp": {
    "enabled": true,
    "path": "/mcp",
    "allow_writes": false
  }
}
```

Every MCP request authenticates through `AuthMiddleware`, resolves that key's
scopes and effective spending policy per call, and enforces fail-closed
authentication on tools, resources, and prompts. Agents connect with standard
Streamable HTTP MCP clients sending `Authorization: Bearer <agent key>` or
`X-LedgerForge-Key: <agent key>`.

## Local stdio build and run

```bash
go build -o ledgerforge-mcp ./cmd/ledgerforge-mcp
./ledgerforge-mcp --config ./ledgerforge.json
```

Standard output is reserved for MCP protocol messages. Logs and audit events
are written to standard error.

## Local stdio client configuration

For a local MCP client that uses TOML configuration:

```toml
[mcp_servers.ledgerforge]
command = "/absolute/path/to/ledgerforge-mcp"
args = ["--config", "/absolute/path/to/ledgerforge.json"]
```

For stdio mode, run it as a local subprocess or behind a separately
authenticated MCP transport; never expose its stdio stream through an
unauthenticated proxy. Use the built-in Streamable HTTP `/mcp` endpoint for
remote and multi-agent deployments.

## Financial workflows

By default, the server is read-only and exposes tools to retrieve and list
ledgers, balances, transactions, historical balance states, and fund-lineage
data. Pagination is capped at 100 records per request.

Use the higher-level tools for normal financial work:

| Need | MCP capability |
| --- | --- |
| Find an account or wallet | `ledgerforge_find_balance` by indicator and currency |
| Filter balances or transactions | `ledgerforge_filter_balances` and `ledgerforge_filter_transactions` with bounded structured filters |
| Simulate a transfer, refund, or batch | `ledgerforge_preview_transfer`, `ledgerforge_preview_refund`, and `ledgerforge_preview_bulk_transfers` (balance + policy projection, read-only) |
| Investigate a payment | `ledgerforge_get_transaction_context`, which includes source and destination balance summaries |
| Audit a past position | `ledgerforge_get_balance_at_time` using snapshots or source transactions |
| Inspect hash-chain status | `ledgerforge_get_audit_status` (`verify: true` requires administrator authority over HTTP) |
| Use LedgerForge data as context | `ledgerforge://ledgers/{ledger_id}`, `ledgerforge://balances/{balance_id}`, and `ledgerforge://transactions/{transaction_id}` resources |
| Guide an agent safely | `ledgerforge_investigate_balance`, `ledgerforge_investigate_transaction`, and `ledgerforge_prepare_transfer` prompts |

Write tools also accept optional `rationale`, `task_id`, and `trace_id` intent
fields, which are persisted on policy admissions and sealed into canonical v4
provenance. Policy denials return structured JSON payloads (`error_code` using
`POL_*` codes, `message`, and exact minor-unit `details`).

Every balance and transaction result includes an exact `*_minor` summary. These
values are base-10 integer strings and are the source of truth for accounting
decisions. Apply the transaction's explicit precision only for presentation;
legacy balance `currency_multiplier` metadata is not a conversion guarantee.
Never make accounting decisions from a floating-point amount.

State-changing tools are intentionally absent until the operator opts in:

```bash
./ledgerforge-mcp --config ./ledgerforge.json --allow-write
```

With `--allow-write`, the server additionally enables tools to create ledgers
and balances, transfer funds, create controlled bulk transfer batches, refund
eligible transactions, use advanced scheduled or split transaction workflows,
and commit or void inflight transactions. Each write tool invocation produces a
structured audit log entry.

Every write requires `confirm: true`, an intent check rather than independent
approval. Bind a constrained agent with `--api-key` or
`LEDGERFORGE_MCP_API_KEY`; the server resolves that key's validity and scopes on
each call and applies its server-enforced policy. An unbound process retains
local datasource authority. See [agent safety](agent-safety.md) for independent
approval holds and the separate HTTP decision workflow.

For ordinary transfers, use `ledgerforge_transfer_funds` rather than the
advanced queue tool. It accepts an exact integer amount and an idempotency
reference:

```json
{
  "source_balance_id": "bal_customer_cash",
  "destination_balance_id": "bal_merchant_payable",
  "amount_minor": "1234",
  "currency": "USD",
  "currency_multiplier": 100,
  "reference": "payment-order-1042",
  "description": "Order 1042",
  "confirm": true
}
```

This transfers exactly 1,234 minor units ($12.34 at a multiplier of 100).
Transaction references remain the idempotency key. `ledgerforge_create_bulk_transfers`
supports one to 100 transfers and can be made atomic; use `run_async` only when
your operational workflow can observe completion through its existing queue and
webhook operations.

## Production guidance

- Use a dedicated database credential with only the permissions required by
  the tools you choose to enable.
- Keep write access disabled for analysis, support, and reporting agents.
- Treat enabling `--allow-write` as production access: restrict who can change
  the MCP client configuration and collect standard-error audit logs.
- Keep the MCP server on local stdio or place a separately authenticated,
  authorized transport in front of it. `confirm: true` prevents accidental
  tool calls but does not replace identity, authorization, or approval policy.
- Run the existing LedgerForge workers for queued and scheduled transactions;
  the MCP server is an integration interface, not a replacement worker.

With an API-key identity configured, policy inspection tools/resources expose
effective rules, UTC capacity and pending approvals. With writes enabled,
`ledgerforge_submit_policy_transaction` admits an exact transfer under that
identity. It cannot supply its own independent approval decision. The
[policy example](../examples/agent-policy/README.md) uses separate HTTP credentials
for initiation and approval.
