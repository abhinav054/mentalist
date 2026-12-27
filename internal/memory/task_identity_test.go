package memory

import "testing"

func TestSelectPersistentTask(t *testing.T) {
	signup := TaskProfile{ID: "signup", Prompt: "Build signup handler with input validation", LastPrompt: "Add signup rate limiting", Similarity: .35}
	travel := TaskProfile{ID: "travel", Prompt: "Plan a holiday in Japan", LastPrompt: "Include Tokyo", Similarity: .3}
	cases := []struct {
		name, message, id string
		tasks             []TaskProfile
	}{
		{"first message", "Build signup handler", "", nil},
		{"followup", "Also add logging to it", "signup", []TaskProfile{signup, travel}},
		{"correction", "You missed input validation in the signup handler", "signup", []TaskProfile{travel, signup}},
		{"pronoun", "You missed something; fix it", "travel", []TaskProfile{travel, signup}},
		{"explicit switch", "New task: build signup handler", "", []TaskProfile{signup, travel}},
		{"different topic", "Describe ocean tides", "", []TaskProfile{signup, travel}},
		{"acceptance", "That is correct", "travel", []TaskProfile{travel, signup}},
		{"session context", "", "travel", []TaskProfile{travel, signup}},
		{"factual correction", "Correction: Azure.", "signup", []TaskProfile{signup, travel}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectTask(tc.message, tc.tasks)
			if got.ID != tc.id {
				t.Fatalf("%+v", got)
			}
			if tc.id == "" && got.Relation != "new_task" {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestSelectTaskSemanticMargin(t *testing.T) {
	tasks := []TaskProfile{{ID: "travel", Prompt: "holiday in Japan", Similarity: .1}, {ID: "signup", Prompt: "account creation", Similarity: .89}}
	if got := SelectTask("enrollment guardrails", tasks); got.ID != "signup" {
		t.Fatalf("%+v", got)
	}
	tasks[0].Similarity = .88
	if got := SelectTask("enrollment guardrails", tasks); got.ID != "" || got.Relation != "new_task" {
		t.Fatalf("ambiguity reused a task: %+v", got)
	}
}

func TestClassifyKnownTaskMembership(t *testing.T) {
	turn := ConversationTurn{TaskID: "persisted", Interaction: "i", Answer: "a", Prompt: "Create account flow"}
	f, err := (Rules{}).ClassifyConversation(t.Context(), "Explain enrollment safeguards", []ConversationTurn{turn})
	if err != nil || f.Task.ID != "persisted" || f.Task.Relation != "same_task" {
		t.Fatalf("%+v %v", f, err)
	}
}
