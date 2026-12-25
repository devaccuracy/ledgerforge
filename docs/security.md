# Security model

What LedgerForge enforces, where it enforces it, and what remains your job. Exact rules are in the
[specification](spec.md). Report vulnerabilities as described in [SECURITY.md](../SECURITY.md).

## Who is trusted

| Party | Trusted with | Not trusted with |
| --- | --- | --- |
| An agent's key | Proposing transfers within its policy | Its own limits, approvals, or telling the truth about its reasons |
| A service or human key | What its scopes allow | Other workspaces, or approving requests from its own delegation tree |
| The operator token | Every workspace in the deployment | Moving money anonymously: it has to act for a named person |
| Whoever can write to PostgreSQL | Everything | Rewriting history unnoticed, but only if you keep checkpoints elsewhere |

## What is enforced

| Threat | Control |
| --- | --- |
| A prompt-injected agent tries to drain an account | Limits, allowed accounts and approvals are checked in the ledger's own transaction. Nothing the agent says changes them |
| Many small payments, or many requests at once | Budgets are charged per asset over all legs, under row locks, so concurrent payments cannot share the last of a budget |
| Creating child agents to get more budget | Children can only narrow authority, and every payment is charged to all ancestors |
| An agent approves its own payment | Agents cannot hold `approvals:decide`, and deciders must come from another delegation tree |
| A payment continues after a freeze | Freezing waits for payments already being committed, then blocks new ones, captures and approvals |
| A retry pays twice | References are unique per workspace and settled by a database constraint |
| One customer reads another's data | Every query filters by workspace, and PostgreSQL row-level security applies it again |
| A stolen database backup is used to log in | Only SHA-256 hashes of 256-bit random secrets are stored |
| Webhooks are pointed at internal services | Addresses are checked when connecting, after DNS, and redirects are not followed |
| History is edited | Append-only tables, a hash chain, signed checkpoints, and a verifier that replays every entry |

## The audit trail

It is **tamper-evident, not tamper-proof**, and how much it can show depends on what you keep outside the database.

| Someone with | can | and is caught by |
| --- | --- | --- |
| The API, any credential | Not change history at all | |
| Write access to PostgreSQL | Edit recorded money, authority or decisions | `ledgerforge verify`, which compares them with the events. The [specification](spec.md#audit) lists what it does not compare |
| The same, with care | Rewrite an event and everything after it, then let the server seal and sign the result | Only a checkpoint exported earlier |
| The same | Delete the newest history | Only a checkpoint exported after it |
| The same | Add a false change with a matching new event | Nothing here. It looks like any other change, so compare the ledger with your bank and review the event log |

**A signing key does not protect you from someone who can write to the database.** The server signs what it finds there.
Signatures let others check receipts. Exported checkpoints are what make a rewrite of old history visible, so keep them
where the database's administrators cannot reach them:

```sh
ledgerforge audit export > checkpoints-$(date +%F).json
ledgerforge verify --anchor checkpoints-2026-12-25.json
```

An anchor covers events up to its newest checkpoint. Later events, and events not sealed yet (normally a second or two),
are not covered until the next export. A receipt that a counterparty already holds is evidence too: it stops matching
if that history is rewritten.

If the chain goes back or changes under a running server, sealing stops at the next event in that workspace. The audit
status and `ledgerforge verify` then say so. Find out why before you continue. After restoring a backup on purpose, run
`ledgerforge audit resume --workspace ID` for each workspace. You can do that at once, before sealing stops. It records
the chain head that you accepted, and running servers log it.

Verification proves that the records are consistent. It cannot prove that a bank payment happened or that a business
decision was right.

## Your job

- Run the API behind TLS, and keep PostgreSQL and the operator token private. If the API is on the internet, set
  `LF_OPERATOR_LISTEN` to a private address: the public one then refuses the operator token, even if it leaks.
- Export checkpoints on a schedule, at least daily, and store them under separate control.
- Set `LF_SIGNING_KEY` if others will check your receipts, and keep a copy of it outside the database's backups.
- Give each agent its own key. Give approval to people or services that agents cannot reach.
- When a person leaves, freeze or revoke their principal. The scopes in `LedgerForge-Act-As` count for one request, so
  sending fewer of them does not stop the agents that the person created.
- When a key leaks, revoke it, then look in the event log for what it created before that. Keys, agents, webhook
  endpoints and scheduled transfers stay in force until you revoke, disable or release them too. If in doubt, freeze
  the agent, which stops its scheduled transfers and everything it delegated to.
- Keep the servers' clocks synchronised. Budget windows and expiry use the server's clock.
- Treat names, descriptions, metadata and agent reasons as untrusted text wherever you show them, above all when you
  pass them to another model.
- Check webhook signatures and deduplicate by event ID, because a delivery can arrive twice.

## Running it

- The database login must own its database and have `CREATEROLE`; it need not be a superuser. `migrate` creates one role
  per database, named `lf_tenant_...`. Dropping the database leaves that role behind, so drop it as well.
- `pg_dump` and `pg_restore --no-owner --role=LOGIN` work, also to another server. There the restore reports that the
  `lf_tenant_...` role does not exist. Run `ledgerforge migrate` afterwards, which creates it with its grants, and then
  `ledgerforge verify`.
- Connect directly to PostgreSQL. Connection poolers such as PgBouncer have not been tested.
- A server that stalls in the middle of a payment can delay other payments, a freeze or a halt by about 10 seconds, until
  PostgreSQL ends its session.
- When a 503 says that the outcome is not known, repeat the request with the same reference. If it has none, read the
  state first.
