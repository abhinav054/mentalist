# Mentalist architecture

Mentalist is a persistent memory layer for agents. It accepts completed prompt/response turns, derives learning signals from their session history, and retrieves contextual evidence for future LLM calls. The LLM remains in the integrating application; Mentalist never calls an LLM to generate the final response.

This document describes the current implementation. See [implementation](implementation.md) for source-level flows and integration examples, [configuration](configuration.md) for settings, [OpenAPI](openapi.json) for wire contracts, and [validation](validation.md) for measured results and capacity limits.

## System boundary

There are two consumer memory operations. Operational endpoints remain on the same HTTP listener.

| Endpoint | Responsibility |
|---|---|
| `POST /v1/memory/ingest` | Persist a completed turn and process learning internally |
| `POST /v1/memory/retrieve` | Retrieve prompt-related memories or session-supported memories, plus recent session examples |
| `GET /health` | Process liveness |
| `GET /ready` | Database and embedding-provider readiness |
| `GET /metrics` | Prometheus exposition, protected by a separate operations token |

There are no public feedback, correction, reinforcement, inspection, statistics, or deletion routes. Consumers do not supply target answer IDs, confidence adjustments, semantic annotations, or retrieval receipts. Their identity comes from server-configured bearer credentials.

```mermaid
flowchart LR
    Agent[Agent application and its LLM] -->|Completed turns| Ingest[Ingestion API]
    Agent -->|Current prompt or session| Retrieve[Retrieval API]
    Retrieve -->|Evidence and examples| Agent
    Ingest --> Store[Transactional memory store]
    Retrieve --> Store
    Store --> Embed[In-process ONNX embedding engine]
    Store --> Rules[Semantic and feedback rules]
    Store --> Score[Evidence scoring and ranking]
    Store --> DB[(PostgreSQL and pgvector)]
    Worker[Internal feedback-window worker] --> Store
    DB -->|Due outbox jobs| Worker
```

The Go HTTP SDK wraps the two operations. An in-process SDK exposes the same lifecycle without HTTP. Storage logic, scoring, classification, inference, and transport live in separate packages; the supplied storage implementation uses PostgreSQL transactions directly.

## Memory model

Raw history and current retrieval state have different lifecycles.

| Data | Purpose | Lifecycle |
|---|---|---|
| Sessions | Tenant/user/agent and conversation identity | Persistent session metadata |
| Interactions | Actual prompts, actual responses, embeddings, tools, context, provenance | Immutable |
| Groups | Representative prompt, scope, model identity, semantic key, counts | Mutable projection |
| Answers | Representative answer, embedding, evidence totals, confidence, status, lineage | Mutable projection with ledger snapshots |
| Group/answer evidence links | Associate historical turns with groups and variants | Immutable |
| Feedback | Inferred acceptance, corrections, and implicit feedback | Immutable |
| Events | Reasons and full before/after answer-state snapshots | Immutable |
| Retrieval logs | Authorized results and internal prompt correlation | Immutable |
| Outbox | Deferred implicit-acceptance jobs | Mutable processing state |
| Embedding models | Artifact/preprocessing identity and dimensions | Administrative catalogue; registered identities are immutable through `prepare` |

PostgreSQL triggers reject updates and deletes on immutable records during normal operation. Corrections supersede or dispute answer projections while retaining original interactions and evidence. A deferred foreign key protects supersession lineage.

Internal `Replay` reads the latest answer-state snapshot at or before an event timestamp. It provides point-in-time answer-state inspection; it does not rebuild every table or replace database backup/PITR recovery. Temporal `valid_from`/`valid_until` metadata is distinct from event recording time.

## Ingestion lifecycle

An ingestion contains a session UUID, stable idempotency key, prompt, and corresponding agent response. Model name, conversation ID, scope, contextual metadata, and tool records are optional. The default model label is `unspecified`; the default write scope is the authenticated user.

```mermaid
sequenceDiagram
    participant A as Agent
    participant M as Memory store
    participant E as Local embedding engine
    participant D as PostgreSQL
    A->>M: Ingest completed turn
    M->>E: Embed prompt and response
    M->>D: Begin, apply identity claims, lock key and session
    M->>D: Check duplicate and validate session ownership
    M->>D: Find matching retrieval and preceding eligible turn
    M->>M: Classify the user prompt as feedback
    M->>D: Store actual prompt and response once
    alt Recognized feedback with a session target
        M->>D: Apply confirmation, dispute, or correction
        M->>D: Associate feedback turn with the resulting answer
    else Ordinary interaction
        M->>D: Match/create group and answer variant
        M->>D: Apply weak consistency evidence and enqueue feedback window
    end
    M->>D: Commit raw history, projections, evidence, and events atomically
    M-->>A: Interaction ID and stored status
```

Automatic feedback targets the latest eligible preceding interaction in the same authorized session and current model projection. Both ordinary generated turns and prior feedback turns can supply the target. A confirmation immediately after a correction therefore reinforces the replacement answer.

Classification uses the user prompt, never the agent response as explicit user evidence. A correction's replacement text comes from that prompt; the actual agent response remains unchanged in raw history. Feedback acknowledgments are associated with the original topic instead of creating answer variants such as “Thanks for confirming.”

Unknown or unrelated follow-ups continue through ordinary ingestion without downgrading the previous answer. With no eligible session target, a correction-shaped prompt cannot modify an unrelated session's memory. Callers must ingest turns in conversation order; server-side locking serializes processing but cannot infer the intended order of concurrently submitted or delayed client turns.

## Semantic grouping and answer identity

Vector similarity supplies relevance, not a proof that two prompts mean the same thing. Group identity also requires matching scope, scope key, embedding model, and a fixed-size semantic key.

Automatic ingestion uses literal prompt identity and context for every domain. Normalization applies Unicode NFC and removes surrounding whitespace; case, punctuation, internal whitespace, negation and temporal wording remain significant. Embeddings still find related memories during retrieval, but similarity alone does not prove equivalence for reinforcement. Trusted internal callers may supply explicit intent, entities and constraints through `Request.Semantics`. Context is included as its supplied JSON text, so differently serialized or changing context can separate otherwise equivalent prompts.

The group match must also meet `MatchSimilarity` (default `0.80`). A conflicting existing key and low cosine similarity produces an error rather than an automatic merge. Literal grouping works across domains without adding language forms. Broader semantic equivalence requires a separately validated internal policy and labeled evaluation; the default does not infer intents or entities.

Answer matching requires equality under the same domain-neutral normalization. No provider aliases or sentence prefixes are removed. The initial exact-text query uses `AnswerSimilarity`; a bounded fallback scan validates normalized equality in Go. Paraphrases and temporal updates remain separate variants. A correction stores the full replacement text and updates the prior answer lifecycle through feedback handling.

Generated text conflicting with an active user-corrected variant is marked disputed. Previously superseded text is associated with its historical variant and does not become active again merely through repetition.

## Internal learning and correction

Each answer maintains positive and negative evidence separately:

```text
confidence = (alpha + positive) / (alpha + beta + positive + negative)
reinforcement = positive
```

Defaults are `alpha = beta = 1`.

| Evidence | Default contribution |
|---|---:|
| Implicit acceptance after its feedback window | `+0.25 / (1 + prior implicit count)` |
| Consistent generated answer in an unobserved session | `+0.50` |
| Consistent generated answer in an already observed session | `+0.10` |
| Explicit user confirmation | `+2.00` |
| User-provided supporting evidence | `+3.00` |
| Partial correction or disputed/low-confidence correction | `−2.00` |
| Complete correction | `−5.00` |
| Confirmed contradiction | `−8.00` |
| Retrieval | `0.00` |

These are configurable engine capabilities. The default rules recognize selected confirmation, correction, disagreement, migration, preference-update, and clarification wording; they do not automatically detect every supported evidence type.

Positive evidence is capped per session and per answer's resettable time window: defaults are 3 per session and 10 per 24-hour window. The time window resets on an evidence application after its duration; it is not a continuously sliding window. Positive evidence associated with a memory-influenced target receives a further `0.1` multiplier. Generated consistency and implicit acceptance alone leave the answer provisional.

| Status | Meaning in the current engine |
|---|---|
| `provisional` | Initial or generated-only evidence |
| `active` | Explicit acceptance or a user-supplied replacement |
| `reinforced` | Repeated explicit positive evidence |
| `disputed` | Ambiguity, partial correction, disagreement, or conflict with known corrections |
| `downgraded` | Sufficient correction without a complete replacement |
| `superseded` | A replacement answer is linked |

High-confidence complete corrections override status immediately, regardless of accumulated positive evidence. Replacement evidence bypasses ordinary positive caps so the system can adopt a correction immediately. Partial corrections retain the original text plus correction fragments and uncertainty. Inferred real-world/preference changes can mark temporal validity at processing time; the consumer API does not accept backdated or scheduled corrections.

The default classifier is deterministic and conservative. It cannot reliably resolve an ambiguous reference to an older turn, an unrecognized correction phrase, or the truth of an authorized user's assertion. Internal classifier replacement and maintenance reclassification exist, but neither is an extra consumer API.

## Deferred acceptance and recovery

Full-turn ingestion commits an immutable submitted copy and a processing job before returning HTTP `202 Accepted` with `status: queued`. The worker processes each session's turns in submission order, preserving feedback targeting. Failed jobs remain pending and block later turns only in that session; committed projections are detected on retry to prevent duplicate inference and evidence. Raw session examples are available before learned memory indexing completes. Pending turns block implicit acceptance for that session.

Retrieval accepts user prompts and commits their recording payload with the memory receipt. The worker copies queued prompts into the immutable `memory_user_prompts` ledger in batches of 100 per principal. A bot response can reference that receipt without resending the prompt; resolution uses the receipt directly and does not wait for the worker. Prompt-only records never become answer memories. This queue survives request cancellation and process restarts.

Ordinary turns enqueue a durable job with `available_at = ingestion time + FeedbackWindow` (default 30 minutes). The service starts a worker automatically. It polls every five seconds and drains up to 50 due jobs per authorized session per pass.

A drain acquires group locks in sorted order, claims pending jobs with `FOR UPDATE SKIP LOCKED`, checks prior feedback, and commits evidence, event snapshots, and completion together. Explicit feedback cancels pending acceptance for its target. A delayed correction removes an implicit contribution already recorded for that target interaction.

Failed transactions leave jobs eligible for a later poll; there is no separate exponential-backoff or dead-letter scheduler. Replicas may process the outbox concurrently. Configured principals must remain authorized to drain their pending jobs. In-process SDK users start the blocking `Postgres.Run` worker in a managed goroutine and stop it before closing the pool.

## Retrieval lifecycle

With a prompt, retrieval embeds the query, searches model-specific HNSW group candidates, applies authorization and minimum similarity, loads current answer variants, and ranks them. Without a prompt, it selects answers supported by interactions in the requested session; their semantic-similarity score is zero and contextual relevance is one.

The default composite rank is:

```text
0.45 × semantic similarity
+ 0.25 × confidence
+ 0.15 × positive / (positive + 5)
+ 0.10 × contextual relevance
+ 0.05 × freshness
− correction penalty
```

Freshness uses exponential decay with a 30-day half-life. Disputed answers incur a penalty. Current consumer retrieval excludes superseded/downgraded answers and returns uncertainty when confidence is low, an answer is disputed, or multiple current variants for a group appear in the returned set. It does not perform a general logical contradiction proof.

Group locks and refreshed answer rows prevent returning a pre-lock candidate that has since been superseded. Retrieval also loads up to three recent raw session turns, orders the retained examples chronologically, and constructs escaped JSON evidence under a conservative byte-based token budget. Ranking happens before packing; oversized entries are skipped rather than truncated. Examples share the remaining budget and may be omitted.

The result includes ranked matches with representative prompts and score breakdowns, session examples, a retrieval ID, and an LLM context string. Examples are raw chronological history and may contain formerly incorrect responses. The integrating agent must distinguish them from ranked current evidence and treat every retrieved string as untrusted data.

Retrieval records a durable receipt and zero-weight retrieval events. The next ingestion automatically correlates the latest matching-prompt or session-only receipt created after the preceding stored turn. It records returned memory IDs and a memory-influence flag, including influence from session examples. This is conservative provenance inference, not proof of what an external LLM used.

## Isolation and transaction boundaries

Bearer tokens map to tenant/user/agent identities and explicit project/workspace/organization grants. PostgreSQL transactions receive those claims through transaction-local settings, preventing pooled connections from carrying one request's identity into another.

RLS protects tenant-bearing memory tables. Private interactions and sessions additionally require their user/agent identity; shared group/answer visibility follows exact scope grants. Session scope also checks session ownership, so knowing a UUID does not grant access. Sharing a representative answer does not grant access to another user's raw interactions or session examples. The global embedding-model catalogue contains administrative model metadata.

The runtime rejects superuser and `BYPASSRLS` credentials. Administrative migration/preparation and compliance erasure use separate credentials. Deployment must also keep the runtime role out of privileged owner-role memberships.

Advisory locks serialize idempotency keys, sessions, and semantic groups. Row locks protect answer projection updates. Unique constraints defend against duplicate commits across processes. Identical successful requests replay their stored result; changed payloads using an existing visible key return a conflict. Ingestion failures roll back raw turns and inferred feedback together.

## Embedding and model lifecycle

One process loads one local ONNX encoder through ONNX Runtime 1.22 bindings. WordPiece preprocessing supplies int64 token IDs, masks, and optional token-type IDs. Float32 output is either already pooled or mean-pooled over unmasked tokens, then L2 normalized. The engine validates artifacts/checksums and rejects unsupported output shapes, invalid dimensions, and zero/non-finite vectors.

A configurable semaphore and batch size bound concurrent tensor allocations. The LRU stores normalized vectors under hashed input keys. CPU is the default; CUDA requires compatible libraries and explicit configuration. Provisioning can download artifacts, but startup/inference do not use an embedding API or model server.

Model catalogue entries and provider validation bind a model version to artifact checksums, dimensions, and preprocessing. `prepare` creates a partial HNSW expression index for that version; distance queries use the matching version and dimension cast. Incompatible versions are never directly compared.

`reembed` creates new-version group/answer projections and retains original interaction embeddings. It is restartable and processes accessible sessions as well as other authorized scopes. Perform it during a write-quiescent maintenance window after draining feedback; copied evidence is a point-in-time transfer, not a live synchronization between versions.

## Operational boundaries

Structured logs omit prompts, responses, tokens, and request bodies. Optional OTLP tracing exports sampled operation spans. Protected metrics expose process/operation counters, authorized persistent statistics, and optional quality measurements from labeled evaluation reports. Classifier confidence is not measured accuracy.

TLS termination, rate limiting, database TLS/storage encryption, backups/PITR, VACUUM/ANALYZE, large-index maintenance, and workload-specific partitioning belong to deployment operations. HNSW filtering/recall and million-interaction capacity require representative benchmarks; no such capacity SLA is established by the repository's functional tests.

Normal learning never erases history. The separately built compliance tool can erase an entire tenant using separate superuser credentials and an external approval reference. Quiesce writers and remove access first. Its transaction does not erase external exports or backups; those require the deployment's retention process.
