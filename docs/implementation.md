# Mentalist implementation guide

This guide follows the current Go source. For design decisions and trust boundaries, read [architecture](architecture.md). The consumer contract is [OpenAPI](openapi.json); settings and deployment prerequisites are in [configuration](configuration.md).

## Source map

| Location | Responsibility |
|---|---|
| [`cmd/mentalist/main.go`](../cmd/mentalist/main.go) | Configuration, `serve`/`migrate`/`prepare`/`reembed`, startup and graceful shutdown |
| [`internal/httpapi/server.go`](../internal/httpapi/server.go) | Five registered routes, identity resolution, strict JSON decoding, deadlines, response/error handling, metrics |
| [`internal/memory/api.go`](../internal/memory/api.go) | Public ingestion/retrieval DTOs, internal request conversion, conservative semantic inference |
| [`internal/memory/types.go`](../internal/memory/types.go) | Provider/classifier contracts, feedback rules, answer state, scoring and ranking |
| [`internal/store/ingest.go`](../internal/store/ingest.go) | Consumer store entry points and preceding-session feedback targeting |
| [`internal/store/store.go`](../internal/store/store.go) | Pool/RLS setup, idempotency, immutable turn insertion, grouping, answer matching and ledger writes |
| [`internal/store/feedback.go`](../internal/store/feedback.go) | Transactional corrections, internal reclassification/replay, outbox draining and polling |
| [`internal/store/retrieve.go`](../internal/store/retrieve.go) | Vector/session search, current-state refresh, ranking, examples, context packing, receipts and internal inspection |
| [`internal/store/reembed.go`](../internal/store/reembed.go) | Restartable model-version projection copying |
| [`internal/embedding/engine.go`](../internal/embedding/engine.go) | Artifact verification, WordPiece, local ONNX inference, pooling/normalization and caching |
| [`internal/telemetry/telemetry.go`](../internal/telemetry/telemetry.go) | Tracing and Prometheus process/quality measurements |
| [`sdk/client.go`](../sdk/client.go) | HTTP `Ingest`, `Retrieve`, and the two-operation `Run` helper |
| [`memory/memory.go`](../memory/memory.go) | In-process façade, worker lifecycle and pool cleanup |
| [`embedding/embedding.go`](../embedding/embedding.go) | Public embedding-engine exports |
| [`migrations`](../migrations) | Embedded schema versions 1 and 2 |
| [`cmd/evaluate`](../cmd/evaluate) | Labeled evaluation of the same inference/classification rules used by ingestion |
| [`cmd/mentalist-admin`](../cmd/mentalist-admin) | Separately credentialed compliance erasure; no HTTP route |

The HTTP `Backend` interface is the transport seam. `EmbeddingProvider` and `Classifier` are the inference/classification seams. Scoring and ranking are pure state functions. The PostgreSQL store coordinates domain decisions and persistence inside transactions; it is not implemented as an abstract repository for every table.

## Startup and database preparation

The service reads `MEMORY_CONFIG`, defaulting to `config.json`. It validates scoring settings and configured bearer principals. The database role and model artifacts must already exist.

```sh
export MEMORY_CONFIG=config.json
export ADMIN_DATABASE_URL='postgres://schema_owner:password@localhost:5432/memory?sslmode=disable'
export DB_RUNTIME_ROLE=memory_app

go run ./cmd/mentalist migrate
go run ./cmd/mentalist prepare

export DATABASE_URL='postgres://memory_app:password@localhost:5432/memory?sslmode=disable'
go run ./cmd/mentalist
```

These are local-development URLs; production uses verified database TLS. Create `memory_app` as a separate `NOSUPERUSER NOBYPASSRLS` role first. Use local absolute model/runtime paths for native execution, or follow the [README](../README.md) Compose setup.

`migrate` takes an administrative advisory lock and records applied versions in `schema_migrations`. `prepare` verifies artifact checksums, registers or validates the immutable model identity, creates its HNSW index, and grants the configured runtime role access to the required objects.

| Migration | Changes |
|---|---|
| [`001_init.sql`](../migrations/001_init.sql) | Core tables, foreign keys/checks, immutable-record triggers, scope/tenant RLS, filtering indexes |
| [`002_ingestion.sql`](../migrations/002_ingestion.sql) | Receipt prompt fingerprints and lookup index, session-order index, wall-clock defaults for turns/receipts, memory-influence provenance flag |

Migration 2 does not replace existing raw history. Pre-migration receipts without a fingerprint cannot be automatically correlated by the new prompt lookup. Existing manually annotated groups can also remain separate from newly inferred semantic keys while still being searchable as authorized historical memories.

For `serve`, startup loads and smoke-checks ONNX, opens a 20-connection PostgreSQL pool, rejects a privileged runtime role, and validates model metadata. It then starts the HTTP server and internal outbox worker. Shutdown cancels the worker, gracefully drains HTTP requests, closes the pool, and releases tracing/inference resources.

## HTTP contract

Use `Authorization: Bearer ...` on both memory operations. Supply the stable key in either `Idempotency-Key` or `idempotency_key`; conflicting values are rejected. Use distinct keys for ingestion and retrieval. JSON bodies are limited to 1 MiB and unknown input fields are rejected.

### Ingest a completed turn

```sh
curl -X POST http://localhost:8080/v1/memory/ingest \
  -H "Authorization: Bearer $MEMORY_TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: conversation-a-turn-1' \
  -d '{
    "session_id": "59fcf1bc-d7bd-4fc0-bdf6-e04a63d2b12a",
    "prompt": "Which cloud provider do we use?",
    "response": "AWS"
  }'
```

The response has this shape; the UUID is generated by the service:

```json
{"interaction_id":"9a8c5176-b09c-42dd-b53b-c01d3d647a68","status":"stored"}
```

Required data is a session UUID, nonempty prompt/response, and an idempotency key. Optional fields are `conversation_id`, `llm_model`, `context`, `tool_calls`, `scope`, and `scope_key`. Omitted model labels become `unspecified`; omitted scope becomes user scope. Session conversation metadata must remain consistent when explicitly supplied.

The internal path is `Store.Ingest` → `IngestRequest.Internal` → `record(..., automatic=true)`:

1. Infer semantics and embed the actual prompt/response; validate normalized vectors.
2. Begin a transaction, set RLS claims, lock/check the idempotency key, then lock and validate the session.
3. Resolve any matching recent retrieval receipt internally. Find the preceding eligible session turn and classify the current user prompt.
4. Insert the actual raw interaction once, including memory-influence provenance.
5. For recognized feedback, call `applyFeedbackTx`, attach the turn to the target/replacement group, and insert a `feedback_turn` evidence link. Do not create an acknowledgment answer or pending acknowledgment acceptance.
6. Otherwise, match/create the group and canonical answer variant, apply consistency evidence where allowed, record `generated` evidence, and enqueue the implicit-feedback window.
7. Commit the turn, feedback, projection, evidence, events and job together. A write failure rolls the transaction back; retry the identical payload/key.

`Record` and explicit `Feedback` still exist inside the internal store for maintenance/testing. They are not the consumer path; using `Record` directly bypasses automatic feedback classification.

### Retrieve prompt-related evidence

```sh
curl -X POST http://localhost:8080/v1/memory/retrieve \
  -H "Authorization: Bearer $MEMORY_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
    "idempotency_key": "conversation-a-query-2",
    "session_id": "59fcf1bc-d7bd-4fc0-bdf6-e04a63d2b12a",
    "prompt": "What cloud platform do we use?",
    "top_k": 5,
    "token_budget": 2048
  }'
```

Omit `prompt` for session-only retrieval. Both modes require a session UUID and key. `top_k` defaults to 10 and supports 1–100; `token_budget` defaults to 2048 and supports 128–16384.

The response contains:

| Field | Meaning |
|---|---|
| `matches` | Current answer variants, representative prompts, confidence/status, score breakdowns and uncertainty |
| `session_examples` | Up to three recent raw turns from this owned session that fit the context budget |
| `memory_context` | Escaped, budgeted evidence for the integrating LLM |
| `retrieval_id` | Receipt identifier for tracing/provenance; callers do not need to echo it |

`RetrieveMemories` converts the DTO and calls `Store.Retrieve`. That method checks idempotency/session ownership, runs either a model-specific HNSW query or a session-supported answer query, refreshes rows under group/answer locks, ranks variants, and packs complete entries into the context budget. Ranked memories are packed first; examples use the remaining space. It then commits a receipt and retrieval events with zero positive evidence.

The automatic receipt lookup in the next ingestion considers the latest matching canonical-prompt fingerprint or session-only receipt after the previous stored turn. Returned semantic memories and raw session examples can both set `memory_influenced`, reducing later positive reinforcement.

### Operational and error behavior

`/health` reports process liveness. `/ready` checks the pool and embedding provider. `/metrics` requires the separate configured `metrics_token`; keep it restricted to monitoring clients.

Memory operations return 400 for validation errors, 401 for missing/invalid credentials, 403 for recognized access denial, and 409 for changed payloads under an existing visible key. Selected infrastructure failures are sanitized to 503. Removed management routes return 404; unsupported methods on registered routes return 405. See `Server.fail` for the actual mapping rather than assuming all internal errors receive one uniform status.

## How ordinary turns cause learning

Use one session UUID for each chronological conversation and ingest every completed turn, including follow-ups:

| Turn | User prompt | Actual agent response | Internal consequence |
|---|---|---|---|
| 1 | Which cloud provider do we use? | AWS | Provisional group/answer and pending implicit acceptance |
| 2 | Yes, that's correct. | Thanks for confirming. | Reinforce the AWS answer; retain this turn once |
| 3 | That's incorrect. We migrated to Azure. | Understood, Azure is the current provider. | Supersede AWS, create/reinforce the user-provided replacement, retain all earlier turns |
| 4 | Yes, that's correct. | Thanks. | Reinforce the replacement associated with turn 3 |

The replacement may be represented by the user's full correction phrase; canonicalization recognizes selected migration prefixes when matching later answers. It is not generated from the acknowledgment response.

The default `Rules` classifier recognizes selected forms such as `Correction: ...`, `That's incorrect. ...`, `Partially incorrect: ...`, `I disagree...`, `We migrated to ...`, and `I now prefer ...`. Refer to `Rules.Classify` and its tests for exact forms. It does not promise general natural-language feedback understanding.

`State.Apply` handles contribution weights, diminishing implicit returns, observed-session tracking, caps, explicit counters and status changes. `applyFeedbackTx` handles replacement variants, supersession, provenance, event snapshots and pending-job cancellation. `Drain` applies weak implicit evidence only when the target has no recorded feedback and its status permits reinforcement. Defaults and rank formulas are detailed in [architecture](architecture.md#internal-learning-and-correction).

Internal `reverse`/`Replay` support maintenance: reversal appends compensating snapshots and rejects reversal with later substantive evidence; replay reads snapshots without modifying history. There is no public reclassification/history endpoint.

## SDK lifecycle

The HTTP client exposes `Ingest` and `Retrieve`. Its optional `Run` helper performs retrieve → caller-provided LLM callback → ingest. It accepts any LLM provider through that callback and does not ask callers to manage feedback targets or memory receipts.

```go
client := sdk.Client{BaseURL: "http://localhost:8080", Token: token}
response, result, err := client.Run(ctx, sdk.IngestRequest{
    Key: turnID,
    Session: sessionID,
    Prompt: prompt,
    LLMModel: "your-model-name",
}, func(ctx context.Context, prompt, evidence string) (string, error) {
    return yourAgent(ctx, prompt, evidence)
})
```

For retries after generation, retain the generated response and retry `Ingest` with the same payload/key. `Run` invokes the callback again when called again; it is not a durable LLM-execution queue and does not automatically retry failed HTTP requests.

For an embedded Go integration, create a local `embedding.Engine`, call `memory.OpenPostgres`, and use its `Ingest`/`Retrieve` methods with an authorized `Principal`. `OpenPostgres` does not own the provider's resource lifecycle. Start `Postgres.Run(ctx, principals, onError)` in a managed goroutine for delayed implicit acceptance. On shutdown, cancel and wait for that worker, close the PostgreSQL façade, and close the embedding engine. The HTTP executable manages this worker automatically.

## Extending the implementation

- Add conservative equivalence forms in `InferSemantics` and answer aliases in `Canonical`; test differences in negation, qualifiers, entities and context before expanding merges.
- Replace `Store.Classifier` within application composition for a domain-specific classifier. Its result must be structured; session lookup still controls target identity, and low-confidence corrections must remain disputed.
- Implement `EmbeddingProvider` for a different embedded runtime/tokenizer. Return normalized, finite, dimensionally correct vectors and a stable model identity. ONNX-specific metadata verification also binds artifacts/preprocessing at startup.
- Implement the HTTP `Backend` to replace the supplied store lifecycle. Keep authorization, idempotency and transaction semantics equivalent; a matching method signature alone does not provide these guarantees.
- Add schema changes as a new embedded, versioned migration and wire it into the administrative migrator. Do not silently edit applied migrations on existing installations.

Model changes require a new identity and `prepare`. The existing `reembed` CLI copies authorized projections during a write-quiescent upgrade window; consult [architecture](architecture.md#embedding-and-model-lifecycle) before changing models in a live deployment.

## Verification

Run the unit/race checks and static analysis:

```sh
go test -race ./...
go vet ./...
```

To include all database tests, set an administrator URL for a test PostgreSQL/pgvector instance:

```sh
TEST_DATABASE_URL='postgres://postgres:password@localhost:5432/postgres?sslmode=disable' \
go test -race ./internal/store -v
```

The store suite creates and removes an isolated database/role. It covers automatic target selection, correction/confirmation, duplicate suppression, independent/same-session evidence, receipt association, session-only retrieval, concurrent ingestion, authorization, history, model upgrades and atomic rollback after an injected write failure. `make integration` currently selects the older `TestPostgresLifecycle` subset; use the command above for the full store suite.

Set `EMBEDDING_TEST_CONFIG` to a local embedding-only configuration for real offline inference tests. Database and ONNX tests explicitly skip when their required configuration is absent. HTTP boundary tests verify the two consumer routes, rejected internal input controls, retained operations routes and removed management routes. SDK tests check that `Run` sends only the two consumer operations.

Use `cmd/evaluate` with labeled JSONL to evaluate actual internal rules, and run benchmarks as described in [validation](validation.md). Quality-regression samples and small synthetic benchmarks do not establish production accuracy or million-interaction throughput.
