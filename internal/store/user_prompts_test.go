package store

import (
	"context"
	"testing"

	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
)

func TestRetrievalQueuesPromptAndIngestRecordsResponse(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "user-prompts", User: "alice", Agent: "bot"}
	session := uuid.NewString()
	prompt := "Build a signup handler with input validation"
	query := m.RetrieveRequest{Key: "user", Session: session, Prompt: prompt}
	receipt, err := s.RetrieveMemories(ctx, p, query)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.RetrieveMemories(ctx, p, query)
	if err != nil || retry.ID != receipt.ID {
		t.Fatalf("retrieval retry changed job: %+v %v", retry, err)
	}
	var count int
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_interactions WHERE session_id=$1`, session).Scan(&count); err != nil || count != 0 {
		t.Fatalf("user prompt became bot turn: %d %v", count, err)
	}
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_user_prompts WHERE session_id=$1`, session).Scan(&count); err != nil || count != 0 {
		t.Fatalf("prompt write ran in foreground: %d %v", count, err)
	}
	// Bot recording resolves directly from the receipt before background work runs.
	input := m.IngestRequest{Key: "bot", Session: session, RetrievalID: receipt.ID, Response: "Validate required fields before creating the account"}
	stored, err := ingestAndProcess(t, s, ctx, p, input)
	if err != nil {
		t.Fatal(err)
	}
	storedAgain, err := ingestAndProcess(t, s, ctx, p, input)
	if err != nil || storedAgain != stored {
		t.Fatalf("response retry changed turn: %+v %v", storedAgain, err)
	}
	var gotPrompt, gotResponse string
	if err = owner.QueryRow(ctx, `SELECT prompt,response FROM memory_interactions WHERE id=$1`, stored.InteractionID).Scan(&gotPrompt, &gotResponse); err != nil || gotPrompt != prompt || gotResponse != input.Response {
		t.Fatalf("lost prompt/response linkage: %q %q %v", gotPrompt, gotResponse, err)
	}
	if n, e := s.DrainUserPrompts(ctx, p); e != nil || n != 1 {
		t.Fatalf("background recording: %d %v", n, e)
	}
	if n, e := s.DrainUserPrompts(ctx, p); e != nil || n != 0 {
		t.Fatalf("background duplicate: %d %v", n, e)
	}
	if err = owner.QueryRow(ctx, `SELECT prompt FROM memory_user_prompts WHERE retrieval_id=$1`, receipt.ID).Scan(&gotPrompt); err != nil || gotPrompt != prompt {
		t.Fatalf("prompt not recorded: %q %v", gotPrompt, err)
	}
	// A prompt is recorded even if generation fails and no bot response is sent.
	if _, err = s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "no-response", Session: session, Prompt: "Also add logging to it"}); err != nil {
		t.Fatal(err)
	}
	if n, e := s.DrainUserPrompts(ctx, p); e != nil || n != 1 {
		t.Fatalf("orphan prompt lost: %d %v", n, e)
	}
	if _, err = s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "session-only", Session: session}); err != nil {
		t.Fatal(err)
	}
	if n, e := s.DrainUserPrompts(ctx, p); e != nil || n != 0 {
		t.Fatalf("invented empty user prompt: %d %v", n, e)
	}
}

func TestResponseReceiptIsSessionBound(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "receipt-scope", User: "alice", Agent: "bot"}
	session := uuid.NewString()
	receipt, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "user", Session: session, Prompt: "Build signup handler"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		principal       m.Principal
		session, prompt string
	}{
		{"other session", p, uuid.NewString(), ""},
		{"other user", m.Principal{Tenant: p.Tenant, User: "bob", Agent: p.Agent}, session, ""},
		{"mismatched prompt", p, session, "Plan a holiday"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, e := ingestAndProcess(t, s, ctx, tc.principal, m.IngestRequest{Key: tc.name, Session: tc.session, Prompt: tc.prompt, RetrievalID: receipt.ID, Response: "answer"})
			if e == nil {
				t.Fatal("invalid receipt association accepted")
			}
		})
	}
	// Failed claims leave the durable prompt available only to its owner.
	other := m.Principal{Tenant: p.Tenant, User: "bob", Agent: p.Agent}
	if n, e := s.DrainUserPrompts(ctx, other); e != nil || n != 0 {
		t.Fatalf("prompt queue crossed principals: %d %v", n, e)
	}
}
