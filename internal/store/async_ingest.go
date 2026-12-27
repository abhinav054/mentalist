package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (s *Store) enqueueTurn(ctx context.Context, p m.Principal, input m.IngestRequest) (m.IngestResult, error) {
	var ack m.IngestResult
	if input.Key == "" || len(input.Key) > 200 || input.Response == "" || (input.Prompt == "" && input.RetrievalID == "") {
		return ack, errors.New("key, response and prompt or retrieval_id required")
	}
	if _, err := uuid.Parse(input.Session); err != nil {
		return ack, errors.New("session_id must be a UUID")
	}
	if (len(input.Context) > 0 && !json.Valid(input.Context)) || (len(input.Tools) > 0 && !json.Valid(input.Tools)) {
		return ack, errors.New("invalid context or tool_calls JSON")
	}
	submittedHash, submitted := hash(input), j(input)
	tx, err := s.begin(ctx, p, input.Session)
	if err != nil {
		return ack, err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, p.Tenant+":record:"+input.Key); err != nil {
		return ack, err
	}
	var existingHash string
	err = tx.QueryRow(ctx, `SELECT id,request_hash FROM memory_ingest_turns WHERE tenant_id=$1 AND idempotency_key=$2`, p.Tenant, input.Key).Scan(&ack.InteractionID, &existingHash)
	if err == nil {
		if existingHash != submittedHash {
			return m.IngestResult{}, m.ErrConflict
		}
		ack.Status = "queued"
		return ack, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ack, err
	}
	// Direct internal Record calls share the same idempotency namespace.
	var used bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_interactions WHERE tenant_id=$1 AND idempotency_key=$2)`, p.Tenant, input.Key).Scan(&used); err != nil {
		return ack, err
	}
	if used {
		return ack, m.ErrConflict
	}
	input, err = s.resolveResponsePrompt(ctx, p, input)
	if err != nil {
		return ack, err
	}
	r := input.Internal()
	if r.Scope == "" {
		r.Scope, r.ScopeKey = "user", p.User
	}
	if !p.Authorized(r.Scope, r.ScopeKey, r.Session) {
		return ack, m.ErrForbidden
	}
	if err = lock(ctx, tx, "session:"+p.Tenant+":"+r.Session); err != nil {
		return ack, err
	}
	if err = session(ctx, tx, p, r); err != nil {
		return ack, err
	}
	if r.Conversation == "" {
		if err = tx.QueryRow(ctx, `SELECT conversation_id FROM memory_sessions WHERE id=$1`, r.Session).Scan(&r.Conversation); err != nil {
			return ack, err
		}
	}
	// Freeze attribution at submission time. Background inference must never pick
	// a later prompt's retrieval receipt merely because it ran after another call.
	if r.RetrievalID == "" {
		err = tx.QueryRow(ctx, `SELECT id FROM memory_retrieval_logs WHERE session_id=$1 AND (prompt_fingerprint=$2 OR prompt_fingerprint=$3) AND created_at>GREATEST(COALESCE((SELECT max(COALESCE(t.created_at,i.created_at)) FROM memory_interactions i LEFT JOIN memory_ingest_turns t ON t.id=i.id WHERE i.session_id=$1),'-infinity'::timestamptz),COALESCE((SELECT max(created_at) FROM memory_ingest_turns WHERE session_id=$1),'-infinity'::timestamptz)) ORDER BY created_at DESC,id DESC LIMIT 1`, r.Session, hash(m.Canonical(r.Prompt)), hash(m.Canonical(""))).Scan(&r.RetrievalID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return ack, err
		}
	}
	ack = m.IngestResult{InteractionID: uuid.NewString(), Status: "queued"}
	_, err = tx.Exec(ctx, `INSERT INTO memory_ingest_turns(id,tenant_id,user_id,agent_id,session_id,idempotency_key,request_hash,submitted,payload) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, ack.InteractionID, p.Tenant, p.User, p.Agent, r.Session, r.Key, submittedHash, submitted, j(r))
	if err != nil {
		return m.IngestResult{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO memory_ingest_jobs(turn_id,tenant_id) VALUES($1,$2)`, ack.InteractionID, p.Tenant); err != nil {
		return m.IngestResult{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return m.IngestResult{}, err
	}
	return ack, nil
}

// PendingTurnSessions includes prompt-only sessions with no learned answer yet.
func (s *Store) PendingTurnSessions(ctx context.Context, p m.Principal) ([]string, error) {
	tx, err := s.begin(ctx, p, "")
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT t.session_id FROM memory_ingest_turns t JOIN memory_ingest_jobs j ON j.turn_id=t.id WHERE j.processed_at IS NULL GROUP BY t.session_id ORDER BY min(t.sequence)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		sessions = append(sessions, id)
	}
	return sessions, rows.Err()
}

// DrainIngest processes submitted turns in session order. A separate coordinator
// transaction serializes workers while record performs inference and commits its
// own atomic projection. A crash between those commits is safe: record is idempotent.
func (s *Store) DrainIngest(ctx context.Context, p m.Principal, sessionID string) (int, error) {
	tx, err := s.begin(ctx, p, sessionID)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var claimed bool
	// Inference runs on a separate connection; this coordinator must remain
	// alive while it waits for that work rather than hitting the pool's idle limit.
	if _, err = tx.Exec(ctx, `SELECT set_config('idle_in_transaction_session_timeout','0',true)`); err != nil {
		return 0, err
	}
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, "ingest-worker:"+p.Tenant+":"+sessionID).Scan(&claimed); err != nil {
		return 0, err
	}
	if !claimed {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT t.id,t.payload FROM memory_ingest_turns t JOIN memory_ingest_jobs j ON j.turn_id=t.id WHERE t.session_id=$1 AND j.processed_at IS NULL ORDER BY t.sequence LIMIT 50`, sessionID)
	if err != nil {
		return 0, err
	}
	type job struct {
		id      string
		payload []byte
	}
	var jobs []job
	for rows.Next() {
		var j job
		if err = rows.Scan(&j.id, &j.payload); err != nil {
			rows.Close()
			return 0, err
		}
		jobs = append(jobs, j)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	processed := 0
	for _, job := range jobs {
		var r m.Request
		processingErr := json.Unmarshal(job.payload, &r)
		if processingErr == nil {
			r.InteractionID, r.RetrievalResolved = job.id, true
			var alreadyProcessed bool
			processingErr = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_interactions WHERE id=$1 AND request_hash=$2)`, job.id, hash(r)).Scan(&alreadyProcessed)
			if processingErr == nil && !alreadyProcessed {
				jobCtx, cancel := context.WithTimeout(ctx, time.Minute)
				_, processingErr = s.record(jobCtx, p, r, true)
				cancel()
			}
		}
		if processingErr != nil {
			// Keep operational diagnostics free of raw prompts/provider response bodies.
			if _, err = tx.Exec(ctx, `UPDATE memory_ingest_jobs SET attempts=attempts+1,last_error='processing failed' WHERE turn_id=$1`, job.id); err != nil {
				return processed, err
			}
			if err = tx.Commit(ctx); err != nil {
				return processed, err
			}
			return processed, fmt.Errorf("turn %s processing failed", job.id)
		}
		if _, err = tx.Exec(ctx, `UPDATE memory_ingest_jobs SET processed_at=clock_timestamp(),attempts=attempts+1,last_error=NULL WHERE turn_id=$1`, job.id); err != nil {
			return processed, err
		}
		processed++
	}
	return processed, tx.Commit(ctx)
}
