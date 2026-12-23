package store

import (
	"context"
	"errors"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/jackc/pgx/v5"
)

func (s *Store) Ingest(ctx context.Context, p m.Principal, input m.IngestRequest) (m.IngestResult, error) {
	result, err := s.record(ctx, p, input.Internal(), true)
	if err != nil {
		return m.IngestResult{}, err
	}
	return m.IngestResult{InteractionID: result["interaction_id"], Status: "stored"}, nil
}
func (s *Store) RetrieveMemories(ctx context.Context, p m.Principal, input m.RetrieveRequest) (m.Retrieval, error) {
	return s.Retrieve(ctx, p, input.Internal())
}

// previousFeedback links only to an actual preceding turn owned by this session's principal.
// Generated response text is never used as explicit confirmation or a user correction.
func (s *Store) previousFeedback(ctx context.Context, tx pgx.Tx, r m.Request) (*m.Feedback, []float32, error) {
	var interaction, answerID string
	err := tx.QueryRow(ctx, `SELECT i.id,a.id FROM memory_interactions i JOIN memory_answer_evidence e ON e.interaction_id=i.id JOIN memory_answers a ON a.id=e.answer_id WHERE i.session_id=$1 AND a.model_id=$2 AND e.kind IN ('generated','feedback_turn') ORDER BY i.created_at DESC,i.id DESC LIMIT 1`, r.Session, s.Embed.ModelVersion()).Scan(&interaction, &answerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	f, err := s.Classifier.Classify(ctx, r.Prompt, interaction, answerID)
	if err != nil {
		return nil, nil, err
	}
	switch f.Type {
	case "acceptance", "supporting_evidence", "partial_correction", "explicit_correction", "preference_update", "state_update", "contradiction", "disagreement":
	default:
		return nil, nil, nil
	}
	// Target identity belongs to the session lookup, regardless of classifier output.
	f.Interaction = interaction
	f.Answer = answerID
	f.Session = r.Session
	f.Message = r.Prompt
	if f.Confidence < 0 || f.Confidence > 1 {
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
