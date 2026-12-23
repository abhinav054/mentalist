// mentalist-admin is a separately credentialed compliance erasure tool. It is never linked into the HTTP API.
package main

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"log"
	"os"
	"time"
)

func main() {
	tenant := flag.String("tenant", "", "entire tenant to erase")
	authorization := flag.String("authorization", "", "external legal approval reference")
	execute := flag.Bool("execute", false, "perform irreversible tenant erasure")
	flag.Parse()
	if *tenant == "" || *authorization == "" || !*execute {
		log.Fatal("requires --tenant, --authorization, and --execute; use a separate compliance database credential")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := erase(ctx, *tenant, *authorization); err != nil {
		log.Fatal(err)
	}
}
func erase(ctx context.Context, tenant, authorization string) error {
	dsn := os.Getenv("COMPLIANCE_DATABASE_URL")
	if dsn == "" {
		return fmt.Errorf("COMPLIANCE_DATABASE_URL required")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var allowed bool
	if err = tx.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname=current_user`).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("compliance erasure requires a separately authorized superuser connection")
	}
	if _, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS compliance_erasure_audit(id uuid PRIMARY KEY,tenant_digest text NOT NULL,authorization text NOT NULL,erased_at timestamptz NOT NULL DEFAULT now()); REVOKE ALL ON compliance_erasure_audit FROM PUBLIC`); err != nil {
		return err
	}
	immutable := []string{"memory_interactions", "memory_feedback", "memory_events", "memory_answer_evidence", "memory_group_interactions", "memory_retrieval_logs"}
	for _, table := range immutable {
		if _, err = tx.Exec(ctx, `ALTER TABLE `+table+` DISABLE TRIGGER immutable_record`); err != nil {
			return err
		}
	}
	tables := []string{"memory_outbox", "memory_feedback", "memory_answer_evidence", "memory_events", "memory_retrieval_logs", "memory_group_interactions", "memory_answers", "memory_groups", "memory_interactions", "memory_sessions"}
	for _, table := range tables {
		if _, err = tx.Exec(ctx, `DELETE FROM `+table+` WHERE tenant_id=$1`, tenant); err != nil {
			return err
		}
	}
	for _, table := range immutable {
		if _, err = tx.Exec(ctx, `ALTER TABLE `+table+` ENABLE TRIGGER immutable_record`); err != nil {
			return err
		}
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(tenant)))
	if _, err = tx.Exec(ctx, `INSERT INTO compliance_erasure_audit(id,tenant_digest,authorization) VALUES($1,$2,$3)`, uuid.NewString(), digest, authorization); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
