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

The response is HTTP `202 Accepted`; the UUID remains the same through background processing:

```json
{"interaction_id":"9a8c5176-b09c-42dd-b53b-c01d3d647a68","status":"queued"}
```

Required data is a session UUID, nonempty bot response, an idempotency key, and either the original `prompt` or the `retrieval_id` returned when that user message was retrieved. With `retrieval_id`, the prompt is resolved from the authorized session receipt before learning, even if the background prompt recorder has not yet run. A supplied prompt must match the receipt. Optional fields are `conversation_id`, `llm_model`, `context`, `tool_calls`, `scope`, and `scope_key`. Omitted model labels become `unspecified`; omitted scope becomes user scope. Session conversation metadata must remain consistent when explicitly supplied.

The foreground path is `Store.Ingest` → `enqueueTurn`. It validates identity, session ownership, scope and receipt association, then commits the submitted request, resolved full-turn payload, and processing job together. No embedding or feedback classifier runs before the acknowledgment. Identical retries return the same submission ID; a changed payload with the same key returns a conflict. Retrieval attribution is frozen at submission time so later receipts cannot be attached accidentally.

The worker calls `DrainIngest` in batches of up to 50 turns per session, ordered by submission sequence. A session-specific worker lock prevents replicas from processing the same conversation concurrently. It then runs the existing `record(..., automatic=true)` pipeline: embeddings, feedback classification, group/answer matching, evidence, state updates and feedback-window jobs. Each turn has a one-minute processing timeout. Inference failures retain the job and increment its attempt counter; later turns in that session wait for the failed turn to succeed. Other sessions remain eligible. An already committed interaction is recognized on retry without repeating inference or evidence changes.

The acknowledgment means the raw turn is durable, not that its learned memory is already searchable. Recent session examples can include queued raw turns immediately, without duplicating their later processed interactions. Pending turns block implicit-acceptance processing in that session, so a queued correction is not treated as silence. Background processing starts on the worker's five-second poll; in-process integrations must run `Postgres.Run`. Migration 4 adds the immutable `memory_ingest_turns` ledger and the retryable `memory_ingest_jobs` queue.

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
| `retrieval_id` | Receipt identifier to link a later bot response without resending the prompt; `sdk.Client.Run` passes it automatically |
| `task_id` | Session-local task detected from the request and recent retrieval task prompts |
| `already_attached` | Answer IDs and original retrieval receipt IDs for memories already supplied to this task |
| `status` | `memory_already_attached` when all selected memories have already been supplied |

`RetrieveMemories` converts the DTO and calls `Store.Retrieve`. That method checks idempotency/session ownership, runs either a model-specific HNSW query or a session-supported answer query, refreshes rows under group/answer locks, ranks variants, and packs complete entries into the context budget. Ranked memories are packed first; examples use the remaining space. It then commits a receipt and retrieval events with zero positive evidence.

Retrieval uses task detection to avoid attaching unchanged memories repeatedly within the same session and task. If all selected memories were already delivered, `matches` and `session_examples` are empty and `memory_context` is `Memory already attached.` Mixed results contain only new memory content plus references to earlier attachments. A new session or detected new task receives content again. Changes to answer text, correction fragments, dispute/supersession status, or validity also permit delivery again; retrieval counters and ordinary reinforcement do not. Only entries that fitted an earlier response's context budget count as attached. Repeated attachments do not increment answer retrieval counters. Their receipt references still attribute subsequent ingestion to memory usage.

Each nonempty retrieval prompt and its context are committed as a durable job in the receipt. The background worker copies up to 100 queued prompts per principal every five seconds into `memory_user_prompts`, an immutable, RLS-protected ledger keyed by receipt ID (migration 3). Retries do not create duplicate prompt records, and worker failures leave receipts available for retry. Session-only retrieval does not invent a user message. Prompt recording does not require a bot response and does not create an answer memory. Bot-response ingestion reads directly from the receipt to avoid racing the background write.

Task routing metadata is stored in retrieval receipts. Existing receipts remain readable; task tracking begins with receipts created by this version. Task selection considers the 12 most recently retrieved tasks; attachment history within a selected task is not truncated. Integrations should keep the earlier task conversation available to the LLM when receiving an already-attached response.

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

The replacement retains the user's full correction phrase, including migration wording. Normalization does not strip temporal prefixes or resolve aliases. The replacement is derived from the correction rather than the acknowledgment response.

The default `Rules` classifier recognizes explicit feedback wording and implements the optional `ConversationClassifier` interface. Automatic ingestion supplies up to 12 recent turns from the authorized session, including each answer group's representative task prompt. Task detection uses explicit topic switches, shared task terms, and references to earlier output; it can target an older task when the message names it clearly. Task continuity is separate from answer correctness and does not merge semantic memory groups.

For example, after “Build a signup handler,” “Also add rate limiting to the signup handler” is neutral additional work. “You missed input validation in the signup handler; add it” is a partial correction: the answer is disputed, the user instruction is retained as a correction fragment, and pending implicit acceptance is canceled. The instruction and the new generated response are never promoted to a user-verified replacement answer. Task relation, confidence, and reason are retained in the feedback payload. Ambiguous task references remain uncertain; these English rules do not provide general semantic task understanding.

Existing `Classifier` implementations remain supported and target the immediately preceding turn. A `ConversationClassifier` may select a target only from the supplied session history; the store validates the interaction/answer pair. Refer to `Rules.ClassifyConversation`, `DetectTask`, and their tests for the supported forms.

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

For an embedded Go integration, create a local `embedding.Engine`, call `memory.OpenPostgres`, and use its `Ingest`/`Retrieve` methods with an authorized `Principal`. `OpenPostgres` does not own the provider's resource lifecycle. Start `Postgres.Run(ctx, principals, onError)` in a managed goroutine for full-turn processing, queued user-prompt recording, and delayed implicit acceptance. On shutdown, cancel and wait for that worker, close the PostgreSQL façade, and close the embedding engine. The HTTP executable manages this worker automatically.

## Extending the implementation

- Keep `Canonical` domain-neutral: Unicode NFC and surrounding whitespace only. Automatic ingestion uses literal identity; trusted internal integrations may supply validated `Request.Semantics` for prompt equivalence. Any future alias policy must remain separate from prompt identity and preserve negation, qualifiers, case, punctuation and temporal changes.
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

### Normalization compatibility

This version removes the earlier cloud-specific prompt and answer equivalence rules. Existing evidence and stored answers are retained. Previously merged groups are not automatically split, and new literal prompt keys may create separate groups from historical inferred-intent keys. Historical retrieval receipt fingerprints are not rewritten. Deploy this change between completed sessions to avoid correlating a pending receipt using the previous normalization rules. Re-ingest source turns into a fresh store if historical groups must also use the new policy; do not rewrite immutable evidence in place.
