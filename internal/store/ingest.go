package store

import (
	"context"
	"errors"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/jackc/pgx/v5"
	"math"
)

func (s *Store) Ingest(ctx context.Context, p m.Principal, input m.IngestRequest) (m.IngestResult, error) {
	return s.enqueueTurn(ctx, p, input)
}
func (s *Store) RetrieveMemories(ctx context.Context, p m.Principal, input m.RetrieveRequest) (m.Retrieval, error) {
	return s.Retrieve(ctx, p, input.Internal())
}

// previousFeedback links only to an actual prior turn owned by this session's principal.
// Generated response text is never used as explicit confirmation or a user correction.
func (s *Store) previousFeedback(ctx context.Context, tx pgx.Tx, r m.Request, task m.TaskMatch) (*m.Feedback, []float32, error) {
	// Resolve task membership first; this query cannot reach unrelated tasks.
	if task.Relation == "new_task" {
		return nil, nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT i.id,a.id,i.prompt,i.response,t.prompt,t.id FROM memory_task_turns tt JOIN memory_tasks t ON t.id=tt.task_id JOIN memory_interactions i ON i.id=tt.interaction_id JOIN memory_answer_evidence e ON e.interaction_id=i.id JOIN memory_answers a ON a.id=e.answer_id WHERE tt.task_id=$1 AND i.session_id=$2 AND a.model_id=$3 AND e.kind IN ('generated','feedback_turn') ORDER BY i.created_at DESC,i.id DESC,a.id LIMIT 32`, task.ID, r.Session, s.Embed.ModelVersion())
	if err != nil {
		return nil, nil, err
	}
	var turns []m.ConversationTurn
	for rows.Next() {
		var turn m.ConversationTurn
		if err = rows.Scan(&turn.Interaction, &turn.Answer, &turn.Prompt, &turn.Response, &turn.TaskPrompt, &turn.TaskID); err != nil {
			rows.Close()
			return nil, nil, err
		}
		turns = append(turns, turn)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	if len(turns) == 0 {
		return nil, nil, nil
	}
	// Snapshot target pairs before invoking an implementation that could mutate
	// the history slice it receives.
	allowedTargets := make(map[[2]string]bool, len(turns))
	for _, turn := range turns {
		allowedTargets[[2]string{turn.Interaction, turn.Answer}] = true
	}
	var f m.Feedback
	if classifier, ok := s.Classifier.(m.ConversationClassifier); ok {
		f, err = classifier.ClassifyConversation(ctx, r.Prompt, turns)
	} else {
		f, err = s.Classifier.Classify(ctx, r.Prompt, turns[0].Interaction, turns[0].Answer)
		// Legacy classifiers retain the previous store-controlled target behavior.
		f.Interaction, f.Answer = turns[0].Interaction, turns[0].Answer
	}
	if err != nil {
		return nil, nil, err
	}
	// Contextual classifiers may select an older task, but only from supplied
	// session history. Never accept an invented or cross-session target pair.
	if !allowedTargets[[2]string{f.Interaction, f.Answer}] {
		return nil, nil, errors.New("classifier target is not in session history")
	}
	switch f.Type {
	case "additional_context", "clarification", "formatting", "regenerate":
		if f.Task == nil || f.Task.Relation != "same_task" {
			return nil, nil, nil
		}
	case "acceptance", "supporting_evidence", "partial_correction", "explicit_correction", "preference_update", "state_update", "contradiction", "disagreement":
	default:
		return nil, nil, nil
	}
	f.Task = &task
	f.Session = r.Session
	f.Message = r.Prompt
	if math.IsNaN(f.Confidence) || math.IsInf(f.Confidence, 0) || f.Confidence < 0 || f.Confidence > 1 {
		return nil, nil, errors.New("invalid classifier confidence")
	}
	var replacement []float32
	if f.Replacement != "" {
		replacement, err = s.embed(ctx, f.Replacement)
		if err != nil {
			return nil, nil, err
		}
	}
	return &f, replacement, nil
}
