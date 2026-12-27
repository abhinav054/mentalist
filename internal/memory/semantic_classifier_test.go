package memory

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

var seedKinds = func() map[string]string {
	result := map[string]string{}
	for _, e := range FeedbackExamples() {
		result[e.Text] = e.Kind
	}
	return result
}()

type semanticFixture struct{ calls int }

func (s *semanticFixture) Embed(_ context.Context, text string) ([]float32, error) {
	if kind := seedKinds[text]; kind != "" {
		if kind == "correction" {
			return []float32{0, 1, 0}, nil
		}
		return []float32{1, 0, 0}, nil
	}
	switch {
	case strings.Contains(text, "holiday"):
		return []float32{0, 0, 1}, nil
	case strings.Contains(text, "omitted") || strings.Contains(text, "overlooks") || strings.Contains(text, "defect") || strings.Contains(text, "Forgotten guardrails"):
		return []float32{0, 1, 0}, nil
	default:
		return []float32{1, 0, 0}, nil
	}
}
func (s *semanticFixture) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	s.calls++
	result := make([][]float32, len(texts))
	for i, text := range texts {
		result[i], _ = s.Embed(ctx, text)
	}
	return result, nil
}
func (*semanticFixture) Dimensions() int                   { return 3 }
func (*semanticFixture) ModelVersion() string              { return "test" }
func (*semanticFixture) HealthCheck(context.Context) error { return nil }

func TestFeedbackSeedCorpus(t *testing.T) {
	counts := map[string]int{}
	ids := map[string]bool{}
	for _, e := range FeedbackExamples() {
		if ids[e.ID] || e.Identity == "" || e.Text == "" {
			t.Fatalf("invalid example: %+v", e)
		}
		ids[e.ID] = true
		counts[e.Kind]++
	}
	for _, kind := range []string{"followup", "correction"} {
		if counts[kind] != 1000 {
			t.Fatalf("%s count: %d", kind, counts[kind])
		}
	}
}

func TestSemanticOlderTaskAndNeutralFollowup(t *testing.T) {
	embed := &semanticFixture{}
	c := NewSemanticClassifier(embed)
	turns := []ConversationTurn{{Interaction: "travel", Answer: "a", Prompt: "holiday"}, {Interaction: "signup", Answer: "b", Prompt: "registration service"}}
	f, err := c.ClassifyConversation(context.Background(), "Expand enrollment observability", turns)
	if err != nil || f.Interaction != "signup" || f.Type != "additional_context" || f.SemanticIdentity == "" || f.Replacement != "" {
		t.Fatalf("%+v %v", f, err)
	}
	calls := embed.calls
	if err = c.Warm(context.Background()); err != nil || embed.calls != calls {
		t.Fatal("warm cache not reused", err)
	}
}

func TestSemanticCorrectionCannotInventReplacementFact(t *testing.T) {
	c := NewSemanticClassifier(&semanticFixture{})
	// Context shares the correction vector, without lexical overlap or repair cues.
	turns := []ConversationTurn{{Interaction: "i", Answer: "a", Prompt: "omitted checks"}}
	f, err := c.ClassifyConversation(context.Background(), "Forgotten guardrails compromise enrollment", turns)
	if err != nil || f.Type != "partial_correction" || f.RecommendedAction != "dispute" || f.CorrectionScope != "partial" {
		t.Fatalf("%+v %v", f, err)
	}
}

func TestSemanticExplicitSwitchSkipsEmbedding(t *testing.T) {
	e := &semanticFixture{}
	c := NewSemanticClassifier(e)
	f, err := c.ClassifyConversation(context.Background(), "New task: build registration", []ConversationTurn{{Interaction: "i", Answer: "a"}})
	if err != nil || f.Task.Relation != "new_task" || e.calls != 0 {
		t.Fatal(fmt.Sprint(f, err, e.calls))
	}
}

func TestSemanticAmbiguousHistoryAbstains(t *testing.T) {
	c := NewSemanticClassifier(&semanticFixture{})
	turns := []ConversationTurn{{Interaction: "i1", Answer: "a1", Prompt: "registration"}, {Interaction: "i2", Answer: "a2", Prompt: "enrollment"}}
	f, err := c.ClassifyConversation(context.Background(), "Observe onboarding throughput", turns)
	if err != nil || f.Task.Relation != "uncertain" || f.Type != "unrelated" {
		t.Fatalf("ambiguous history selected: %+v %v", f, err)
	}
}

type invalidSemanticFixture struct{ semanticFixture }

func (*invalidSemanticFixture) EmbedBatch(context.Context, []string) ([][]float32, error) {
	return [][]float32{{2, 0, 0}}, nil
}
func TestSemanticRejectsInvalidBatch(t *testing.T) {
	c := NewSemanticClassifier(&invalidSemanticFixture{})
	if err := c.Warm(context.Background()); err == nil {
		t.Fatal("accepted malformed seed batch")
	}
	if _, err := c.ClassifyConversation(context.Background(), "Continue enrollment", []ConversationTurn{{Interaction: "i", Answer: "a"}}); err == nil {
		t.Fatal("accepted malformed context batch")
	}
}
