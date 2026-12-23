// Package memory exposes the same ingestion/retrieval lifecycle for in-process integrations.
package memory

import (
	"context"
	core "github.com/abhinav054/mentalist/internal/memory"
	"github.com/abhinav054/mentalist/internal/store"
)

type Principal = core.Principal
type IngestRequest = core.IngestRequest
type RetrieveRequest = core.RetrieveRequest
type IngestResult = core.IngestResult
type Retrieval = core.Retrieval
type Config = core.Config
type Semantics = core.Semantics
type EmbeddingProvider = core.EmbeddingProvider
type Classifier = core.Classifier
type Rules = core.Rules

var DefaultConfig = core.DefaultConfig
var ErrForbidden = core.ErrForbidden
var ErrNotFound = core.ErrNotFound
var ErrConflict = core.ErrConflict

type Postgres struct{ store *store.Store }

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

// Run starts internal delayed-feedback processing for the authorized principals until cancellation.
func (p *Postgres) Run(ctx context.Context, principals []Principal, onError func(error)) {
	p.store.Worker(ctx, principals, onError)
}
func (p *Postgres) Close() { p.store.Pool.Close() }
