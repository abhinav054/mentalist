package store

import (
	"context"
	"testing"
	"time"

	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
)

func TestRetrievalTaskDetection(t *testing.T) {
	receipt := retrievalReceipt{TaskPrompt: "Build a signup handler with input validation", TaskMessage: "Add validation to the signup handler"}
	for _, tc := range []struct {
		prompt string
		same   bool
	}{
		{receipt.TaskPrompt, true},
		{"  " + receipt.TaskMessage + "  ", true},
		{"Also add rate limiting to the signup handler", true},
		{"Can you improve it?", true},
		{"New task: build another signup handler", false},
		{"Plan a holiday in Japan", false},
		{"", true},
	} {
		if got := sameRetrievalTask(tc.prompt, receipt); got != tc.same {
			t.Errorf("%q: same=%v, want %v", tc.prompt, got, tc.same)
		}
	}
}

func TestOmitPreviouslyAttachedMemories(t *testing.T) {
	state := m.NewState(m.DefaultConfig(), time.Now())
	original := m.Match{Answer: m.Answer{ID: "one", Text: "Use input validation", Model: "model", State: state}}
	attachment := m.AttachedMemory{AnswerID: "one", RetrievalID: "original-receipt"}
	attached := map[string]m.AttachedMemory{attachmentKey(original): attachment}
	repeated := original
	repeated.Answer.Version++
	repeated.Answer.State.Retrievals++
	repeated.Answer.State.Status = "reinforced"
	repeated.Answer.State.Confidence = .95
	ret := m.Retrieval{Matches: []m.Match{repeated}}
	omitAttached(&ret, attached)
	if len(ret.Matches) != 0 || len(ret.AlreadyAttached) != 1 || ret.AlreadyAttached[0] != attachment || ret.Status != "memory_already_attached" {
		t.Fatalf("repeated content returned: %+v", ret)
	}
	fresh := original
	fresh.Answer.ID = "two"
	ret = m.Retrieval{Matches: []m.Match{original, fresh}}
	omitAttached(&ret, attached)
	if len(ret.Matches) != 1 || ret.Matches[0].Answer.ID != "two" || len(ret.AlreadyAttached) != 1 || ret.Status != "" {
		t.Fatalf("mixed delivery: %+v", ret)
	}
	changed := original
	changed.Answer.State.PartialCorrections = []string{"Handle empty input"}
	ret = m.Retrieval{Matches: []m.Match{changed}}
	omitAttached(&ret, attached)
	if len(ret.Matches) != 1 || len(ret.AlreadyAttached) != 0 {
		t.Fatal("new correction was suppressed")
	}
}

func TestTaskRetrievalAttachments(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "attachments", User: "user", Agent: "agent"}
	session := uuid.NewString()
	prompt := "Build a signup handler with input validation"
	_, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "source", Session: session, Prompt: prompt, Response: "Check input before creating an account"})
	if err != nil {
		t.Fatal(err)
	}
	retrieve := func(key, message, sessionID string) m.Retrieval {
		t.Helper()
		ret, e := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: key, Session: sessionID, Prompt: message})
		if e != nil {
			t.Fatal(e)
		}
		return ret
	}
	first := retrieve("first", prompt, session)
	if len(first.Matches) != 1 || first.TaskID == "" {
		t.Fatalf("missing first attachment: %+v", first)
	}
	for _, tc := range []struct{ key, prompt string }{
		{"again", prompt},
		{"followup", "Also add rate limiting to the signup handler"},
	} {
		ret := retrieve(tc.key, tc.prompt, session)
		if ret.TaskID != first.TaskID || len(ret.Matches) != 0 || len(ret.SessionExamples) != 0 || len(ret.AlreadyAttached) != 1 || ret.AlreadyAttached[0].RetrievalID != first.ID || ret.Context != "Memory already attached." {
			t.Fatalf("duplicate memory returned: %+v", ret)
		}
		retry := retrieve(tc.key, tc.prompt, session)
		if retry.ID != ret.ID || retry.Context != ret.Context {
			t.Fatal("retry changed receipt")
		}
	}
	// A response using an attached-memory receipt still has dependent evidence.
	turn, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "followup-turn", Session: session, Prompt: "Also add rate limiting to the signup handler", Response: "Added rate limiting"})
	if err != nil {
		t.Fatal(err)
	}
	var influenced bool
	var ids []string
	if err = owner.QueryRow(ctx, `SELECT memory_influenced,retrieved_memory_ids FROM memory_interactions WHERE id=$1`, turn.InteractionID).Scan(&influenced, &ids); err != nil || !influenced || len(ids) != 1 || ids[0] != first.Matches[0].Answer.ID {
		t.Fatalf("attached receipt lost attribution: %v %v %v", influenced, ids, err)
	}
	otherSession := retrieve("other-session", prompt, uuid.NewString())
	if len(otherSession.Matches) == 0 || len(otherSession.AlreadyAttached) != 0 || otherSession.TaskID == first.TaskID {
		t.Fatal("attachment crossed sessions")
	}
	newTask := retrieve("new-task", "New task: review the signup handler", session)
	if len(newTask.Matches) == 0 || len(newTask.AlreadyAttached) != 0 || newTask.TaskID == first.TaskID {
		t.Fatal("attachment crossed tasks")
	}
	var state m.State
	state, err = s.Replay(ctx, p, session, first.Matches[0].Answer.ID, time.Now())
	if err != nil || state.Retrievals != 3 {
		t.Fatalf("duplicate deliveries counted as retrievals: %+v %v", state, err)
	}
}

func TestUndeliveredMemoryIsNotAttached(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "attachment-budget", User: "user", Agent: "agent"}
	session := uuid.NewString()
	prompt := "Build a signup handler"
	if _, err := ingestAndProcess(t, s, ctx, p, m.IngestRequest{Key: "seed", Session: session, Prompt: prompt, Response: "Validate all fields before creating the account"}); err != nil {
		t.Fatal(err)
	}
	small, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "too-small", Session: session, Prompt: prompt, TokenBudget: 128})
	if err != nil || len(small.Matches) != 0 {
		t.Fatalf("expected budget exclusion: %+v %v", small, err)
	}
	larger, err := s.RetrieveMemories(ctx, p, m.RetrieveRequest{Key: "large-enough", Session: session, Prompt: prompt, TokenBudget: 2048})
	if err != nil || larger.TaskID != small.TaskID || len(larger.Matches) != 1 || len(larger.AlreadyAttached) != 0 {
		t.Fatalf("undelivered memory treated as attached: %+v %v", larger, err)
	}
}
