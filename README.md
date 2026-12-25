<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/wordmark-dark.png">
    <img src="docs/assets/wordmark-light.png" alt="LedgerForge" width="300">
  </picture>
</p>

<p align="center"><strong>A double-entry ledger that lets AI agents move money within limits you set.</strong></p>

LedgerForge records money movement for wallets, payouts, marketplaces and billing. AI agents are
first-class actors in it: each one has its own identity, budget and allowed accounts, larger payments wait
for a person, and every decision ends up in an audit trail you can check.

The limits live in the ledger, not in prompts or application code. A payment, its budget check and its
approval request succeed or fail together in one PostgreSQL transaction.

```
agent ── POST /v2/transfers ──▶ policy ──▶ allowed            posted
                                  │  └───▶ needs approval     funds reserved, waits for a person
                                  └──────▶ refused            says which rule, the limit and what is left
```

## Try it

You need Docker.

```sh
export POSTGRES_PASSWORD=$(openssl rand -hex 24) LF_SIGNING_KEY=$(openssl rand -base64 32)
docker compose up --build -d --wait
docker compose exec ledgerforge /ledgerforge demo
```

`demo` fills a workspace with a fictional travel company and prints two keys: one for its supplier payments
agent, and one for the finance desk. The agent may pay hotels and airlines, up to 20,000 USD at a time, and needs
a person above 5,000 USD.

```sh
export KEY=lfk_...   # printed by demo

# 1,200.00 USD to a hotel: posted at once.
curl -s localhost:8420/v2/transfers -H "Authorization: Bearer $KEY" -d '{
  "reference": "invoice-3001", "source": "@cash-usd", "destination": "@hotels-usd",
  "asset": "USD", "amount": "120000", "intent": {"rationale": "Invoice HT-3001, 4 nights"}
}'

# 9,000.00 USD: the money is reserved, and a person has to approve.
curl -s localhost:8420/v2/transfers -H "Authorization: Bearer $KEY" -d '{
  "reference": "invoice-3002", "source": "@cash-usd", "destination": "@hotels-usd",
  "asset": "USD", "amount": "900000", "intent": {"rationale": "Invoice HT-3002, group booking"}
}'

# 30,000.00 USD: refused, with the reason.
curl -s localhost:8420/v2/transfers -H "Authorization: Bearer $KEY" -d '{
  "reference": "invoice-3003", "source": "@cash-usd", "destination": "@hotels-usd",
  "asset": "USD", "amount": "3000000", "intent": {"rationale": "Prepay the season"}
}'
```

The second answer has an `approval_id`. Approve it as the finance desk, and the payment is posted:

```sh
export APPROVER=lfk_...   # the other key printed by demo

curl -s localhost:8420/v2/approvals/apr_.../approve -H "Authorization: Bearer $APPROVER" -d '{
  "reason": "Checked against the booking"
}'
```

Connect an agent over MCP with the same key and the same limits:

```sh
claude mcp add --transport http ledgerforge http://localhost:8420/mcp --header "Authorization: Bearer $KEY"
```

## What it does

**Agents with limits.** Policies cap each transfer, each hour, each day and the lifetime, limit how often an
agent may pay, and list the accounts it may use. An agent without a policy cannot move money. Agents can
delegate to other agents; children can only have less authority, and they spend from their ancestors' budgets.

**People in control.** Payments above a threshold reserve the funds and wait. Agents can never hold the
approval scope, and nobody can approve a request from their own delegation tree. Freezing an agent stops it
and everything it delegated to. Halting a workspace stops all of it.

**Exact books.** Amounts are integers in minor units and travel as strings. Holds, partial captures,
reversals, scheduled transfers and atomic batches are built in. Repeating a request with the same reference
never pays twice.

**Evidence.** Every change is journaled in the same transaction, chained with SHA-256 and sealed into signed
checkpoints. `ledgerforge verify` replays every entry and recomputes the chain. A receipt lets someone else
check one payment offline, including who approved it and the reason the agent gave.

**One dependency.** PostgreSQL. Queues, webhooks, budgets and locks all live there.

## What it does not do

- It records and controls money movement; it does not connect to banks or card networks. Freezing an agent
  cannot recall money that an outside payment provider has already sent.
- The audit trail is tamper-evident, not tamper-proof. Someone who can rewrite the whole database can rewrite
  the chain too, unless you keep exported checkpoints somewhere they cannot reach. See
  [security](docs/security.md).
- An agent's stated reason is its own claim. LedgerForge records it and does not verify it.
- It does not convert currencies. Model an exchange as two legs through exchange accounts.

## Documentation

- [Specification](docs/spec.md): exact behaviour, the HTTP API, configuration and the command line
- [Security model](docs/security.md): what is enforced, where, and what remains your job
- [Moving from v1](docs/migrating-from-v1.md)
- [OpenAPI document](api/openapi.yaml), and SDKs for [TypeScript](sdk/typescript), [Python](sdk/python) and
  [Go](sdk/go)

## Develop

Go 1.26 and Docker. The SDK tests also need Node.js and Python.

```sh
make test-db   # a disposable in-memory PostgreSQL
make check     # format, vet, race tests, SDK tests, build
```

`test/system` runs the real binary, kills it repeatedly under load, and checks that no money was lost, paid
twice or spent over budget.

## License

[Apache 2.0](LICENSE). See [NOTICE](NOTICE).
