// Package memory exports the in-process PostgreSQL memory SDK and replaceable provider contracts.
package memory

import (
	"context"
	core "github.com/abhinav054/mentalist/internal/memory"
	"github.com/abhinav054/mentalist/internal/store"
)

type Principal = core.Principal
type Request = core.Request
type Feedback = core.Feedback
type Retrieval = core.Retrieval
type Answer = core.Answer
type State = core.State
type Config = core.Config
type Semantics = core.Semantics
type EmbeddingProvider = core.EmbeddingProvider
type Classifier = core.Classifier
type Rules = core.Rules
type Postgres = store.Store

var DefaultConfig = core.DefaultConfig
var ErrForbidden = core.ErrForbidden
var ErrNotFound = core.ErrNotFound
var ErrConflict = core.ErrConflict

func OpenPostgres(ctx context.Context, url string, provider EmbeddingProvider, config Config) (*Postgres, error) {
	return store.New(ctx, url, provider, config)
}
