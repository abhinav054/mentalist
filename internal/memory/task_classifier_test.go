package memory

import (
	"context"
	"testing"
	"time"
)

func TestConversationFeedback(t *testing.T) {
	signup := ConversationTurn{Interaction: "signup-turn", Answer: "signup-answer", Prompt: "Build a signup handler with input validation", TaskPrompt: "Build a signup handler with input validation", Response: "Created the signup handler."}
	type testCase struct {
		name, message, kind, relation, target string
		turns                                 []ConversationTurn
	}
	cases := []testCase{
		{"missing requirement", "You missed input validation; add it to the signup handler.", "partial_correction", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"repair question", "It still doesn't work; can you handle empty input?", "partial_correction", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"hypothetical failure", "If it still fails, add logging to it", "additional_context", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"verify possible failure", "Can you check whether it still fails?", "clarification", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"failure report", "It crashes when the input is empty.", "partial_correction", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"extra work", "Also add rate limiting to the signup handler.", "additional_context", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"deictic extra work", "Can you add logging to it?", "additional_context", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"format is neutral", "Make it shorter.", "formatting", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"clarification is neutral", "Why does the signup handler need validation?", "clarification", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"explicit switch", "New task: build another signup handler.", "unrelated", "new_task", signup.Interaction, []ConversationTurn{signup}},
		{"unrelated", "Write a holiday itinerary for Japan", "unrelated", "uncertain", signup.Interaction, []ConversationTurn{signup}},
		{"instruction is not answer", "Correction: add input validation to the signup handler", "partial_correction", "same_task", signup.Interaction, []ConversationTurn{signup}},
		{"direct factual correction", "Correction: Azure.", "explicit_correction", "uncertain", signup.Interaction, []ConversationTurn{signup}},
		{"acceptance", "Yes, that's correct.", "acceptance", "uncertain", signup.Interaction, []ConversationTurn{signup}},
	}
	unrelated := ConversationTurn{Interaction: "travel-turn", Answer: "travel-answer", Prompt: "Plan a holiday in Japan", Response: "Visit Tokyo."}
	cases = append(cases,
		testCase{"return to older task", "You missed input validation in the signup handler", "partial_correction", "same_task", signup.Interaction, []ConversationTurn{unrelated, signup}},
		testCase{"pronoun targets latest", "You missed something; fix it", "partial_correction", "same_task", unrelated.Interaction, []ConversationTurn{unrelated, signup}},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := (Rules{}).ClassifyConversation(context.Background(), tc.message, tc.turns)
			if err != nil {
				t.Fatal(err)
			}
			if f.Type != tc.kind || f.Task == nil || f.Task.Relation != tc.relation || f.Interaction != tc.target {
				t.Fatalf("unexpected classification: %+v, task=%+v", f, f.Task)
			}
			if f.Type == "partial_correction" && (f.CorrectionScope != "partial" || f.RecommendedAction != "dispute") {
				t.Fatalf("repair must not supersede: %+v", f)
			}
		})
	}
}

func TestRepairDoesNotManufactureReplacement(t *testing.T) {
	turn := ConversationTurn{Interaction: "i", Answer: "a", Prompt: "Build signup handler", Response: "Implemented signup handler"}
	f, err := (Rules{}).ClassifyConversation(context.Background(), "You forgot validation; add it", []ConversationTurn{turn})
	if err != nil {
		t.Fatal(err)
	}
	state := NewState(DefaultConfig(), time.Now())
	if _, err = state.Apply(DefaultConfig(), f, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if state.Status != "disputed" || state.SupersededBy != "" || len(state.PartialCorrections) != 1 || state.Positive != 0 {
		t.Fatalf("unexpected repair state: %+v", state)
	}
	f, err = (Rules{}).ClassifyConversation(context.Background(), "Also add logging to it", []ConversationTurn{turn})
	if err != nil {
		t.Fatal(err)
	}
	neutral := NewState(DefaultConfig(), time.Now())
	if event, err := neutral.Apply(DefaultConfig(), f, time.Now(), false); err != nil || event != "" || neutral.Corrections != 0 {
		t.Fatalf("extension counted as correction: %+v, %q, %v", neutral, event, err)
	}
}

func TestConversationWithoutHistory(t *testing.T) {
	f, err := (Rules{}).ClassifyConversation(context.Background(), "You missed validation", nil)
	if err != nil || f.Interaction != "" || f.Answer != "" || f.Type != "unrelated" {
		t.Fatalf("invented history: %+v, %v", f, err)
	}
}
