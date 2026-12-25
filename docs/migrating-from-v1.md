# Moving from v1

Version 2 is a new engine with a new API and schema. It does not upgrade a v1 database in place: it copies the
history into a new v2 workspace and checks that every account matches.

This repository contained version 1 until version 2.0.0 replaced it. Version 1 is no longer developed and gets no more
fixes, including security fixes. Your v1 deployment keeps working until you switch, and nothing in v2 changes a v1
database. The v1 releases and container image are no longer published, so keep your own copy of the program or image
until you have moved.

The code that calls v1 has to be adapted, because the API is different. Version 2 does not have reconciliation,
identities and tokenization, balance monitors or full-text search. If you need one of them, write to
[support@ledgerforge.io](mailto:support@ledgerforge.io) before you move.

## Before you start

1. Stop sending new transactions to v1 and let its workers finish. The import refuses to run while anything is queued
   or scheduled.
2. Run `ledgerforge verify` with your installed copy of v1, and resolve what it reports.
3. Back up the v1 database. The import only reads it.

## Import

Both versions name their program `ledgerforge`. Use the one from v2 here:

```sh
export LF_DATABASE_URL='postgres://...'      # the new, empty v2 database
export LF_V1_DATABASE_URL='postgres://...'   # v1
ledgerforge migrate
WORKSPACE=$(ledgerforge workspace create --name 'Production')
ledgerforge import-v1 --workspace "$WORKSPACE" > import-report.json
ledgerforge verify
```

`verify` exits with 3 and says that events are not sealed yet until `ledgerforge serve` has run for a few seconds with this
database. Start it, then run `verify` again: it should exit with 0.

If it is interrupted, run it again: it continues without duplicating anything. It ends by comparing credits, debits and
holds on every account with v1, and fails if one differs.

## What is copied

| v1 | v2 |
| --- | --- |
| Ledger | Ledger |
| Balance | Account, found by the code `@v1:<balance_id>` |
| Precision, such as 100 | Asset scale, such as 2. A currency used with two precisions cannot be imported |
| `APPLIED` transaction | Posted transfer with the original reference and effective date |
| `INFLIGHT` transaction | A hold for what is still open. Finished parts are posted transfers |
| `VOID`, `REJECTED` | Not copied, because they moved nothing. Counted in the report |
| Metadata | Kept, plus the v1 IDs under `v1` |
| Identities | Not copied. Their IDs are kept in account metadata |
| API keys and policies | Not copied. Only hashes of v1 keys exist. Create agents, policies and keys in v2 |
| Reconciliation, tokenization, balance monitors, search | Not part of v2.0 |

Accounts that went below zero in v1, and v1's `@` accounts, are imported without a floor. The report lists them; set a
floor where one belongs.

## Changes in your code

| v1 | v2 |
| --- | --- |
| `X-LedgerForge-Key` | `Authorization: Bearer` |
| `precise_amount: 1250` with `precision: 100` | `amount: "1250"`, always a string |
| `inflight: true`, then commit or void | `mode: "hold"`, then `/capture` or `/release` |
| `skip_queue` | Not needed: a response means the transfer is committed |
| `allow_overdraft` on each transaction | `floor` or `unbounded` on the account |
| A repeated reference gives 409 | The same request returns the original transfer with 200. Different details give 409 |
| Spending policy per API key | Policy per agent. An agent without a policy cannot pay |
| `POL_DAILY_LIMIT_EXCEEDED` | `policy_daily_limit_exceeded` |
