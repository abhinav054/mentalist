package memory

import (
	"context"
	"regexp"
	"strings"
)

// Rules recognizes explicit English feedback without an external model. Unrecognized
// text remains unrelated; the Classifier interface supports richer contextual models.
type Rules struct{}

type feedbackRule struct {
	kind    string
	pattern *regexp.Regexp
}

// Order matters: corrections and mixed feedback must win over positive wording.
// Capturing groups retain the original spelling of replacement text.
var feedbackRules = []feedbackRule{
	{"unrelated", regexp.MustCompile(`(?is)^no,? (?:thanks|thank you)[.!\s]*$`)},
	{"partial_correction", regexp.MustCompile(`(?is)^(?:partially incorrect|partial correction|small correction|one correction|mostly correct,? but|yes,? but|that(?:'|’)s mostly correct,? but)\b\s*[:;,.-]?\s*(.*)$`)},
	{"explicit_correction", regexp.MustCompile(`(?is)^(?:correction|the correct answer is|the correct value is)\b\s*:?\s*(.*)$`)},
	{"explicit_correction", regexp.MustCompile(`(?is)^(?:that(?:'|’)s (?:incorrect|wrong)|that is (?:incorrect|wrong)|you(?:'|’)re (?:incorrect|wrong)|your answer is (?:incorrect|wrong)|no,? that(?:'|’)s (?:incorrect|wrong))\s*[.!:;,—-]\s*(.*)$`)},
	{"explicit_correction", regexp.MustCompile(`(?is)^no[,!:]\s*actually[, ]+(.+)$`)},
	{"preference_update", regexp.MustCompile(`(?is)^(?:i (?:now prefer|have changed my preference to)|my preference (?:is now|has changed to)|from now on,? i prefer)\s+(.+)$`)},
	{"state_update", regexp.MustCompile(`(?is)^(?:(?:we|i) (?:(?:now|currently) use|(?:have )?(?:migrated|switched|moved) to)|(?:our|my) .+? is now)\s+(.+)$`)},
	{"disagreement", regexp.MustCompile(`(?is)^(?:i disagree|that(?:'|’)s (?:wrong|incorrect|not right)|that is (?:wrong|incorrect|not right)|you(?:'|’)re (?:wrong|incorrect)|your answer is (?:wrong|incorrect)|not quite|not correct|nope|no)(?:$|[\s.!,:;])`)},
	{"formatting", regexp.MustCompile(`(?is)^(?:please\s+)?(?:format (?:it|this|that)|make (?:it|this|that) (?:shorter|longer|more concise)|(?:put|convert|rewrite) (?:it|this|that) (?:in|into|as)|use (?:bullet points|a table|markdown|json))(?:$|[\s.!,:;])`)},
	{"regenerate", regexp.MustCompile(`(?is)^(?:please\s+)?(?:regenerate|try again|start over|give me another (?:answer|version)|rewrite (?:it|this|that))(?:$|[\s.!,:;])`)},
	{"clarification", regexp.MustCompile(`(?is)^(?:(?:please\s+)?(?:explain|clarify|elaborate)|(?:can|could|would) you (?:please )?(?:explain|clarify|elaborate)|what do you mean|why)(?:$|[\s?!,:;])`)},
	{"additional_context", regexp.MustCompile(`(?is)^(?:for context|additional context|some background|to add more context)\s*[:,]\s*.+$`)},
	{"acceptance", regexp.MustCompile(`(?is)^(?:yes|yep|yeah|correct|exactly|agreed|right|that(?:'|’)s (?:correct|right)|that is (?:correct|right)|you(?:'|’)re right|yes,? that(?:'|’)s correct|looks good|that works|works for me|perfect|thanks|thank you|thanks,? that (?:worked|works|helps)|that solved (?:it|my problem))[.!\s]*$`)},
}

func (Rules) Classify(_ context.Context, message, interaction, answer string) (Feedback, error) {
	f := Feedback{Interaction: interaction, Answer: answer, Message: message, Type: "unrelated", Confidence: 1}
	text := strings.TrimSpace(message)
	for _, rule := range feedbackRules {
		match := rule.pattern.FindStringSubmatch(text)
		if match == nil {
			continue
		}
		// Questions and hypothetical updates do not establish a replacement fact.
		if strings.ContainsAny(text, "?？") && (rule.kind == "explicit_correction" || rule.kind == "partial_correction" || rule.kind == "state_update" || rule.kind == "preference_update") {
			break
		}
		f.Type = rule.kind
		switch f.Type {
		case "explicit_correction", "partial_correction":
			f.Replacement = strings.TrimSpace(match[1])
			f.Temporal = strings.Contains(strings.ToLower(f.Replacement), "now ") || strings.Contains(strings.ToLower(f.Replacement), "migrated")
			if strings.Trim(f.Replacement, ".!,:; ") == "" {
				f.Type = "disagreement"
				f.Replacement = ""
			}
		case "state_update", "preference_update":
			f.Replacement = text
			f.Temporal = true
		}
		if f.Type == "disagreement" {
			f.Confidence = .75
		}
		break
	}
	setFeedbackAction(&f)
	return f, nil
}

func setFeedbackAction(f *Feedback) {
	f.CorrectionScope = ""
	switch f.Type {
	case "explicit_correction", "state_update", "preference_update":
		f.CorrectionScope = "complete"
		f.RecommendedAction = "supersede"
	case "partial_correction":
		f.CorrectionScope = "partial"
		f.RecommendedAction = "dispute"
	case "acceptance":
		f.RecommendedAction = "reinforce"
	case "disagreement":
		f.RecommendedAction = "dispute"
	default:
		f.RecommendedAction = "none"
	}
}
