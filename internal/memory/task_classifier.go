package memory

import (
	"context"
	"regexp"
	"strings"
	"unicode"
)

var (
	hypotheticalCue = regexp.MustCompile(`(?i)^(?:if|suppose|imagine|hypothetically|what if)\b`)
	verificationCue = regexp.MustCompile(`(?i)\b(?:check|verify|confirm|see) (?:whether|if)\b`)
	newTaskCue      = regexp.MustCompile(`(?i)\b(?:new task|different task|unrelated question|change of (?:topic|subject)|switch(?:ing)? (?:topics|gears)|forget (?:that|the previous task)|instead,? (?:help|tell|write|build))\b`)
	repairCue       = regexp.MustCompile(`(?i)\b(?:you (?:missed|forgot|omitted)|you (?:did not|didn't|didn’t) (?:include|add|handle|implement)|(?:it|this|that) (?:still )?(?:does not|doesn't|doesn’t|is not|isn't|isn’t) (?:work|working|correct)|(?:it|this|that) (?:still )?(?:fails|crashes|breaks)|still (?:fails|broken|missing)|(?:fix|address) (?:the|this|that) (?:bug|error|issue)|missing (?:the |a |an )?(?:validation|handling|test|requirement)|not what i (?:asked|requested)|i asked (?:you )?(?:for|to))\b`)
	continuationCue = regexp.MustCompile(`(?i)\b(?:also|additionally|in addition|extend|enhance|improve|expand|continue|follow up|follow-up|same task|same (?:function|file|report|plan)|on top of that)\b`)
	referenceCue    = regexp.MustCompile(`(?i)\b(?:it|this|that|these|those|the same)\b`)
	workCue         = regexp.MustCompile(`(?i)\b(?:add|include|implement|handle|support|fix|update|change|remove|replace|use|make|rewrite|improve|extend|expand|cover|test)\b`)
	instructionCue  = regexp.MustCompile(`(?i)^(?:(?:please|instead|actually)[, ]+|(?:can|could|would) you (?:please )?)*(?:add|include|implement|handle|support|fix|update|change|remove|replace|use|make|rewrite|improve|extend|expand|cover|test)\b`)
	taskWords       = regexp.MustCompile(`[\pL\pN_]+(?:[./-][\pL\pN_]+)*`)
)

// DetectTask compares a user message with a prior task without equating topic
// similarity with correctness. Explicit task switches take precedence over overlap.
func DetectTask(message string, turn ConversationTurn) TaskMatch {
	if newTaskCue.MatchString(message) {
		return TaskMatch{Relation: "new_task", Confidence: .95, Reason: "explicit task switch"}
	}
	shared := sharedTaskWords(message, turn.TaskPrompt+" "+turn.Prompt+" "+turn.Response)
	if shared >= 2 {
		return TaskMatch{Relation: "same_task", Confidence: .85, Reason: "multiple shared task terms"}
	}
	if repairCue.MatchString(message) && (referenceCue.MatchString(message) || strings.Contains(strings.ToLower(message), "you ") || strings.Contains(strings.ToLower(message), "i asked")) {
		return TaskMatch{Relation: "same_task", Confidence: .85, Reason: "repair refers to preceding work"}
	}
	if workCue.MatchString(message) && referenceCue.MatchString(message) {
		return TaskMatch{Relation: "same_task", Confidence: .8, Reason: "work request refers to preceding output"}
	}
	if continuationCue.MatchString(message) && (shared > 0 || referenceCue.MatchString(message)) {
		return TaskMatch{Relation: "same_task", Confidence: .8, Reason: "continuation with task reference"}
	}
	return TaskMatch{Relation: "uncertain", Confidence: .4, Reason: "insufficient task evidence"}
}

// Common conversational and action words must not connect otherwise unrelated tasks.
var taskStopWords = func() map[string]bool {
	words := `a an the i we you he she it this that these those my our your their is are was were be been being do does did don t doesn didn can could would should will have has had to of for from in on at by with as and or but not no now then also please thanks thank add include implement handle support fix update change remove replace use make write rewrite improve extend expand cover test task work works working answer response function file report plan help me us more some all`
	result := map[string]bool{}
	for _, word := range strings.Fields(words) {
		result[word] = true
	}
	return result
}()

func sharedTaskWords(message, previous string) int {
	terms := func(text string) map[string]bool {
		result := map[string]bool{}
		for _, word := range taskWords.FindAllString(strings.ToLower(text), -1) {
			if !taskStopWords[word] && len([]rune(word)) > 2 && strings.IndexFunc(word, unicode.IsLetter) >= 0 {
				result[word] = true
			}
		}
		return result
	}
	old := terms(previous)
	count := 0
	for word := range terms(message) {
		if old[word] {
			count++
		}
	}
	return count
}

// ClassifyConversation uses recent history to recognize repair requests that do not
// explicitly say "wrong". It never treats the new agent response as a correction.
func (rules Rules) ClassifyConversation(ctx context.Context, message string, turns []ConversationTurn) (Feedback, error) {
	if len(turns) == 0 {
		return rules.Classify(ctx, message, "", "")
	}
	target := turns[0]
	task := DetectTask(message, target)
	if target.TaskID != "" {
		task = TaskMatch{ID: target.TaskID, Relation: "same_task", Confidence: 1, Reason: "persisted task membership"}
	}
	// Only a lexical task reference can reach past the latest turn. Bare
	// references such as "fix it" stay attached to the latest output.
	targetText := func(turn ConversationTurn) string {
		if turn.TaskID != "" {
			return turn.Prompt
		}
		return turn.TaskPrompt + " " + turn.Prompt
	}
	if (target.TaskID != "" && !referenceCue.MatchString(message)) || task.Relation == "uncertain" || (task.Relation == "same_task" && !referenceCue.MatchString(message) && sharedTaskWords(message, targetText(target)) < 2) {
		best := sharedTaskWords(message, targetText(target))
		for _, candidate := range turns[1:] {
			score := sharedTaskWords(message, targetText(candidate))
			if score >= 2 && score > best {
				candidateTask := DetectTask(message, candidate)
				if candidateTask.Relation == "same_task" {
					target, task, best = candidate, candidateTask, score
				}
			}
		}
	}
	f, err := rules.Classify(ctx, message, target.Interaction, target.Answer)
	if err != nil {
		return f, err
	}
	if target.TaskID != "" {
		task.ID = target.TaskID
		task.Relation = "same_task"
	}
	f.Task = &task
	if task.Relation == "new_task" {
		f.Type, f.Replacement, f.Temporal = "unrelated", "", false
	} else if task.Relation == "same_task" {
		switch {
		case verificationCue.MatchString(message):
			f.Type, f.Replacement = "clarification", ""
		case repairCue.MatchString(message) && !hypotheticalCue.MatchString(strings.TrimSpace(message)):
			// A repair instruction identifies a defect, but is not a corrected answer.
			// Preserve it as a partial correction without manufacturing a replacement.
			f.Type, f.Replacement, f.Confidence = "partial_correction", strings.TrimSpace(message), task.Confidence
		case f.Type == "explicit_correction" && instructionCue.MatchString(f.Replacement):
			f.Type, f.Confidence = "partial_correction", task.Confidence
		case f.Type == "unrelated" && (continuationCue.MatchString(message) || workCue.MatchString(message)):
			f.Type = "additional_context"
		}
	} else if f.Type == "explicit_correction" && instructionCue.MatchString(f.Replacement) {
		// Even without a confident task match, an imperative must not become a
		// high-confidence replacement answer merely because it follows "Correction:".
		f.Type, f.Confidence = "partial_correction", .6
	}
	setFeedbackAction(&f)
	return f, nil
}
