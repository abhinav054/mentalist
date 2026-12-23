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

## Integrate an agent

Use [`sdk.Client`](sdk/client.go) for HTTP integration or [`memory.OpenPostgres`](memory/memory.go) for in-process use with any `EmbeddingProvider`. [`examples/agent`](examples/agent/main.go) demonstrates retrieval, LLM invocation, recording and a user correction.

```go
client := sdk.Client{BaseURL: "http://localhost:8080", Token: token}
response, ids, err := client.Run(ctx, sdk.Request{
    Key: stableTurnID, Session: sessionUUID, Conversation: conversationID,
    Prompt: prompt, LLMModel: "your-model-id",
    Semantics: sdk.Semantics{Intent: "cloud-provider",
        Entities: map[string]string{"project": "billing"}},
}, yourLLMFunction) // func(context.Context, prompt, memoryContext string) (string, error)
```

Pass the returned memory context as untrusted evidence. `Run` records the retrieval receipt so memory-influenced responses receive weaker reinforcement. Submit subsequent feedback with the returned interaction/answer IDs; `sdk.Next` processes explicitly targeted feedback before retrieving context for the next prompt. Raw interactions and incorrect responses remain available after supersession.

Structured intent/entities/constraints must come from trusted application logic. Without structured intent, automatic grouping intentionally requires conservative text equality. Canonical answer aliases merge safely; arbitrary paraphrases remain separate variants. Classifier and embedding interfaces allow domain-specific replacements. See [architecture](docs/architecture.md) for safety boundaries and model-upgrade behavior.

## API and operations

The [OpenAPI specification](docs/openapi.json) covers all requested mutation, inspection, statistics, health, readiness and metrics endpoints. No normal deletion API exists. [`config.example.json`](config.example.json), [configuration](docs/configuration.md), [Docker Compose](compose.yaml), and [Kubernetes manifests](deploy/kubernetes) describe deployment. The Kubernetes deployment expects externally provisioned model storage, configuration secrets, a pgvector database and separate migration credentials; run the migration job before the prepare job, then deploy.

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
