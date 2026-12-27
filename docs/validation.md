# Validation and benchmarks

Executed on Linux/amd64, Intel i5-1135G7 (8 logical CPUs), Go 1.25.1, local PostgreSQL 17 / pgvector 0.8.0, ONNX Runtime 1.22.0, float32 all-MiniLM-L6-v2 (384 dimensions). Model and runtime checksums are pinned in the provisioning script/config and Dockerfile.

The race-enabled suite passed with real PostgreSQL and real ONNX artifacts. The database tests use an explicit deterministic vector fixture to isolate persistence/scoring semantics; the ONNX test separately checks real semantic ordering, dimensions, normalization and cache isolation. Before the API simplification, a compiled-service smoke test exercised the real MiniLM engine with CLI migrations/preparation, authorized HTTP recording/retrieval, idempotency, supersession, historical inspection and Prometheus metrics.

## Measured microbenchmarks

One run with `-benchtime=1s -benchmem`:

| Benchmark | Mean time | Go allocation per operation | Notes |
|---|---:|---:|---|
| Scoring + ranking | 727 ns | 840 B | In-memory state/evidence update |
| ONNX embedding | 4.23 ms | 20.1 KB | ~237 texts/s, cache disabled, one short prompt, CPU |
| PostgreSQL retrieval | 33.1 ms | 784 KB | ~30 requests/s serial, 5,000 synthetic groups, 3-dimensional database fixture |

The synthetic vector benchmark measured recall@10 of 1.0 and group table/index storage of 3,219,456 bytes. This small-dimensional result is a benchmark sanity check, not an estimate of production recall at 384 dimensions or millions of rows. Retrieval includes authorization, answer ranking, retrieval-event writes and transaction commit; it is not just the ANN query. Go allocation reports exclude native ONNX Runtime buffers. Measure process RSS/cgroup peak memory as well as Go heap in production.

Reproduce:

```sh
TEST_DATABASE_URL='postgres://postgres:password@localhost:5432/postgres?sslmode=disable' \
EMBEDDING_TEST_CONFIG=/absolute/path/embedding.json \
go test ./internal/memory ./internal/embedding ./internal/store \
  -run '^$' -bench . -benchtime=10s -benchmem
```

The benchmark creates/drops its own database and role; it never clears an existing database. The source provider fixture is used only in tests, and production startup requires a valid ONNX engine/model configuration.

## Semantic quality calibration

`cmd/evaluate` compares feedback rules and grouping decisions with labeled JSONL ground truth:

```sh
go run ./cmd/evaluate -embedding-config /absolute/path/embedding.json \
  -data testdata/evaluation.jsonl > quality-report.json
```

Set `QUALITY_REPORT=/absolute/path/quality-report.json` to expose measured grouping/classification accuracy and sample counts on `/metrics`. The included dataset is a small regression sample, not a statistically meaningful accuracy claim. Replace it with independently labeled, representative domain/language data, including paraphrases, negation, time changes, entities, constraints, formatting requests and adversarial stored content. Regenerate the report after model, threshold or classifier changes. Never report classifier self-confidence as measured accuracy.

With domain-neutral literal grouping, the bundled sample scores 8/8 feedback cases and 3/4 grouping cases at threshold 0.8 using the `minilm-v1` fixture model configuration. The missed grouping case is a cloud-provider paraphrase: it remains a valid positive label, but the default policy deliberately leaves the prompts in separate groups. Semantic retrieval can still return related memories. These small counts do not establish production accuracy.

## Capacity acceptance

Before production acceptance, benchmark at the intended interaction/group count and embedding dimensions, with realistic tenant/scope distributions. Compare ANN results to exact scoped cosine results; measure recall@K, p50/p95/p99 latency, concurrent throughput, database CPU/WAL/index size, lock waits, native RSS, cache hit rates and pool saturation. Test write-heavy correction traffic, heavily filtered tenants, outbox catch-up after downtime, PostgreSQL restart/PITR recovery, and model-upgrade maintenance windows. The supplied tests demonstrate functional correctness; they do not establish a million-interaction capacity SLA.

The repository does not automatically partition live tables or perform production index maintenance. Partition boundaries and maintenance windows require workload-specific DBA planning and database migration review. `prepare` creates the required indexes; VACUUM/ANALYZE, backups and partition management remain deployment responsibilities.

Normalization regressions verify preservation of case, punctuation, negation, numbers, temporal wording, provider names and internal whitespace, plus Unicode normalization. The two-operation ingestion lifecycle has additional integration tests for automatic session targeting, literal grouping without annotations and trusted internal semantic grouping, generated consistency across independent sessions, ordinary confirmation/correction turns, delayed implicit-evidence reversal, no duplicate raw feedback turns, internally correlated retrieval receipts, session-context influence penalties, session-only retrieval and concurrent ingestion. HTTP boundary tests verify the removal of management routes and retention of health/readiness/metrics. Re-run capacity measurements for this version: session examples and internal classification add work relative to the earlier benchmark.

A compiled-service smoke test for the simplified API also passed using real MiniLM artifacts and PostgreSQL: migration/prepare retries, ingestion idempotency, automatic user correction and confirmation, semantic and session-only retrieval, removed management routes, and retained health/readiness/protected metrics. An injected database-write failure test verifies atomic rollback of both the raw feedback turn and its score changes, followed by a successful retry.
