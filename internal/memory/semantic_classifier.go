package memory

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
)

//go:embed feedbackdata/examples.json
var feedbackExamplesJSON []byte

// FeedbackExample has a stable paraphrase identity independent of embedding model.
type FeedbackExample struct {
	ID       string `json:"id"`
	Identity string `json:"identity"`
	Kind     string `json:"kind"`
	Text     string `json:"text"`
}

// FeedbackExamples returns a fresh copy of the versioned, synthetic seed corpus.
func FeedbackExamples() []FeedbackExample {
	var examples []FeedbackExample
	if err := json.Unmarshal(feedbackExamplesJSON, &examples); err != nil {
		panic(err)
	}
	return examples
}

// SemanticClassifier combines conservative feedback rules with model-specific
// seed matching. It never infers a replacement fact from semantic similarity.
type SemanticClassifier struct {
	Embed    EmbeddingProvider
	mu       sync.Mutex
	vectors  [][]float32
	examples []FeedbackExample
	model    string
}

func NewSemanticClassifier(embed EmbeddingProvider) *SemanticClassifier {
	return &SemanticClassifier{Embed: embed}
}

func (c *SemanticClassifier) Classify(ctx context.Context, message, interaction, answer string) (Feedback, error) {
	return (Rules{}).Classify(ctx, message, interaction, answer)
}

// Warm prepares seed embeddings once per model. Failures are retryable; partial
// batches are never published. Call before serving to avoid first-turn latency.
func (c *SemanticClassifier) Warm(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.model == c.Embed.ModelVersion() && len(c.vectors) > 0 {
		return nil
	}
	examples := FeedbackExamples()
	vectors := make([][]float32, 0, len(examples))
	for start := 0; start < len(examples); start += 64 {
		end := min(start+64, len(examples))
		texts := make([]string, end-start)
		for i := range texts {
			texts[i] = examples[start+i].Text
		}
		batch, err := c.Embed.EmbedBatch(ctx, texts)
		if err != nil {
			return err
		}
		if len(batch) != len(texts) {
			return fmt.Errorf("feedback embedding batch size mismatch")
		}
		for _, v := range batch {
			if err := c.validate(v); err != nil {
				return err
			}
		}
		vectors = append(vectors, batch...)
	}
	c.examples, c.vectors, c.model = examples, vectors, c.Embed.ModelVersion()
	return nil
}

func (c *SemanticClassifier) validate(v []float32) error {
	if len(v) != c.Embed.Dimensions() {
		return fmt.Errorf("feedback embedding dimension mismatch")
	}
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	if math.IsNaN(norm) || math.IsInf(norm, 0) || math.Abs(norm-1) > .001 {
		return fmt.Errorf("feedback embedding must be finite and normalized")
	}
	return nil
}

func similarity(a, b []float32) float64 {
	var score float64
	for i := range a {
		score += float64(a[i]) * float64(b[i])
	}
	return math.Max(-1, math.Min(1, score))
}

func (c *SemanticClassifier) ClassifyConversation(ctx context.Context, message string, turns []ConversationTurn) (Feedback, error) {
	f, err := (Rules{}).ClassifyConversation(ctx, message, turns)
	if err != nil || len(turns) == 0 || newTaskCue.MatchString(message) {
		return f, err
	}
	// Explicit acknowledgments, factual corrections and formatting retain their
	// existing meaning. Only ambiguous intent needs the seed corpus.
	ambiguous := f.Type == "unrelated" || f.Type == "additional_context" || f.Type == "partial_correction"
	texts := []string{message}
	for _, turn := range turns {
		texts = append(texts, turn.Prompt+"\n"+turn.TaskPrompt)
	}
	vectors, err := c.Embed.EmbedBatch(ctx, texts)
	if err != nil {
		return f, err
	}
	if len(vectors) != len(texts) {
		return f, fmt.Errorf("conversation embedding batch size mismatch")
	}
	for _, v := range vectors {
		if err = c.validate(v); err != nil {
			return f, err
		}
	}
	best, runner, target := -1.0, -1.0, 0
	for i, v := range vectors[1:] {
		score := similarity(vectors[0], v)
		if score > best {
			runner, best, target = best, score, i
		} else if score > runner {
			runner = score
		}
	}
	// Pronouns remain attached to the latest output unless an explicit lexical
	// reference already selected an older task. Ambiguous semantic ties abstain.
	if best >= .72 && best-runner >= .08 && (!referenceCue.MatchString(message) || sharedTaskWords(message, turns[target].Prompt+" "+turns[target].TaskPrompt) >= 2) {
		f, err = (Rules{}).ClassifyConversation(ctx, message, []ConversationTurn{turns[target]})
		if err != nil {
			return f, err
		}
		f.Task = &TaskMatch{ID: turns[target].TaskID, Relation: "same_task", Confidence: best, Reason: "semantic match within selected task"}
	}
	if !ambiguous {
		return f, nil
	}
	if err = c.Warm(ctx); err != nil {
		return f, err
	}
	c.mu.Lock()
	scores := map[string]float64{"followup": -1, "correction": -1}
	winners := map[string]FeedbackExample{}
	for i, v := range c.vectors {
		e := c.examples[i]
		score := similarity(vectors[0], v)
		if score > scores[e.Kind] {
			scores[e.Kind], winners[e.Kind] = score, e
		}
	}
	c.mu.Unlock()
	kind, other := "followup", "correction"
	if scores[other] > scores[kind] {
		kind, other = other, kind
	}
	// Similar subject matter alone is insufficient evidence of corrective intent.
	if scores[kind] < .82 || scores[kind]-scores[other] < .06 || f.Task == nil || f.Task.Relation != "same_task" {
		return f, nil
	}
	f.SemanticIdentity = winners[kind].Identity
	f.SemanticExample = winners[kind].ID
	if f.Type == "unrelated" || f.Type == "additional_context" {
		if kind == "correction" && (hypotheticalCue.MatchString(strings.TrimSpace(message)) || verificationCue.MatchString(message) || strings.ContainsAny(message, "?？")) {
			return f, nil
		}
		f.Type = "additional_context"
		if kind == "correction" {
			f.Type = "partial_correction"
			f.Replacement = strings.TrimSpace(message)
		}
		f.Confidence = scores[kind]
	}
	setFeedbackAction(&f)
	return f, nil
}
