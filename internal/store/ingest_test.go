package store

import (
	"context"
	"encoding/json"
	"fmt"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
	"sync"
	"testing"
	"time"
)

func TestAutomaticIngestion(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "auto", User: "alice", Agent: "agent"}
	session := uuid.NewString()
	first := m.IngestRequest{Key: "first", Session: session, Prompt: "Which cloud provider do we use?", Response: "AWS"}
	stored, err := ingestAndProcess(t, s, ctx, p, first)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := ingestAndProcess(t, s, ctx, p, first)
	if err != nil || retry != stored {
		t.Fatal("retry", retry, err)
	}
	var answerID, groupID string
	if err = owner.QueryRow(ctx, `SELECT answer_id,group_id FROM memory_answer_evidence e JOIN memory_answers a ON a.id=e.answer_id WHERE interaction_id=$1`, stored.InteractionID).Scan(&answerID, &groupID); err != nil {
		t.Fatal(err)
	}
	independent := first
	independent.Key = "independent"
	independent.Session = uuid.NewString()
	second, err := ingestAndProcess(t, s, ctx, p, independent)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Replay(ctx, p, session, answerID, time.Now())
	if err != nil || state.Confirmations != 1 || state.Positive != s.Config.Independent || state.Status != "provisional" {
		t.Fatal("independent reinforcement", state, err)
	}
	confirm := m.IngestRequest{Key: "confirm", Session: session, Prompt: "Yes, that's correct.", Response: "Thank you."}
	if _, err = ingestAndProcess(t, s, ctx, p, confirm); err != nil {
		t.Fatal(err)
	}
	state, _ = s.Replay(ctx, p, session, answerID, time.Now())
	if state.PositiveCount != 1 || state.Status != "active" {
		t.Fatal("automatic confirmation", state)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err = s.Drain(ctx, p, independent.Session); err != nil {
		t.Fatal(err)
	}
	state, _ = s.Replay(ctx, p, session, answerID, time.Now())
	if state.ImplicitCount == 0 {
		t.Fatal("implicit acceptance not scheduled")
	}
	correction := m.IngestRequest{Key: "correct", Session: independent.Session, Prompt: "That's incorrect. We migrated to Azure.", Response: "Understood, Azure is the provider."}
	corrected, err := ingestAndProcess(t, s, ctx, p, correction)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ingestAndProcess(t, s, ctx, p, correction)
	if err != nil || again != corrected {
		t.Fatal("correction retry", again, err)
	}
	state, _ = s.Replay(ctx, p, session, answerID, time.Now())
	if state.Status != "superseded" || state.SupersededBy == "" || state.ImplicitCount != 0 {
		t.Fatal("automatic correction", state)
	}
	confirmReplacement := m.IngestRequest{Key: "confirm-replacement", Session: independent.Session, Prompt: "Yes, that's correct.", Response: "Thanks."}
	if _, err = ingestAndProcess(t, s, ctx, p, confirmReplacement); err != nil {
		t.Fatal(err)
	}
	next, err := s.Replay(ctx, p, session, state.SupersededBy, time.Now())
	if err != nil || next.PositiveCount != 2 {
		t.Fatal("confirmation did not target replacement", next, err)
	}
	ret, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "memories", Session: independent.Session, Prompt: first.Prompt, TokenBudget: 4096})
	if err != nil || len(ret.Matches) != 1 || ret.Matches[0].Answer.Text != "We migrated to Azure." || ret.Matches[0].Prompt != first.Prompt || len(ret.SessionExamples) != 3 {
		t.Fatal("retrieval", ret, err)
	}
	var count int
	err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_interactions WHERE tenant_id='auto'`).Scan(&count)
	if err != nil || count != 5 {
		t.Fatal("feedback turns must be stored once", count, err)
	}
	err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_groups WHERE tenant_id='auto'`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatal("feedback acknowledgments must not become memories", count, err)
	}
	// Both the original and correction's actual agent response are preserved, not synthetic feedback interactions.
	var response string
	if err = owner.QueryRow(ctx, `SELECT response FROM memory_interactions WHERE id=$1`, corrected.InteractionID).Scan(&response); err != nil || response != correction.Response {
		t.Fatal("raw response lost", response, err)
	}
	// New sessions cannot accidentally correct somebody else's preceding answer.
	if _, err = ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "orphan-correction", Session: uuid.NewString(), Prompt: "That's incorrect. GCP.", Response: "Okay."}); err != nil {
		t.Fatal(err)
	}
	var target string
	if err = owner.QueryRow(ctx, `SELECT interaction_id FROM memory_feedback WHERE kind='explicit_correction'`).Scan(&target); err != nil || target != second.InteractionID {
		t.Fatal("wrong correction target", target, err)
	}
}
func TestAutomaticReceiptAndFollowups(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "receipt", User: "alice", Agent: "agent"}
	session := uuid.NewString()
	base := m.IngestRequest{Key: "initial", Session: session, Prompt: "Which cloud provider do we use?", Response: "AWS"}
	first, err := ingestAndProcess(t, s, ctx, p, base)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err = owner.QueryRow(ctx, `SELECT answer_id FROM memory_answer_evidence WHERE interaction_id=$1`, first.InteractionID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ret, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "retrieve", Session: session, Prompt: base.Prompt})
	if err != nil || len(ret.Matches) != 1 {
		t.Fatal(ret, err)
	}
	base.Key = "memory-influenced"
	out, err := ingestAndProcess(t, s, ctx, p, base)
	if err != nil {
		t.Fatal(err)
	}
	var influenced bool
	var used []string
	if err = owner.QueryRow(ctx, `SELECT memory_influenced,retrieved_memory_ids FROM memory_interactions WHERE id=$1`, out.InteractionID).Scan(&influenced, &used); err != nil || !influenced || len(used) != 1 {
		t.Fatal("receipt not inferred", influenced, used, err)
	}
	st, _ := s.Replay(ctx, p, session, id, time.Now())
	if st.Positive > s.Config.Independent*.2*.1+.00001 {
		t.Fatal("self reinforcement loop", st)
	}
	if _, err = ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "why", Session: session, Prompt: "Why did you choose that?", Response: "Here is the rationale."}); err != nil {
		t.Fatal(err)
	}
	st, _ = s.Replay(ctx, p, session, id, time.Now())
	if st.Corrections != 0 {
		t.Fatal("followup downgraded answer")
	}
	// Session-only context also counts as memory influence even when semantic search has no hits.
	s.Config.MinSimilarity = 1
	_, err = s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "session-context", Session: session, Prompt: "Azure"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "from-session-context", Session: session, Prompt: "Azure", Response: "Azure"})
	if err != nil {
		t.Fatal(err)
	}
	if err = owner.QueryRow(ctx, `SELECT memory_influenced FROM memory_interactions WHERE id=$1`, turn.InteractionID).Scan(&influenced); err != nil || !influenced {
		t.Fatal("session context influence missing", err)
	}
}
func TestConcurrentAutomaticIngestion(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "parallel-auto", User: "user", Agent: "agent"}
	session := uuid.NewString()
	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: fmt.Sprint("turn-", i), Session: session, Prompt: "Which cloud provider do we use?", Response: "AWS"})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	if _, err := s.DrainIngest(ctx, p, session); err != nil {
		t.Fatal(err)
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	var count int
	err := owner.QueryRow(ctx, `SELECT count(*) FROM memory_groups WHERE tenant_id='parallel-auto'`).Scan(&count)
	if err != nil || count != 1 {
		t.Fatal("duplicate groups", count, err)
	}
	var raw []byte
	if err = owner.QueryRow(ctx, `SELECT state FROM memory_answers WHERE tenant_id='parallel-auto'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var st m.State
	json.Unmarshal(raw, &st)
	if st.Confirmations != 0 {
		t.Fatal("same session treated as independent", st)
	}
}

func TestSessionOnlyRetrieval(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "session-only", User: "user", Agent: "agent"}
	session := uuid.NewString()
	input := m.IngestRequest{Key: "session-turn", Session: session, Prompt: "How should we deploy?", Response: "Use the staging pipeline."}
	if _, err := ingestAndProcess(t, s, ctx, p, input); err != nil {
		t.Fatal(err)
	}
	ret, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "session-query", Session: session})
	if err != nil || len(ret.Matches) != 1 || len(ret.SessionExamples) != 1 || ret.Context == "" || ret.Matches[0].Score.Similarity != 0 {
		t.Fatal(ret, err)
	}
	other, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "other-session", Session: uuid.NewString()})
	if err != nil || len(other.Matches) != 0 || len(other.SessionExamples) != 0 {
		t.Fatal("session-only results escaped session", other, err)
	}
}

func TestAutomaticFeedbackIsAtomic(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "rollback", User: "user", Agent: "agent"}
	session := uuid.NewString()
	first, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "first", Session: session, Prompt: "Which cloud provider do we use?", Response: "AWS"})
	if err != nil {
		t.Fatal(err)
	}
	var answerID string
	if err = owner.QueryRow(ctx, `SELECT answer_id FROM memory_answer_evidence WHERE interaction_id=$1`, first.InteractionID).Scan(&answerID); err != nil {
		t.Fatal(err)
	}
	_, err = owner.Exec(ctx, `CREATE FUNCTION reject_feedback_test() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated feedback write failure'; END $$; CREATE TRIGGER reject_feedback_test BEFORE INSERT ON memory_feedback FOR EACH ROW EXECUTE FUNCTION reject_feedback_test()`)
	if err != nil {
		t.Fatal(err)
	}
	correction := m.IngestRequest{Key: "correction", Session: session, Prompt: "Correction: Azure.", Response: "Understood."}
	if _, err = ingestAndProcess(t, s, ctx, p, correction); err == nil {
		t.Fatal("expected transaction failure")
	}
	var count int
	if err = owner.QueryRow(ctx, `SELECT count(*) FROM memory_interactions WHERE idempotency_key='correction'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("partial raw turn committed", count, err)
	}
	st, err := s.Replay(ctx, p, session, answerID, time.Now())
	if err != nil || st.Status != "provisional" || st.Negative != 0 {
		t.Fatal("partial score committed", st, err)
	}
	if _, err = owner.Exec(ctx, `DROP TRIGGER reject_feedback_test ON memory_feedback; DROP FUNCTION reject_feedback_test()`); err != nil {
		t.Fatal(err)
	}
	if _, err = ingestAndProcess(t, s, ctx, p, correction); err != nil {
		t.Fatal("retry after rollback failed", err)
	}
}

func TestDomainNeutralIdentity(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "identity", User: "alice", Agent: "agent"}
	ingest := func(prompt, response string) (string, string) {
		t.Helper()
		result, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: uuid.NewString(), Session: uuid.NewString(), Prompt: prompt, Response: response})
		if err != nil {
			t.Fatal(err)
		}
		var group, answer string
		err = owner.QueryRow(ctx, `SELECT a.group_id,a.id FROM memory_answer_evidence e JOIN memory_answers a ON a.id=e.answer_id WHERE e.interaction_id=$1 AND e.kind='generated'`, result.InteractionID).Scan(&group, &answer)
		if err != nil {
			t.Fatal(err)
		}
		return group, answer
	}
	// The fixture deliberately gives these texts identical vectors. Similarity
	// must not override distinctions in identity or answer wording.
	groups := map[string]bool{}
	for _, prompt := range []string{"Which database stores orders?", "What database stores orders?", "US", "us", "Ready?", "Ready."} {
		group, _ := ingest(prompt, "Example")
		if groups[group] {
			t.Fatalf("distinct prompt merged: %q", prompt)
		}
		groups[group] = true
	}
	var originalGroup, originalAnswer string
	answers := map[string]bool{}
	for _, response := range []string{"Vendor X", "vendor x", "Vendor X.", "We migrated to Vendor X", "Do not use Vendor X"} {
		group, answer := ingest("Where are records stored?", response)
		if originalGroup == "" {
			originalGroup, originalAnswer = group, answer
		}
		if group != originalGroup || answers[answer] {
			t.Fatalf("incorrect answer identity for %q", response)
		}
		answers[answer] = true
	}
	group, answer := ingest("Where are records stored?", "  Vendor X\n")
	if group != originalGroup || answer != originalAnswer {
		t.Fatal("surrounding whitespace prevented reinforcement")
	}
	group, answer = ingest("Where is the café?", "café")
	normalizedGroup, normalizedAnswer := ingest("Where is the cafe\u0301?", "cafe\u0301")
	if group != normalizedGroup || answer != normalizedAnswer {
		t.Fatal("Unicode normalization prevented reinforcement")
	}
}
