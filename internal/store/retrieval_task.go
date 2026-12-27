package store

import (
	"context"
	"encoding/json"
	"time"

	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/jackc/pgx/v5"
)

// Task routing metadata is persisted alongside the public receipt but is omitted
// from the API response. Receipts written before task tracking remain readable.
type retrievalReceipt struct {
	m.Retrieval
	TaskPrompt  string           `json:"task_prompt"`
	TaskMessage string           `json:"task_message"`
	TaskModel   string           `json:"task_model"`
	UserPrompt  *retrievedPrompt `json:"user_prompt,omitempty"`
}

// retrievedPrompt is the durable background-recording payload, not memory content.
type retrievedPrompt struct {
	Text    string          `json:"text"`
	Context json.RawMessage `json:"context"`
}

func sameRetrievalTask(prompt string, receipt retrievalReceipt) bool {
	if m.Canonical(prompt) == m.Canonical(receipt.TaskMessage) || m.Canonical(prompt) == m.Canonical(receipt.TaskPrompt) {
		return true
	}
	// An empty prompt requests session context rather than naming a different task.
	if prompt == "" {
		return true
	}
	if receipt.TaskPrompt == "" {
		return false
	}
	return m.DetectTask(prompt, m.ConversationTurn{Prompt: receipt.TaskMessage, TaskPrompt: receipt.TaskPrompt}).Relation == "same_task"
}

// retrievalTask runs under the session lock so concurrent retrievals observe each
// other's committed attachments. Task selection is bounded; attachment lookup is
// not truncated, so repeated calls cannot forget an earlier delivery in this task.
func (s *Store) retrievalTask(ctx context.Context, tx pgx.Tx, p m.Principal, r m.Request, v []float32) (retrievalReceipt, map[string]m.AttachedMemory, error) {
	selected, err := s.resolveTask(ctx, tx, p, r, v)
	task := retrievalReceipt{Retrieval: m.Retrieval{TaskID: selected.ID}, TaskMessage: r.Prompt, TaskModel: s.Embed.ModelVersion()}
	if err != nil {
		return task, nil, err
	}
	if err = tx.QueryRow(ctx, `SELECT prompt FROM memory_tasks WHERE id=$1`, selected.ID).Scan(&task.TaskPrompt); err != nil {
		return task, nil, err
	}
	if err = touchTask(ctx, tx, selected.ID, r.Prompt); err != nil {
		return task, nil, err
	}

	attached := map[string]m.AttachedMemory{}
	rows, err := tx.Query(ctx, `SELECT id,results FROM memory_retrieval_logs WHERE session_id=$1 AND results->>'task_id'=$2 AND jsonb_array_length(results->'matches')>0 ORDER BY created_at DESC,id DESC`, r.Session, task.TaskID)
	if err != nil {
		return task, nil, err
	}
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			break
		}
		var previous m.Retrieval
		if err = json.Unmarshal(raw, &previous); err != nil {
			break
		}
		for _, hit := range previous.Matches {
			key := attachmentKey(hit)
			if _, exists := attached[key]; !exists {
				attached[key] = m.AttachedMemory{AnswerID: hit.Answer.ID, RetrievalID: id}
			}
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	return task, attached, err
}

// Retrieval counters and confidence can change without changing the attached
// information. Corrections, lifecycle changes, or validity changes must be sent again.
func attachmentKey(hit m.Match) string {
	status := hit.Answer.State.Status
	if status == "provisional" || status == "active" || status == "reinforced" {
		status = "current"
	}
	return hash(struct {
		ID, Text, Model, Status string
		Partial                 []string
		ValidFrom               time.Time
		ValidUntil              *time.Time
	}{hit.Answer.ID, hit.Answer.Text, hit.Answer.Model, status, hit.Answer.State.PartialCorrections, hit.Answer.State.ValidFrom, hit.Answer.State.ValidUntil})
}

func omitAttached(ret *m.Retrieval, attached map[string]m.AttachedMemory) {
	fresh := ret.Matches[:0]
	for _, hit := range ret.Matches {
		if reference, exists := attached[attachmentKey(hit)]; exists {
			ret.AlreadyAttached = append(ret.AlreadyAttached, reference)
		} else {
			fresh = append(fresh, hit)
		}
	}
	ret.Matches = fresh
	if len(ret.AlreadyAttached) > 0 && len(ret.Matches) == 0 {
		ret.Status = "memory_already_attached"
	}
}
