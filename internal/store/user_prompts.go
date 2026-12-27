package store

import (
	"context"
	"encoding/json"
	"errors"

	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// DrainUserPrompts records queued user messages in bounded, idempotent batches.
// A committed retrieval receipt is the queue: process restarts and canceled HTTP
// contexts cannot lose prompts, and failed transactions leave them ready to retry.
func (s *Store) DrainUserPrompts(ctx context.Context, p m.Principal) (int, error) {
	tx, err := s.begin(ctx, p, "")
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	// One batch per principal avoids competing workers selecting the same oldest
	// rows. Other principals and foreground retrievals do not acquire this lock.
	if err = lock(ctx, tx, "user-prompts:"+p.Tenant+":"+p.User+":"+p.Agent); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO memory_user_prompts(retrieval_id,tenant_id,user_id,agent_id,session_id,task_id,prompt,context,created_at)
 SELECT l.id,l.tenant_id,l.user_id,l.agent_id,l.session_id,(l.results->>'task_id')::uuid,l.results->'user_prompt'->>'text',COALESCE(l.results->'user_prompt'->'context','{}'::jsonb),l.created_at
 FROM memory_retrieval_logs l
 WHERE l.results->'user_prompt'->>'text' IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM memory_user_prompts u WHERE u.retrieval_id=l.id)
 ORDER BY l.created_at,l.id LIMIT 100
 ON CONFLICT(retrieval_id) DO NOTHING`)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// resolveResponsePrompt lets ingestion focus on the bot response. It reads the
// durable receipt directly, so recording does not race background prompt writes.
func (s *Store) resolveResponsePrompt(ctx context.Context, p m.Principal, input m.IngestRequest) (m.IngestRequest, error) {
	if input.RetrievalID == "" {
		return input, nil
	}
	if input.Session == "" {
		return input, errors.New("session_id required")
	}
	if _, err := uuid.Parse(input.RetrievalID); err != nil {
		return input, errors.New("invalid retrieval_id UUID")
	}
	tx, err := s.begin(ctx, p, input.Session)
	if err != nil {
		return input, err
	}
	defer tx.Rollback(ctx)
	var raw []byte
	if err = tx.QueryRow(ctx, `SELECT results FROM memory_retrieval_logs WHERE id=$1 AND session_id=$2`, input.RetrievalID, input.Session).Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return input, errors.New("valid retrieval receipt required for this session")
		}
		return input, err
	}
	var receipt retrievalReceipt
	if err = json.Unmarshal(raw, &receipt); err != nil {
		return input, err
	}
	if receipt.UserPrompt == nil || receipt.UserPrompt.Text == "" {
		return input, errors.New("retrieval receipt does not contain a user prompt")
	}
	if input.Prompt != "" && input.Prompt != receipt.UserPrompt.Text {
		return input, errors.New("prompt does not match retrieval receipt")
	}
	input.Prompt = receipt.UserPrompt.Text
	if len(input.Context) == 0 {
		input.Context = receipt.UserPrompt.Context
	}
	return input, nil
}
