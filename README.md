# Mentalist (Go)

Persistent contextual memory for AI agents, with PostgreSQL/pgvector, local MiniLM ONNX embeddings, immutable interactions and event history, evidence-based reinforcement, corrections and scoped retrieval. The service is independent of any LLM provider.

Go module: `github.com/abhinav054/mentalist`. Import the HTTP SDK as `github.com/abhinav054/mentalist/sdk` or the in-process SDK as `github.com/abhinav054/mentalist/memory`.

## Run locally

Requires Docker Compose, curl, and about 100 MB for model artifacts. Downloads happen during provisioning/image build; inference is offline.

```sh
./scripts/fetch-model.sh models
cp config.example.json config.json
# Edit config.json: replace the API and metrics secrets with independent random secrets.
export POSTGRES_PASSWORD='choose-a-local-database-password'
docker compose up --build -d
```

The included model checksums match the pinned MiniLM export. Compose runs schema migration and model/index preparation before the API. The runtime uses a separate PostgreSQL role. Data survives restarts in the `memory-data` volume. Local database/application ports bind only to loopback; use the deployment guidance before exposing the API.

For native development, install ONNX Runtime 1.22.0, update `embedding.library` and model paths, then:

```sh
export MEMORY_CONFIG=config.json
export ADMIN_DATABASE_URL='postgres://postgres:password@localhost:5432/memory?sslmode=disable'
export DB_RUNTIME_ROLE=memory_app
# Create this NOSUPERUSER NOBYPASSRLS role first, with your own password.
go run ./cmd/mentalist migrate
go run ./cmd/mentalist prepare
export DATABASE_URL='postgres://memory_app:password@localhost:5432/memory?sslmode=disable'
go run ./cmd/mentalist
```

## Two memory APIs

- `POST /v1/memory/ingest` durably saves the bot response, linked to its user prompt by `retrieval_id`, and returns HTTP `202` with `status: queued`. Embeddings, feedback classification, and learning run in the background. Sending the full prompt/response pair is also supported.
- `POST /v1/memory/retrieve` accepts the user prompt, returns related memories, and durably queues the prompt for background recording. Omit `prompt` to retrieve session-supported memories only.

`GET /health`, `GET /ready`, and protected `GET /metrics` remain available on the same listener. Feedback, correction, reinforcement, history, and statistics routes are no longer exposed to consumers.

Ingestion needs a stable idempotency key, session UUID, bot response, and either `retrieval_id` or the original prompt. The LLM model identifier is optional. Identities come from bearer credentials. Use the same session UUID for a chronological conversation; ingest turns in conversation order.

```json
{
  "idempotency_key": "turn-1",
  "session_id": "59fcf1bc-d7bd-4fc0-bdf6-e04a63d2b12a",
  "prompt": "Which cloud provider do we use?",
  "response": "AWS"
}
```

A subsequent ingestion in that session can contain `"prompt": "That's incorrect. We migrated to Azure."` and the corresponding agent response. Mentalist automatically identifies the preceding answer, stores the complete turn once, supersedes the old answer, and prioritizes the correction. Ingesting `"Yes, that's correct."` applies explicit reinforcement. Repeated consistent answers across sessions provide weaker evidence; same-session repetition and memory-influenced responses have reduced weight. Unrelated follow-ups never count as corrections.

## Integrate an agent

Use [`sdk.Client`](sdk/client.go) for HTTP integration or [`memory.OpenPostgres`](memory/memory.go) for in-process use with any `EmbeddingProvider`. [`examples/agent`](examples/agent/main.go) demonstrates ingestion, automatic corrections/confirmations, and retrieval without manually managing feedback.

```go
client := sdk.Client{BaseURL: "http://localhost:8080", Token: token}
memories, err := client.Retrieve(ctx, sdk.RetrieveRequest{
    Key: stableTurnID + ":retrieve", Session: sessionUUID, Prompt: prompt,
})
// Supply memories.Context as untrusted contextual evidence to your LLM.
result, err := client.Ingest(ctx, sdk.IngestRequest{
    Key: stableTurnID, Session: sessionUUID, RetrievalID: memories.ID, Response: response,
})
```

`client.Run` combines retrieval, any LLM callback, and ingestion, automatically passing the retrieval receipt with the bot response. Callers do not manage memory IDs, answer IDs, feedback classifications, semantic intent, or scores. The worker processes queued full turns in session order and records user prompts every five seconds. An acknowledgment confirms durable storage; learned memory becomes searchable after processing. Failed processing is retried; in-process users must start `Postgres.Run`. Context is escaped, budgeted, and treated as historical evidence. Raw interactions and incorrect responses remain stored after supersession.

## API and operations

The [OpenAPI specification](docs/openapi.json) documents the two memory operations and operational endpoints. [`config.example.json`](config.example.json), [configuration](docs/configuration.md), [architecture](docs/architecture.md), [implementation guide](docs/implementation.md), [Docker Compose](compose.yaml), and [Kubernetes manifests](deploy/kubernetes) describe deployment. Kubernetes expects externally provisioned model storage, configuration secrets, a pgvector database and separate migration credentials; run the migration job before the prepare job, then deploy.

Existing installations must run `go run ./cmd/mentalist migrate` with the administration environment before starting this version. Migration 4 adds durable full-turn ingestion and processing jobs; migration 3 adds the immutable user-prompt ledger for background recording; migration 2 adds retrieval-to-turn correlation and deterministic session ordering. These migrations preserve existing history. The old `/interactions`, `/feedback`, `/correct`, `/reinforce`, and inspection routes are removed; clients should use `Ingest` and `Retrieve`.

## Verify

```sh
go test -race ./...
go vet ./...
# Administrator URL: test creates and removes its own database and role.
TEST_DATABASE_URL='postgres://postgres:password@localhost:5432/postgres?sslmode=disable' make integration
# File contains only the embedding object, with absolute local artifact paths.
EMBEDDING_TEST_CONFIG=/path/to/embedding.json make offline-test
make bench
```

Tests cover duplicate keys, concurrent reinforcement, feedback windows, delayed corrections, supersession/history, tenant/user isolation, scope and constraint separation, reversal, restart persistence, immutable storage, tokenization and real local inference. Real ONNX/database tests explicitly skip when their required environment is absent. [Validation and benchmarking](docs/validation.md) explains measurements and limitations; production capacity must be validated on your workload.

Primary implementation references: [pgvector](https://github.com/pgvector/pgvector), [ONNX Go bindings](https://github.com/yalue/onnxruntime_go/tree/v1.22.0), [MiniLM export](https://huggingface.co/Xenova/all-MiniLM-L6-v2), [PostgreSQL row security](https://www.postgresql.org/docs/17/ddl-rowsecurity.html).
