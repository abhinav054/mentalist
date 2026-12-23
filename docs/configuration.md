# Configuration

Copy `config.example.json` to `config.json`. The sample pins the checksums of the MiniLM export provisioned by `scripts/fetch-model.sh`. Replace both bearer secrets before use. Keep the file in a secret store; it contains credentials. `MEMORY_CONFIG` selects the path. Restart to rotate credentials/configuration.

Environment variables:

| Variable | Purpose |
|---|---|
| `DATABASE_URL` | Runtime PostgreSQL URL; role must be NOSUPERUSER NOBYPASSRLS |
| `ADMIN_DATABASE_URL` | Schema migration/model-index preparation only |
| `DB_RUNTIME_ROLE` | Existing runtime role to grant required table/sequence access |
| `OLD_MODEL_VERSION` | Source version for the restartable `reembed` CLI job |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | Optional OTLP HTTP trace collector URL |
| `OTEL_EXPORTER_OTLP_HEADERS` | Optional collector authorization headers |
| `OTEL_EXPORTER_OTLP_INSECURE` | Use HTTP for local collectors when explicitly needed |
| `QUALITY_REPORT` | Optional local JSON report from labeled `cmd/evaluate` runs |
| `COMPLIANCE_DATABASE_URL` | Separate compliance erasure credential; never set on the service |
| `TEST_DATABASE_URL` | Integration test administrator URL; tests create/drop an isolated database/role |
| `EMBEDDING_TEST_CONFIG` | Standalone embedding config JSON for real offline inference tests/benchmarks |

Use PostgreSQL 17 with pgvector >=0.8.0. Production URLs should use `sslmode=verify-full` and the proper CA/hostname. Run `migrate` then `prepare` before starting the service. The migration takes an advisory lock and records schema versions 1 and 2. Prepare verifies model/vocabulary checksums, registers an immutable model ID and installs a per-model HNSW cosine index. Use a new version ID when changing artifacts, tokenization or pooling. Index names use a stable digest of the model identity.

Embedding configuration:

| JSON key | Meaning |
|---|---|
| `library` | Absolute ONNX Runtime shared library path; bindings use runtime 1.22 C API |
| `model`, `vocabulary` | Local ONNX and BERT WordPiece vocab paths |
| `model_sha256`, `vocabulary_sha256` | Required full artifact checksums |
| `version` | Immutable model identity, including tokenizer/pooling configuration |
| `dimensions` | Output dimensions, 1–2000; MiniLM is 384 |
| `max_tokens` | 2–512 including CLS/SEP; MiniLM sample uses 256 |
| `workers`, `batch_size` | Concurrent inference limit (1–64) and batch bound (1–128) |
| `cache_size` | Maximum cached vectors; 0 disables caching; hashed text keys |
| `output` | ONNX float32 output name, sample `last_hidden_state` |
| `token_types` | Whether the encoder takes `token_type_ids` |
| `cuda`, `cuda_options` | Optional CUDA execution provider and string options; requires GPU runtime |

The CPU Docker image is linux/amd64. Other architectures need the matching runtime artifact, checksum, and image build. ONNX is loaded in-process; no model server or Python runtime is involved. The vocabulary must correspond to the uncased BERT WordPiece preprocessing implemented here. Tokenizer families such as SentencePiece/byte-BPE require another `EmbeddingProvider`; changing a model filename alone is insufficient.

The optional `scoring` object partially overrides Go `memory.Config` fields. Durations are integer nanoseconds. For example:

```json
{"scoring":{"Alpha":1,"Beta":1,"MinSimilarity":0.65,"MatchSimilarity":0.8,"AnswerSimilarity":0.93,"FeedbackWindow":1800000000000,"SessionCap":3,"WindowCap":10,"Window":86400000000000,"EFSearch":100,"Candidates":100}}
```

Defaults: implicit +0.25 with diminishing returns; independent generated consistency +0.50; explicit acceptance +2; supporting evidence +3; partial correction −2; complete correction −5; contradiction −8. Retrieval adds no evidence. Confidence follows `(Alpha + positive)/(Alpha + Beta + positive + negative)`. `ClassificationMin` is 0.9. `RankWeights` is `[0.45,0.25,0.15,0.10,0.05]`; weights must be nonnegative and sum to 1. `FreshnessHalfLife` defaults to 30 days. Per-session caps are lifetime per answer; the time-window cap resets after `Window`. A correction's replacement evidence is intentionally allowed to bypass ordinary positive caps so a stale answer can be overridden immediately.

Tokens map to a `tenant`, `user`, `agent`, and optional `grants` object. Example shared access:

```json
{"grants":{"project":["project-1"],"workspace":["workspace-1"],"organization":["shared-engineering"]}}
```

Private user/agent/session scope keys are derived from the principal/session, never from these shared grants. Default writes are user-scoped. Explicit scope writes require `scope` and matching `scope_key`. Organization memory is never enabled implicitly by a tenant ID.

All mutations require an idempotency key, either `Idempotency-Key` header or `idempotency_key` body. Keys must identify an identical request across retries. Use globally unique keys within a tenant and distinct keys for retrieval and ingestion. Request identities come from bearer credentials, not JSON fields.

Consumers do not send feedback classifications, corrected-answer fields, target IDs, retrieval receipts, semantic annotations, or score changes. User confirmations/corrections are ordinary ingested prompts paired with the actual agent response. Low-confidence inferred corrections and disagreement mark the previous answer disputed; partial corrections retain the original answer and corrected fragments. Automatic association uses the preceding eligible turn in the same session, so ingestion must preserve conversation order.

The main listener exposes only the two memory APIs plus `GET /health`, `GET /ready`, and protected `GET /metrics`. There are no public feedback, correction, reinforcement, history or statistics operations. For existing databases, run `mentalist migrate` before upgrading: migration 2 adds immutable receipt correlation, memory-influence provenance, and session-order indexes. Existing raw data is retained.
