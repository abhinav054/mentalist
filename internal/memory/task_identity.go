package memory

import (
	"context"
	"strings"
)

// TaskProfile is one persisted task summary, rather than an arbitrary prior turn.
// Candidates are newest first; Similarity compares the message to the task anchor.
type TaskProfile struct {
	ID         string
	Prompt     string
	LastPrompt string
	Similarity float64
}

// SelectTask returns an existing identity only when continuity is established.
// An empty ID instructs the store to allocate a new task, including on ambiguity.
func SelectTask(message string, tasks []TaskProfile) TaskMatch {
	fresh := TaskMatch{Relation: "new_task", Confidence: 1, Reason: "no established task"}
	if len(tasks) == 0 {
		return fresh
	}
	if newTaskCue.MatchString(message) {
		fresh.Reason = "explicit task switch"
		return fresh
	}
	current := tasks[0]
	same := func(t TaskProfile, confidence float64, reason string) TaskMatch {
		return TaskMatch{ID: t.ID, Relation: "same_task", Confidence: confidence, Reason: reason}
	}
	if strings.TrimSpace(message) == "" {
		return same(current, 1, "session context for active task")
	}
	// Named returns to older tasks override the current task's broad topic.
	best, terms := 0, 0
	for i, t := range tasks {
		if Canonical(message) == Canonical(t.Prompt) || Canonical(message) == Canonical(t.LastPrompt) {
			return same(t, 1, "existing task message")
		}
		count := sharedTaskWords(message, t.Prompt+" "+t.LastPrompt)
		if count > terms {
			best, terms = i, count
		}
	}
	if terms >= 2 {
		return same(tasks[best], .85, "named task reference")
	}
	turn := ConversationTurn{Prompt: current.LastPrompt, TaskPrompt: current.Prompt}
	if match := DetectTask(message, turn); match.Relation == "same_task" {
		match.ID = current.ID
		return match
	}
	f, _ := (Rules{}).Classify(context.Background(), message, "", "")
	switch f.Type {
	case "acceptance", "disagreement", "explicit_correction", "partial_correction", "preference_update", "state_update", "formatting", "regenerate":
		return same(current, .8, "feedback on active task")
	}
	bestScore, runner, target := -1.0, -1.0, 0
	for i, t := range tasks {
		if t.Similarity > bestScore {
			runner, bestScore, target = bestScore, t.Similarity, i
		} else if t.Similarity > runner {
			runner = t.Similarity
		}
	}
	if bestScore >= .72 && bestScore-runner >= .08 {
		return same(tasks[target], bestScore, "semantic task summary match")
	}
	fresh.Confidence = .6
	fresh.Reason = "no unambiguous existing task match"
	return fresh
}
