package store

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
)

// Algorithm tests explicitly wait for background projections; API tests below
// separately verify that the public ingestion path never waits for inference.
func ingestAndProcess(t testing.TB, s *Store, ctx context.Context, p m.Principal, input m.IngestRequest) (m.IngestResult, error) {
	t.Helper()
	ack, err := s.Ingest(ctx, p, input)
	if err != nil {
		return ack, err
	}
	_, err = s.DrainIngest(ctx, p, input.Session)
	return ack, err
}

type failingBatchProvider struct {
	m.EmbeddingProvider
	calls atomic.Int32
	fail  atomic.Bool
}

func (e *failingBatchProvider) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	e.calls.Add(1)
	if e.fail.Load() {
		return nil, errors.New("embedding unavailable")
	}
	return e.EmbeddingProvider.EmbedBatch(ctx, texts)
}

func TestAsyncIngestAcknowledgesBeforeInference(t *testing.T) {
	s, owner := testStore(t)
	provider := &failingBatchProvider{EmbeddingProvider: s.Embed}
	provider.fail.Store(true)
	s.Embed = provider
	ctx := context.Background()
	p := m.Principal{Tenant: "async", User: "user", Agent: "bot"}
	session := uuid.NewString()
	input := m.IngestRequest{Key: "turn", Session: session, Prompt: "Which cloud provider do we use?", Response: "AWS"}
	ack, err := s.Ingest(ctx, p, input)
	if err != nil || ack.Status != "queued" || ack.InteractionID == "" {
		t.Fatalf("acknowledgment: %+v %v", ack, err)
	}
	if provider.calls.Load() != 0 {
		t.Fatal("foreground ingestion invoked embeddings")
	}
	var rawPrompt, rawResponse string
	if err = owner.QueryRow(ctx, `SELECT payload->>'prompt',payload->>'response' FROM memory_ingest_turns WHERE id=$1`, ack.InteractionID).Scan(&rawPrompt, &rawResponse); err != nil || rawPrompt != input.Prompt || rawResponse != input.Response {
		t.Fatalf("raw turn not durable: %q %q %v", rawPrompt, rawResponse, err)
	}
	var count int
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_interactions WHERE id=$1`, ack.InteractionID).Scan(&count); err != nil || count != 0 {
		t.Fatal("learning ran before acknowledgment", count, err)
	}

	history, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "raw-history", Session: session})
	if err != nil || len(history.SessionExamples) != 1 || history.SessionExamples[0].InteractionID != ack.InteractionID || len(history.Matches) != 0 {
		t.Fatalf("queued raw history unavailable: %+v %v", history, err)
	}
	retry, err := s.Ingest(ctx, p, input)
	if err != nil || retry != ack {
		t.Fatal("retry did not preserve acknowledgment", retry, err)
	}
	changed := input
	changed.Response = "Azure"
	if _, err = s.Ingest(ctx, p, changed); !errors.Is(err, m.ErrConflict) {
		t.Fatal("conflicting retry accepted", err)
	}
	// A failing oldest turn prevents the next turn from overtaking it.
	correction := m.IngestRequest{Key: "correction", Session: session, Prompt: "Correction: Azure.", Response: "Understood"}
	corrected, err := s.Ingest(ctx, p, correction)
	if err != nil {
		t.Fatal(err)
	}
	if n, e := s.DrainIngest(ctx, p, session); e == nil || n != 0 {
		t.Fatal("failed inference was marked complete", n, e)
	}
	var attempts int
	if err = owner.QueryRow(ctx, `SELECT attempts FROM memory_ingest_jobs WHERE turn_id=$1 AND processed_at IS NULL`, ack.InteractionID).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatal("failed job lost retry state", attempts, err)
	}
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_interactions WHERE session_id=$1`, session).Scan(&count); err != nil || count != 0 {
		t.Fatal("later turn overtook failed turn", count, err)
	}
	provider.fail.Store(false)
	if n, e := s.DrainIngest(ctx, p, session); e != nil || n != 2 {
		t.Fatal("retry processing", n, e)
	}
	var target string
	if err = owner.QueryRow(ctx, `SELECT interaction_id FROM memory_feedback WHERE tenant_id=$1 AND kind='explicit_correction'`, p.Tenant).Scan(&target); err != nil || target != ack.InteractionID {
		t.Fatal("correction targeted wrong turn", target, err)
	}
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_interactions WHERE id=ANY($1::uuid[])`, []string{ack.InteractionID, corrected.InteractionID}).Scan(&count); err != nil || count != 2 {
		t.Fatal("submission IDs changed", count, err)
	}
	// Simulate a crash after record committed but before the job was marked done.
	callsBeforeRetry := provider.calls.Load()
	if _, err = owner.Exec(ctx, `UPDATE memory_ingest_jobs SET processed_at=NULL WHERE turn_id=$1`, ack.InteractionID); err != nil {
		t.Fatal(err)
	}
	if n, e := s.DrainIngest(ctx, p, session); e != nil || n != 1 {
		t.Fatal("commit-gap retry", n, e)
	}
	if provider.calls.Load() != callsBeforeRetry {
		t.Fatal("commit-gap retry repeated inference")
	}
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_interactions WHERE session_id=$1`, session).Scan(&count); err != nil || count != 2 {
		t.Fatal("commit-gap retry duplicated turn", count, err)
	}
}
