package store

import (
	"context"
	"encoding/json"
	"errors"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// resolveTask runs under the session lock. Only persisted task summaries are
// searched; raw conversation history is fetched after selecting one task ID.
func (s *Store) resolveTask(ctx context.Context, tx pgx.Tx, p m.Principal, r m.Request, v []float32) (m.TaskMatch, error) {
	// A saved receipt pins delayed processing to the task chosen for that message.
	if r.RetrievalID != "" {
		var raw []byte
		if err := tx.QueryRow(ctx, `SELECT results FROM memory_retrieval_logs WHERE id=$1 AND session_id=$2`, r.RetrievalID, r.Session).Scan(&raw); err != nil {
			return m.TaskMatch{}, err
		}
		var receipt retrievalReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return m.TaskMatch{}, err
		}
		if receipt.TaskID != "" && receipt.TaskMessage != "" && m.Canonical(receipt.TaskMessage) == m.Canonical(r.Prompt) {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_tasks WHERE id=$1 AND session_id=$2 AND model_id=$3)`, receipt.TaskID, r.Session, s.Embed.ModelVersion()).Scan(&exists); err != nil {
				return m.TaskMatch{}, err
			}
			if !exists {
				return m.TaskMatch{}, errors.New("retrieval task does not belong to this session and model")
			}
			return m.TaskMatch{ID: receipt.TaskID, Relation: "same_task", Confidence: 1, Reason: "task from saved retrieval receipt"}, nil
		}
	}
	// Always include the active task, plus the nearest task anchors. An explicit
	// switch cannot reuse an ID even if its words or embedding match an old task.
	var queryVector any
	if len(v) > 0 {
		queryVector = vector(v)
	}
	rows, err := tx.Query(ctx, `WITH active AS (SELECT id FROM memory_tasks WHERE session_id=$1 AND model_id=$2 ORDER BY updated_at DESC,id DESC LIMIT 1), nearest AS (SELECT id FROM memory_tasks WHERE session_id=$1 AND model_id=$2 ORDER BY embedding <=> $3::vector NULLS LAST,updated_at DESC,id DESC LIMIT 16)
 SELECT t.id,t.prompt,t.last_prompt,COALESCE(1-(t.embedding <=> $3::vector),-1) FROM memory_tasks t WHERE t.id IN (SELECT id FROM active UNION SELECT id FROM nearest) ORDER BY t.updated_at DESC,t.id DESC`, r.Session, s.Embed.ModelVersion(), queryVector)
	if err != nil {
		return m.TaskMatch{}, err
	}
	var profiles []m.TaskProfile
	for rows.Next() {
		var t m.TaskProfile
		if err = rows.Scan(&t.ID, &t.Prompt, &t.LastPrompt, &t.Similarity); err != nil {
			rows.Close()
			return m.TaskMatch{}, err
		}
		profiles = append(profiles, t)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return m.TaskMatch{}, err
	}
	task := m.SelectTask(r.Prompt, profiles)
	if task.ID == "" {
		task.ID = uuid.NewString()
		_, err = tx.Exec(ctx, `INSERT INTO memory_tasks(id,tenant_id,user_id,agent_id,session_id,model_id,prompt,last_prompt,embedding) VALUES($1,$2,$3,$4,$5,$6,$7,$7,$8::vector)`, task.ID, p.Tenant, p.User, p.Agent, r.Session, s.Embed.ModelVersion(), r.Prompt, queryVector)
	} else {
		var anchor string
		var needsEmbedding bool
		err = tx.QueryRow(ctx, `SELECT prompt,embedding IS NULL FROM memory_tasks WHERE id=$1`, task.ID).Scan(&anchor, &needsEmbedding)
		if err == nil && needsEmbedding {
			var av []float32
			av, err = s.embed(ctx, anchor)
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE memory_tasks SET embedding=$2::vector WHERE id=$1`, task.ID, vector(av))
			}
		}
	}
	return task, err
}

func touchTask(ctx context.Context, tx pgx.Tx, id, prompt string) error {
	_, err := tx.Exec(ctx, `UPDATE memory_tasks SET last_prompt=CASE WHEN $2='' THEN last_prompt ELSE $2 END,updated_at=clock_timestamp() WHERE id=$1`, id, prompt)
	return err
}
