package store

import (
	"context"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/abhinav054/mentalist/migrations"
	"github.com/google/uuid"
	"strings"
	"testing"
)

// Unlike the general database fixture, routing tests distinguish task topics.
type taskFixture struct{ fixture }

func (taskFixture) Embed(_ context.Context, text string) ([]float32, error) {
	if strings.Contains(strings.ToLower(text), "holiday") || strings.Contains(strings.ToLower(text), "tokyo") {
		return []float32{0, 1, 0}, nil
	}
	return []float32{1, 0, 0}, nil
}
func (f taskFixture) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		out[i], _ = f.Embed(ctx, text)
	}
	return out, nil
}

func TestPersistentTaskRouting(t *testing.T) {
	s, owner := testStore(t)
	ctx := t.Context()
	s.Embed = taskFixture{}
	s.Classifier = m.NewSemanticClassifier(s.Embed)
	p := m.Principal{Tenant: "task-ids", User: "u", Agent: "a"}
	session := uuid.NewString()
	ingest := func(key, prompt string) (m.IngestResult, string) {
		t.Helper()
		result, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: key, Session: session, Prompt: prompt, Response: "Implemented " + prompt})
		if err != nil {
			t.Fatal(err)
		}
		var taskID string
		if err = owner.QueryRow(ctx, `SELECT task_id FROM memory_task_turns WHERE interaction_id=$1`, result.InteractionID).Scan(&taskID); err != nil {
			t.Fatal(err)
		}
		return result, taskID
	}
	first, signup := ingest("signup", "Build signup handler with input validation")
	_, followup := ingest("extend", "Also add rate limiting to it")
	if signup != followup {
		t.Fatal("follow-up lost task identity")
	}
	_, travel := ingest("travel", "Plan a holiday in Japan")
	if travel == signup {
		t.Fatal("new topic reused task identity")
	}
	correction, returned := ingest("return", "You missed input validation in the signup handler")
	if returned != signup {
		t.Fatal("return to older task allocated a new identity")
	}
	var target string
	if err := owner.QueryRow(ctx, `SELECT interaction_id FROM memory_feedback WHERE idempotency_key=$1`, "auto:"+correction.InteractionID).Scan(&target); err != nil || target != first.InteractionID {
		t.Fatalf("wrong correction target: %s %v", target, err)
	}
	_, switched := ingest("switch", "New task: build signup handler with input validation")
	if switched == signup {
		t.Fatal("explicit switch reused task identity")
	}
	_, retry := ingest("switch", "New task: build signup handler with input validation")
	if retry != switched {
		t.Fatal("retry changed task identity")
	}
	var denied bool
	tx, err := s.begin(ctx, m.Principal{Tenant: p.Tenant, User: "another", Agent: p.Agent}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_tasks WHERE id=$1)`, signup).Scan(&denied); err != nil || denied {
		t.Fatalf("task crossed principals: %v %v", denied, err)
	}
}

func TestRetrievalPinsDelayedTurnTask(t *testing.T) {
	s, owner := testStore(t)
	ctx := t.Context()
	s.Embed = taskFixture{}
	s.Classifier = m.NewSemanticClassifier(s.Embed)
	p := m.Principal{Tenant: "task-receipt", User: "u", Agent: "a"}
	session := uuid.NewString()
	first, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "signup", Session: session, Prompt: "Build signup handler with input validation"})
	if err != nil {
		t.Fatal(err)
	}
	newer, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "travel", Session: session, Prompt: "Plan holiday in Japan"})
	if err != nil {
		t.Fatal(err)
	}
	if newer.TaskID == first.TaskID {
		t.Fatal("separate tasks merged")
	}
	result, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "delayed", Session: session, RetrievalID: first.ID, Response: "Created signup handler"})
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err = owner.QueryRow(ctx, `SELECT task_id FROM memory_task_turns WHERE interaction_id=$1`, result.InteractionID).Scan(&id); err != nil || id != first.TaskID {
		t.Fatalf("receipt task lost: %s %v", id, err)
	}
}

type crossTaskClassifier struct {
	m.Rules
	interaction, answer string
}

func (c crossTaskClassifier) ClassifyConversation(_ context.Context, message string, _ []m.ConversationTurn) (m.Feedback, error) {
	return m.Feedback{Interaction: c.interaction, Answer: c.answer, Type: "partial_correction", Message: message, Confidence: 1}, nil
}

func TestTaskClassifierCannotTargetAnotherTask(t *testing.T) {
	s, owner := testStore(t)
	ctx := t.Context()
	s.Embed = taskFixture{}
	s.Classifier = m.NewSemanticClassifier(s.Embed)
	p := m.Principal{Tenant: "task-boundary", User: "u", Agent: "a"}
	session := uuid.NewString()
	for _, in := range []m.IngestRequest{{Key: "signup", Session: session, Prompt: "Build signup handler", Response: "Created signup handler"}, {Key: "travel", Session: session, Prompt: "Plan holiday in Japan", Response: "Visit Tokyo"}} {
		if _, err := ingestAndProcess(t, s, ctx, p, in); err != nil {
			t.Fatal(err)
		}
	}
	var interaction, answer string
	if err := owner.QueryRow(ctx, `SELECT i.id,e.answer_id FROM memory_interactions i JOIN memory_answer_evidence e ON e.interaction_id=i.id WHERE i.tenant_id=$1 AND i.idempotency_key='travel'`, p.Tenant).Scan(&interaction, &answer); err != nil {
		t.Fatal(err)
	}
	s.Classifier = crossTaskClassifier{interaction: interaction, answer: answer}
	_, err := s.record(ctx, p, (m.IngestRequest{Key: "cross", Session: session, Prompt: "Build signup handler", Response: "Fixed signup handler"}).Internal(), true)
	if err == nil || !strings.Contains(err.Error(), "classifier target") {
		t.Fatalf("cross-task feedback accepted: %v", err)
	}
}

func TestTaskMigrationBackfillsLegacyIdentities(t *testing.T) {
	_, owner := testStore(t)
	ctx := t.Context()
	if _, err := owner.Exec(ctx, `DROP TABLE memory_task_turns; DROP TABLE memory_tasks`); err != nil {
		t.Fatal(err)
	}
	session, receiptTask, linked, independent := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := owner.Exec(ctx, `INSERT INTO memory_sessions(id,tenant_id,user_id,agent_id,conversation_id) VALUES($1,'legacy','u','a','legacy')`, session); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.Exec(ctx, `INSERT INTO memory_retrieval_logs(id,tenant_id,user_id,agent_id,session_id,results,idempotency_key,request_hash) VALUES($1,'legacy','u','a',$2,$3,'receipt','legacy')`, uuid.NewString(), session, j(retrievalReceipt{Retrieval: m.Retrieval{TaskID: receiptTask}, TaskPrompt: "Original task", TaskMessage: "Original task", TaskModel: "test-v1"})); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, prompt string }{{linked, "Original task"}, {independent, "Unlinked task"}} {
		if _, err := owner.Exec(ctx, `INSERT INTO memory_interactions(id,tenant_id,user_id,agent_id,session_id,conversation_id,prompt,response,prompt_embedding,response_embedding,model_id,llm_model,context,idempotency_key,request_hash) VALUES($1,'legacy','u','a',$2,'legacy',$3,'response','[1,0,0]','[1,0,0]','test-v1','test','{}',$4,'legacy')`, row.id, session, row.prompt, row.id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := owner.Exec(ctx, migrations.Tasks); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ interaction, task string }{{linked, receiptTask}, {independent, independent}} {
		var task string
		if err := owner.QueryRow(ctx, `SELECT task_id FROM memory_task_turns WHERE interaction_id=$1`, row.interaction).Scan(&task); err != nil || task != row.task {
			t.Fatalf("legacy membership: %s %v", task, err)
		}
	}
	var count int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM memory_tasks`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("orphan task identities: %d %v", count, err)
	}
}
