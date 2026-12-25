# Contributing

Bug reports and focused pull requests are welcome. For a larger change, open an issue first, so that we can agree on the
behaviour before you write the code. Report vulnerabilities privately, as described in [SECURITY.md](SECURITY.md).

## Set up

You need Go 1.26 and Docker. The SDK tests also need Node.js 20 or later and Python 3.11 or later.

```sh
git clone https://github.com/devaccuracy/ledgerforge.git
cd ledgerforge
make test-db       # a disposable in-memory PostgreSQL on 127.0.0.1:55499
make check         # format, vet, race tests, SDK tests, build
make test-system   # the real binary under load, with crashes; takes longer
```

`docker rm -f lfv2-pg` removes the test database. To use another one, set `LF_TEST_DATABASE_URL`. The tests create and
drop databases on that server, so never point them at one with real data.

No checks run automatically on a pull request. Run them yourself and say so in the description; a maintainer runs them
again before merging.

## Where things are

| Path | What it holds |
| --- | --- |
| `docs/spec.md` | The behaviour. Change it together with the code |
| `internal/domain` | Types, error codes and the interfaces between packages |
| `internal/store` | PostgreSQL schema, migrations, tenant isolation and the event journal |
| `internal/ledger`, `internal/policy` | Transfers and accounts; agents, limits and approvals |
| `internal/audit`, `internal/proof` | The hash chain, verification and receipts |
| `internal/httpapi`, `internal/mcp` | The two interfaces to the same services |
| `api/openapi.yaml` | The HTTP API. Tests compare it with the router and the Go types |
| `sdk` | Clients for Go, Python and TypeScript |

## Changes

- Keep a pull request to one subject, and say what changes for users.
- Add a test that fails without your change. Anything that moves money needs a test against PostgreSQL, with concurrent
  requests where they matter.
- Never edit a migration that has been released. Add a new one.
- Note changes that users will see in `CHANGELOG.md`.

Contributions are licensed under the [Apache License 2.0](LICENSE), like the rest of the project.

## Release

For maintainers. Date the entry in `CHANGELOG.md`, and tag the commit twice: `vX.Y.Z` for LedgerForge and `sdk/go/vX.Y.Z`
for the Go SDK, which is a module of its own. Then either start the workflow *Release* by hand, which checks the tag and
creates a draft release, or run `scripts/release.sh vX.Y.Z` in a clean checkout of the tag and upload the files from
`dist/vX.Y.Z`.
