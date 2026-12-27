package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/abhinav054/mentalist/internal/embedding"
	"github.com/abhinav054/mentalist/internal/httpapi"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/abhinav054/mentalist/internal/store"
	"github.com/abhinav054/mentalist/internal/telemetry"
	"github.com/abhinav054/mentalist/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// config is the executable's startup configuration loaded from MEMORY_CONFIG.
type config struct {
	// Address is the HTTP listen address, defaulting to :8080.
	Address string `json:"address"`
	// Embedding configures local model artifacts, preprocessing, and inference resources.
	Embedding embedding.Config `json:"embedding"`
	// Scoring overrides the default evidence and retrieval settings.
	Scoring m.Config `json:"scoring"`
	// Tokens maps configured bearer secrets to authorized tenant/user/agent principals.
	Tokens map[string]m.Principal `json:"tokens"`
	// MetricsToken protects operational metrics independently of consumer bearer tokens.
	MetricsToken string `json:"metrics_token"`
}

func load() (config, error) {
	c := config{Address: ":8080", Scoring: m.DefaultConfig()}
	path := os.Getenv("MEMORY_CONFIG")
	if path == "" {
		path = "config.json"
	}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err = d.Decode(&c); err != nil {
		return c, err
	}
	if c.MetricsToken == "" {
		return c, errors.New("metrics_token required")
	}
	if len(c.Tokens) == 0 {
		return c, errors.New("at least one bearer token required")
	}
	for token, p := range c.Tokens {
		if len(token) < 32 || p.Tenant == "" || p.User == "" || p.Agent == "" {
			return c, errors.New("tokens must contain 32+ characters and complete principal identities")
		}
	}
	return c, c.Scoring.Validate()
}
func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("startup failed", "error", err)
		os.Exit(1)
	}
}
func run(logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	c, err := load()
	if err != nil {
		return err
	}
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	if command == "migrate" || command == "prepare" {
		return admin(ctx, command, c)
	}
	shutdownTracing, err := telemetry.Init(ctx)
	if err != nil {
		return err
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownTracing(shutdown)
	}()
	engine, err := embedding.New(c.Embedding)
	if err != nil {
		return err
	}
	defer engine.Close()
	db, err := store.New(ctx, os.Getenv("DATABASE_URL"), engine, c.Scoring)
	if err != nil {
		return err
	}
	defer db.Pool.Close()
	principals := []m.Principal{}
	for _, p := range c.Tokens {
		principals = append(principals, p)
	}
	if command == "reembed" {
		old := os.Getenv("OLD_MODEL_VERSION")
		if old == "" {
			return errors.New("OLD_MODEL_VERSION required")
		}
		for _, p := range principals {
			if err = db.Reembed(ctx, p, old); err != nil {
				return err
			}
		}
		return nil
	}
	if command != "serve" {
		return fmt.Errorf("unknown command %s", command)
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		db.Worker(ctx, principals, func(err error) { logger.Error("worker transaction failed", "error_type", fmt.Sprintf("%T", err)) })
	}()
	api := &httpapi.Server{Store: db, Tokens: c.Tokens, Logger: logger, MetricsToken: c.MetricsToken}
	server := &http.Server{Addr: c.Address, Handler: api.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err = <-done:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	case <-ctx.Done():
		err = nil
	}
	stop()
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = errors.Join(err, server.Shutdown(shutdown))
	<-workerDone
	return err
}

func admin(ctx context.Context, command string, c config) error {
	url := os.Getenv("ADMIN_DATABASE_URL")
	if url == "" {
		return errors.New("ADMIN_DATABASE_URL required for schema administration")
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(710345983)`); err != nil {
		return err
	}
	if command == "migrate" {
		if _, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations(version integer PRIMARY KEY,applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
			return err
		}
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=1)`).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err = tx.Exec(ctx, migrations.Initial); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES(1)`); err != nil {
				return err
			}
		}
		var ingestionApplied bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=2)`).Scan(&ingestionApplied); err != nil {
			return err
		}
		if !ingestionApplied {
			if _, err = tx.Exec(ctx, migrations.Ingestion); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES(2)`); err != nil {
				return err
			}
		}
		var promptsApplied bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=3)`).Scan(&promptsApplied); err != nil {
			return err
		}
		if !promptsApplied {
			if _, err = tx.Exec(ctx, migrations.UserPrompts); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES(3)`); err != nil {
				return err
			}
		}

		var asyncApplied bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=4)`).Scan(&asyncApplied); err != nil {
			return err
		}
		if !asyncApplied {
			if _, err = tx.Exec(ctx, migrations.AsyncIngestion); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES(4)`); err != nil {
				return err
			}
		}

		var tasksApplied bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=5)`).Scan(&tasksApplied); err != nil {
			return err
		}
		if !tasksApplied {
			if _, err = tx.Exec(ctx, migrations.Tasks); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES(5)`); err != nil {
				return err
			}
		}

	} else {
		if c.Embedding.Dims < 1 || c.Embedding.Dims > 2000 || c.Embedding.Version == "" {
			return errors.New("invalid model configuration")
		}
		if err = embedding.Verify(c.Embedding.Model, c.Embedding.ModelSHA256); err != nil {
			return err
		}
		if err = embedding.Verify(c.Embedding.Vocabulary, c.Embedding.VocabularySHA256); err != nil {
			return err
		}
		b, _ := json.Marshal(c.Embedding)
		var existing []byte
		err = tx.QueryRow(ctx, `SELECT configuration FROM embedding_models WHERE id=$1`, c.Embedding.Version).Scan(&existing)
		if err == nil {
			var old embedding.Config
			if err = json.Unmarshal(existing, &old); err != nil {
				return err
			}
			if old.ModelSHA256 != c.Embedding.ModelSHA256 || old.VocabularySHA256 != c.Embedding.VocabularySHA256 || old.Dims != c.Embedding.Dims || old.MaxTokens != c.Embedding.MaxTokens || old.Output != c.Embedding.Output || old.TokenTypes != c.Embedding.TokenTypes {
				return errors.New("model version is immutable; choose a new version")
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO embedding_models(id,version,dimensions,configuration) VALUES($1,$1,$2,$3) ON CONFLICT(id) DO NOTHING`, c.Embedding.Version, c.Embedding.Dims, b); err != nil {
			return err
		}
		digest := sha256.Sum256([]byte(c.Embedding.Version))
		index := pgx.Identifier{"memory_groups_hnsw_" + fmt.Sprintf("%x", digest[:16])}
		name := index.Sanitize()
		model := "'" + strings.ReplaceAll(c.Embedding.Version, "'", "''") + "'"
		query := fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON memory_groups USING hnsw ((embedding::vector(%d)) vector_cosine_ops) WHERE model_id=%s`, name, c.Embedding.Dims, model)
		if _, err = tx.Exec(ctx, query); err != nil {
			return err
		}
	}
	role := os.Getenv("DB_RUNTIME_ROLE")
	if role != "" {
		name := pgx.Identifier{role}.Sanitize()
		for _, q := range []string{"GRANT USAGE ON SCHEMA public TO " + name, "GRANT SELECT,INSERT,UPDATE ON memory_sessions,memory_interactions,memory_groups,memory_group_interactions,memory_answers,memory_answer_evidence,memory_feedback,memory_events,memory_retrieval_logs,memory_outbox,memory_user_prompts,memory_ingest_turns,memory_ingest_jobs,memory_tasks,memory_task_turns TO " + name, "GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO " + name, "REVOKE ALL ON schema_migrations FROM " + name, "GRANT SELECT ON embedding_models TO " + name} {
			if _, err = tx.Exec(ctx, q); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}
