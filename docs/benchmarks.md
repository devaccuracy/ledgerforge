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

# Benchmarks

Reproducible performance measurements for LedgerForge's financial, policy, and
verification primitives, plus instructions for end-to-end load testing against
PostgreSQL and Redis.

We separate **in-process core microbenchmarks** from **end-to-end database and
queue load tests**. In-process numbers measure the CPU and allocation overhead
added by LedgerForge's exact arithmetic, spending policy engine, and
cryptographic sealing; end-to-end throughput in production is governed by
PostgreSQL transaction latency, hot-balance contention, disk IOPS, and Redis
worker concurrency.

## Reproducing core microbenchmarks

Run the benchmark suite from the repository root:

```sh
make bench
```

Or directly with `go test`:

```sh
go test -bench=. -benchmem -count=3 -run=^$ ./tests/benchmarks/...
```

## Reference run (v1.1.0)

Captured on **13 December 2026** with **Go 1.26.12** (`linux/amd64`) on an
8-vCPU **Intel Xeon Platinum 8581C @ 2.30 GHz** (`Linux 7.0.0-1018-gcp`),
median of 3 runs (`-count=3`):

| Benchmark | What it measures | Median latency | Throughput (single-core equiv.) | Memory / allocs |
| --- | --- | ---: | ---: | ---: |
| `BenchmarkParseAmount` | Exact decimal-to-integer minor-unit parsing (`model.ParseAmount`) | **458.8 ns/op** | ~2.18M ops/s | 208 B · 9 allocs |
| `BenchmarkCalculateDistributionsPrecise5Way` | Deterministic 5-way marketplace split allocation (`model.CalculateDistributionsPrecise`) | **5.77 µs/op** | ~173k splits/s | 4,949 B · 157 allocs |
| `BenchmarkCanonicalChainV4Seal` | Canonical Chain v4 SHA-256 commitment with full KYA provenance JSON (`model.ComputeChainHashVersion(4)`) | **13.71 µs/op** | ~73k seals/s | 11,432 B · 75 allocs |
| `BenchmarkPolicyIntersect4LevelDelegation` | Effective policy intersection across a 4-level API-key delegation hierarchy (`policy.Intersect`) | **8.19 µs/op** | ~122k evals/s | 3,930 B · 168 allocs |
| `BenchmarkPolicyValidateNarrowing` | Child-vs-ancestor monotonic policy narrowing check (`policy.ValidateNarrowing`) | **2.31 µs/op** | ~432k checks/s | 992 B · 47 allocs |
| `BenchmarkPolicyComputeIntentHash` | Deterministic SHA-256 agent intent commitment (`policy.ComputeIntentHash`) | **506.1 ns/op** | ~1.98M hashes/s | 352 B · 4 allocs |
| `BenchmarkIntegrityReplay1000Txns` | Full read-only balance replay over 1,000 applied transactions across 100 balances (`integrity.Check`) | **3.21 ms/op** | ~311k txns/s | 1.87 MB · 75,761 allocs |

### Reading these numbers

- **Agent guardrails add microseconds, not milliseconds:** evaluating a 4-level
  delegation chain and computing an intent hash take under **9 µs** of CPU time
  combined. In a live HTTP or `/mcp` request, policy latency is dominated by
  the PostgreSQL transaction that reserves budget capacity under row locks, not
  policy math.
- **Cryptographic KYA provenance is cheap to seal and verify:** canonical v4
  hashing runs at **~73,000 records/sec per core**, and in-memory economic
  replay checks **~311,000 transactions/sec per core**.

## End-to-end PostgreSQL and Redis load testing

To measure real API acceptance rate, queue drain time, inflight commit
contention, and PostgreSQL throughput on your own hardware, use the k6 load
test suite in [`tests/loadtest/`](../tests/loadtest/README.md):

- `tests/loadtest/script.js` — standard transfer ingestion and queue drain
- `tests/loadtest/bulk.js` — bulk batch submission
- `tests/loadtest/inflight-concurrent-commit.js` — concurrent partial/full
  inflight settlement contention
- `tests/loadtest/multi-sources.js` and `multi-destinations.js` — split
  transfers
- `tests/loadtest/refund.js` — linked refunds
- `tests/loadtest/scheduled.js` — scheduled transactions

Always report PostgreSQL version, storage class (NVMe/SSD IOPS), connection
pool size, synchronous vs. queued mode, and hot-balance distribution when
publishing end-to-end throughput numbers.
