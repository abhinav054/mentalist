// Package memory exposes the same ingestion/retrieval lifecycle for in-process integrations.
package memory

import (
	"context"
	core "github.com/abhinav054/mentalist/internal/memory"
	"github.com/abhinav054/mentalist/internal/store"
)

// Principal is the trusted identity and shared-scope authorization for an in-process call.
type Principal = core.Principal

// IngestRequest contains a completed prompt/response turn for automatic learning.
type IngestRequest = core.IngestRequest

// RetrieveRequest selects prompt-related or session-only memories.
type RetrieveRequest = core.RetrieveRequest

// IngestResult acknowledges an atomically stored immutable interaction.
type IngestResult = core.IngestResult

// Retrieval contains ranked evidence, session examples, and packed context.
type Retrieval = core.Retrieval

// Config controls evidence weights, feedback timing, search thresholds, and ranking.
type Config = core.Config

// Semantics describes internal intent, entities, constraints, and grouping context.
type Semantics = core.Semantics

// EmbeddingProvider supplies normalized vectors under an immutable model identity.
type EmbeddingProvider = core.EmbeddingProvider

// Classifier describes the structured user-feedback classification contract.
type Classifier = core.Classifier

// Rules implements conservative deterministic feedback classification.
type Rules = core.Rules

var DefaultConfig = core.DefaultConfig
var ErrForbidden = core.ErrForbidden
var ErrNotFound = core.ErrNotFound
var ErrConflict = core.ErrConflict

// Postgres exposes ingestion, retrieval, and worker lifecycle over the internal PostgreSQL store.
type Postgres struct {
	// store owns the PostgreSQL pool and transactional learning implementation.
	store *store.Store
}

func OpenPostgres(ctx context.Context, url string, provider EmbeddingProvider, config Config) (*Postgres, error) {
	db, err := store.New(ctx, url, provider, config)
	if err != nil {
		return nil, err
	}
	return &Postgres{db}, nil
}
func (p *Postgres) Ingest(ctx context.Context, principal Principal, input IngestRequest) (IngestResult, error) {
	return p.store.Ingest(ctx, principal, input)
}
func (p *Postgres) Retrieve(ctx context.Context, principal Principal, input RetrieveRequest) (Retrieval, error) {
	return p.store.RetrieveMemories(ctx, principal, input)
}

// Run processes queued turns, records user prompts, and applies delayed feedback until cancellation.
func (p *Postgres) Run(ctx context.Context, principals []Principal, onError func(error)) {
	p.store.Worker(ctx, principals, onError)
}
func (p *Postgres) Close() { p.store.Pool.Close() }
