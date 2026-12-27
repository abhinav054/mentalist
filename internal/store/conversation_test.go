package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
)

func TestConversationTaskRepair(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "task-repair", User: "user", Agent: "agent"}
	session := uuid.NewString()
	ingest := func(key, prompt, response string) m.IngestResult {
		t.Helper()
		result, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: key, Session: session, Prompt: prompt, Response: response})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := ingest("signup", "Build a signup handler with input validation", "Created the signup handler")
	var answerID string
	if err := owner.QueryRow(ctx, `SELECT answer_id FROM memory_answer_evidence WHERE interaction_id=$1 AND kind='generated'`, first.InteractionID).Scan(&answerID); err != nil {
		t.Fatal(err)
	}
	extension := ingest("extend", "Also add rate limiting to the signup handler", "Added rate limiting")
	var relationTarget, relationKind string
	if err := owner.QueryRow(ctx, `SELECT context->'feedback_relation'->>'target_interaction_id',context->'feedback_relation'->>'feedback_type' FROM memory_interactions WHERE id=$1`, extension.InteractionID).Scan(&relationTarget, &relationKind); err != nil {
		t.Fatal(err)
	}
	if relationTarget != first.InteractionID || relationKind != "additional_context" {
		t.Fatalf("follow-up relationship lost: %s %s", relationTarget, relationKind)
	}
	var generated int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM memory_answer_evidence WHERE interaction_id=$1 AND kind='generated'`, extension.InteractionID).Scan(&generated); err != nil || generated != 1 {
		t.Fatalf("follow-up response was not learned: %d %v", generated, err)
	}
	state, err := s.Replay(ctx, p, session, answerID, time.Now())
	if err != nil || state.Corrections != 0 {
		t.Fatalf("extra work downgraded original answer: %+v, %v", state, err)
	}
	travel := ingest("travel", "Plan a holiday in Japan", "Visit Tokyo")
	repair := ingest("repair", "You missed input validation in the signup handler", "Added input validation")
	var payload []byte
	var target string
	if err = owner.QueryRow(ctx, `SELECT interaction_id,payload FROM memory_feedback WHERE tenant_id=$1 AND kind='partial_correction'`, p.Tenant).Scan(&target, &payload); err != nil {
		t.Fatal(err)
	}
	// The original request explicitly named input validation and is the best task match.
	if target != first.InteractionID || target == travel.InteractionID {
		t.Fatal("repair attached to unrelated latest task")
	}
	var feedback m.Feedback
	if err = json.Unmarshal(payload, &feedback); err != nil {
		t.Fatal(err)
	}
	if feedback.Task == nil || feedback.Task.Relation != "same_task" || feedback.CorrectionScope != "partial" {
		t.Fatalf("missing task evidence: %+v", feedback)
	}
	state, err = s.Replay(ctx, p, session, feedback.Answer, time.Now())
	if err != nil || state.Status != "disputed" || state.SupersededBy != "" || state.UserCorrected || len(state.PartialCorrections) != 1 {
		t.Fatalf("instruction became replacement answer: %+v, %v", state, err)
	}
	var pending int
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_outbox WHERE interaction_id=$1 AND processed_at IS NULL`, target).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("repair left pending implicit acceptance: %d, %v", pending, err)
	}
	var response string
	if err = owner.QueryRow(ctx, `SELECT response FROM memory_interactions WHERE id=$1`, repair.InteractionID).Scan(&response); err != nil || response != "Added input validation" {
		t.Fatalf("raw response changed: %q, %v", response, err)
	}
	retried := ingest("repair", "You missed input validation in the signup handler", "Added input validation")
	if retried != repair {
		t.Fatal("repair retry changed interaction")
	}
}
