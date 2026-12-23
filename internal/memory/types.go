package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

var ErrForbidden = errors.New("access denied")
var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("idempotency key reused with different request")

type Principal struct {
	Tenant string              `json:"tenant"`
	User   string              `json:"user"`
	Agent  string              `json:"agent"`
	Grants map[string][]string `json:"grants"`
}

func (p Principal) Authorized(scope, key, session string) bool {
	switch scope {
	case "session":
		return key == session
	case "user":
		return key == p.User
	case "agent":
		return key == p.Agent
	case "project", "workspace", "organization":
		for _, k := range p.Grants[scope] {
			if key == k {
				return true
			}
		}
	}
	return false
}
func (p Principal) AllGrants(session string) map[string][]string {
	m := map[string][]string{}
	for s, ks := range p.Grants {
		if s == "project" || s == "workspace" || s == "organization" {
			m[s] = ks
		}
	}
	m["session"] = []string{session}
	m["user"] = []string{p.User}
	m["agent"] = []string{p.Agent}
	return m
}

type Semantics struct {
	Intent      string            `json:"intent"`
	Entities    map[string]string `json:"entities"`
	Constraints map[string]string `json:"constraints"`
	Context     string            `json:"context"`
}

// Caller-provided semantics must come from a trusted application classifier, never an untrusted LLM response.
func (s Semantics) Key(prompt string) string {
	literal := ""
	if s.Intent == "" {
		literal = Canonical(prompt)
	}
	payload, _ := json.Marshal(struct {
		Prompt  string    `json:"prompt,omitempty"`
		Meaning Semantics `json:"meaning"`
	}{literal, s})
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

func Canonical(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "amazon web services", "aws")
	s = strings.Join(strings.Fields(strings.Trim(s, ".!? \n\t")), " ")
	for _, prefix := range []string{"we are using ", "we use ", "our cloud provider is ", "we are hosted on ", "we have migrated to ", "we migrated to ", "we now use "} {
		s = strings.TrimPrefix(s, prefix)
	}
	return s
}

type Request struct {
	Key          string          `json:"idempotency_key"`
	Session      string          `json:"session_id"`
	Conversation string          `json:"conversation_id"`
	Prompt       string          `json:"prompt"`
	Response     string          `json:"response"`
	LLMModel     string          `json:"llm_model"`
	Scope        string          `json:"scope"`
	ScopeKey     string          `json:"scope_key"`
	Semantics    Semantics       `json:"semantics"`
	Context      json.RawMessage `json:"context"`
	Tools        json.RawMessage `json:"tool_calls"`
	Retrieved    []string        `json:"retrieved_memory_ids"`
	RetrievalID  string          `json:"retrieval_id"`
	K            int             `json:"top_k"`
	Historical   bool            `json:"historical"`
	TokenBudget  int             `json:"token_budget"`
}
type Feedback struct {
	CorrectionScope    string     `json:"correction_scope,omitempty"`
	RecommendedAction  string     `json:"recommended_action,omitempty"`
	Key                string     `json:"idempotency_key"`
	Session            string     `json:"session_id"`
	Interaction        string     `json:"target_interaction_id"`
	Answer             string     `json:"target_answer_id"`
	Type               string     `json:"feedback_type"`
	Message            string     `json:"message"`
	Replacement        string     `json:"corrected_answer"`
	Confidence         float64    `json:"classification_confidence"`
	Temporal           bool       `json:"temporal_update"`
	EffectiveAt        *time.Time `json:"effective_at,omitempty"`
	Reverses           string     `json:"reverses_feedback_id,omitempty"`
	SupportingEvidence string     `json:"supporting_evidence,omitempty"`
}
type State struct {
	Sessions           map[string]bool    `json:"observed_sessions"`
	UserCorrected      bool               `json:"user_corrected"`
	PartialCorrections []string           `json:"partial_corrections,omitempty"`
	Positive           float64            `json:"positive_evidence"`
	Negative           float64            `json:"negative_evidence"`
	Confidence         float64            `json:"confidence"`
	Reinforcement      float64            `json:"reinforcement"`
	Status             string             `json:"status"`
	PositiveCount      int                `json:"positive_feedback_count"`
	ImplicitCount      int                `json:"implicit_acceptance_count"`
	NegativeCount      int                `json:"negative_feedback_count"`
	Corrections        int                `json:"correction_count"`
	Retrievals         int                `json:"retrieval_count"`
	Confirmations      int                `json:"independent_confirmation_count"`
	SupersededBy       string             `json:"superseding_answer_id,omitempty"`
	LastReinforced     *time.Time         `json:"last_reinforced_at,omitempty"`
	LastCorrected      *time.Time         `json:"last_corrected_at,omitempty"`
	ValidFrom          time.Time          `json:"valid_from"`
	ValidUntil         *time.Time         `json:"valid_until,omitempty"`
	SessionWeights     map[string]float64 `json:"session_weights"`
	WindowStart        time.Time          `json:"window_start"`
	WindowWeight       float64            `json:"window_weight"`
	Implicit           map[string]float64 `json:"implicit_contributions"`
	Explicit           map[string]bool    `json:"explicit_interactions"`
}
type Config struct {
	Alpha             float64
	Beta              float64
	Implicit          float64
	Independent       float64
	Explicit          float64
	Supporting        float64
	Partial           float64
	Correction        float64
	Contradiction     float64
	SessionCap        float64
	WindowCap         float64
	Window            time.Duration
	FeedbackWindow    time.Duration
	MinSimilarity     float64
	MatchSimilarity   float64
	AnswerSimilarity  float64
	ClassificationMin float64
	RankWeights       [5]float64
	FreshnessHalfLife time.Duration
	EFSearch          int
	Candidates        int
}

func DefaultConfig() Config {
	return Config{1, 1, .25, .5, 2, 3, 2, 5, 8, 3, 10, 24 * time.Hour, 30 * time.Minute, .65, .8, .93, .9, [5]float64{.45, .25, .15, .10, .05}, 30 * 24 * time.Hour, 100, 100}
}
func (c Config) Validate() error {
	for _, v := range []float64{c.Alpha, c.Beta, c.SessionCap, c.WindowCap, c.MinSimilarity, c.MatchSimilarity, c.AnswerSimilarity, c.ClassificationMin, c.RankWeights[0], c.RankWeights[1], c.RankWeights[2], c.RankWeights[3], c.RankWeights[4]} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("configuration must contain finite values")
		}
	}
	if c.Alpha <= 0 || c.Beta <= 0 || c.SessionCap <= 0 || c.WindowCap <= 0 || c.Window <= 0 || c.FeedbackWindow <= 0 || c.FreshnessHalfLife <= 0 || c.EFSearch < 1 || c.Candidates < 1 || c.Candidates > 1000 {
		return errors.New("invalid scoring configuration")
	}
	for _, v := range []float64{c.Implicit, c.Independent, c.Explicit, c.Supporting, c.Partial, c.Correction, c.Contradiction} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("invalid event weight")
		}
	}
	for _, v := range []float64{c.MinSimilarity, c.MatchSimilarity, c.AnswerSimilarity, c.ClassificationMin} {
		if v < 0 || v > 1 {
			return errors.New("invalid threshold")
		}
	}
	sum := 0.
	for _, v := range c.RankWeights {
		if v < 0 {
			return errors.New("invalid rank weight")
		}
		sum += v
	}
	if math.Abs(sum-1) > .00001 {
		return errors.New("rank weights must sum to one")
	}
	return nil
}
func NewState(c Config, now time.Time) State {
	s := State{Status: "provisional", ValidFrom: now, WindowStart: now, SessionWeights: map[string]float64{}, Sessions: map[string]bool{}, Implicit: map[string]float64{}, Explicit: map[string]bool{}}
	s.Score(c)
	return s
}
func (s *State) Score(c Config) {
	s.Positive = math.Max(0, s.Positive)
	s.Negative = math.Max(0, s.Negative)
	s.Confidence = (c.Alpha + s.Positive) / (c.Alpha + c.Beta + s.Positive + s.Negative)
	s.Reinforcement = s.Positive
}

// Apply returns the immutable ledger event name. Supersession cannot be undone by ordinary reinforcement.
func (s *State) Apply(c Config, f Feedback, now time.Time, dependent bool) (string, error) {
	if s.SessionWeights == nil {
		s.SessionWeights = map[string]float64{}
	}
	if s.Implicit == nil {
		s.Implicit = map[string]float64{}
	}
	if s.Explicit == nil {
		s.Explicit = map[string]bool{}
	}
	if f.Type == "retrieval" {
		s.Retrievals++
		return "MEMORY_RETRIEVED", nil
	}
	if now.Sub(s.WindowStart) >= c.Window {
		s.WindowStart = now
		s.WindowWeight = 0
	}
	if s.Sessions == nil {
		s.Sessions = map[string]bool{}
	}
	independent := !s.Sessions[f.Session]
	positive := 0.
	event := ""
	corrective := false
	switch f.Type {
	case "implicit":
		if s.Explicit[f.Interaction] || s.Implicit[f.Interaction] > 0 {
			return "", nil
		}
		positive = c.Implicit / (1 + float64(s.ImplicitCount))
		event = "IMPLICIT_ACCEPTANCE"
	case "consistent":
		positive = c.Independent
		event = "MEMORY_REINFORCED"
		if !independent {
			positive *= .2
		}
	case "acceptance":
		if s.Explicit[f.Interaction] {
			return "", nil
		}
		positive = c.Explicit
		event = "EXPLICIT_ACCEPTANCE"
	case "supporting_evidence":
		if s.Explicit[f.Interaction] {
			return "", nil
		}
		if strings.TrimSpace(f.SupportingEvidence) == "" {
			return "", errors.New("supporting evidence required")
		}
		positive = c.Supporting
		event = "MEMORY_REINFORCED"
	case "partial_correction", "explicit_correction", "preference_update", "state_update", "contradiction", "disagreement":
		corrective = true
		event = "MEMORY_CORRECTED"
		if v := s.Implicit[f.Interaction]; v > 0 {
			s.Positive -= v
			s.ImplicitCount--
			delete(s.Implicit, f.Interaction)
		}
		weight := c.Correction
		if f.Type == "partial_correction" {
			weight = c.Partial
		}
		if f.Type == "contradiction" {
			weight = c.Contradiction
		}
		if f.Type == "partial_correction" {
			s.PartialCorrections = append(s.PartialCorrections, f.Replacement)
		}
		if f.Type == "disagreement" || f.Type == "partial_correction" || f.Confidence < c.ClassificationMin {
			s.Status = "disputed"
			weight = c.Partial
		} else {
			s.Status = "downgraded"
		}
		s.Negative += weight
		s.NegativeCount++
		s.Corrections++
		s.LastCorrected = &now
	case "clarification", "formatting", "regenerate", "additional_context", "unrelated":
		return "", nil
	default:
		return "", fmt.Errorf("unsupported feedback type: %s", f.Type)
	}
	if positive > 0 {
		if s.Status == "superseded" || s.Status == "downgraded" || s.Status == "disputed" {
			return "", nil
		}
		if dependent {
			positive *= .1
		}
		positive = math.Min(positive, math.Max(0, c.SessionCap-s.SessionWeights[f.Session]))
		positive = math.Min(positive, math.Max(0, c.WindowCap-s.WindowWeight))
		if positive <= 0 {
			return "", nil
		}
		s.Positive += positive
		s.SessionWeights[f.Session] += positive
		s.Sessions[f.Session] = true
		s.WindowWeight += positive
		s.LastReinforced = &now
		switch f.Type {
		case "implicit":
			s.Implicit[f.Interaction] = positive
			s.ImplicitCount++
		case "acceptance", "supporting_evidence":
			s.PositiveCount++
			s.Explicit[f.Interaction] = true
		case "consistent":
			if independent {
				s.Confirmations++
			}
		}
		if s.PositiveCount > 0 {
			s.Status = "active"
			if s.PositiveCount > 1 {
				s.Status = "reinforced"
			}
		} // Generated consistency alone cannot establish correctness.
	}
	if corrective && s.SupersededBy != "" {
		s.Status = "superseded"
	}
	s.Score(c)
	return event, nil
}

type Answer struct {
	ID      string `json:"id"`
	GroupID string `json:"group_id"`
	Text    string `json:"answer"`
	State   State  `json:"state"`
	Model   string `json:"model_id"`
	Version int64  `json:"version"`
}
type Breakdown struct {
	Similarity    float64 `json:"semantic_similarity"`
	Confidence    float64 `json:"confidence"`
	Reinforcement float64 `json:"normalized_reinforcement"`
	Context       float64 `json:"contextual_relevance"`
	Freshness     float64 `json:"freshness"`
	Penalty       float64 `json:"correction_penalty"`
	Total         float64 `json:"total"`
}
type Match struct {
	Prompt    string    `json:"prompt"`
	Answer    Answer    `json:"answer"`
	Score     Breakdown `json:"score"`
	Uncertain bool      `json:"uncertain"`
}
type Retrieval struct {
	SessionExamples []Example `json:"session_examples"`
	ID              string    `json:"retrieval_id"`
	Matches         []Match   `json:"matches"`
	Context         string    `json:"memory_context"`
}

func Rank(c Config, s State, sim, context float64, now time.Time) Breakdown {
	clamp := func(v float64) float64 { return math.Max(0, math.Min(1, v)) }
	t := s.ValidFrom
	if s.LastReinforced != nil {
		t = *s.LastReinforced
	}
	b := Breakdown{Similarity: clamp(sim), Confidence: s.Confidence, Reinforcement: s.Reinforcement / (s.Reinforcement + 5), Context: clamp(context), Freshness: math.Exp2(-math.Max(0, now.Sub(t).Hours()) / c.FreshnessHalfLife.Hours())}
	if s.Status == "disputed" {
		b.Penalty = .25
	}
	if s.Status == "downgraded" || s.Status == "superseded" {
		b.Penalty = 1
	}
	b.Total = c.RankWeights[0]*b.Similarity + c.RankWeights[1]*b.Confidence + c.RankWeights[2]*b.Reinforcement + c.RankWeights[3]*b.Context + c.RankWeights[4]*b.Freshness - b.Penalty
	return b
}

type EmbeddingProvider interface {
	Embed(context.Context, string) ([]float32, error)
	EmbedBatch(context.Context, []string) ([][]float32, error)
	Dimensions() int
	ModelVersion() string
	HealthCheck(context.Context) error
}
type Classifier interface {
	Classify(context.Context, string, string, string) (Feedback, error)
}
type Rules struct{}

func (Rules) Classify(_ context.Context, message, interaction, answer string) (Feedback, error) {
	f := Feedback{Interaction: interaction, Answer: answer, Message: message, Type: "unrelated", Confidence: 1}
	s := strings.ToLower(strings.TrimSpace(message))
	switch {
	case strings.TrimRight(s, ".!") == "yes" || strings.TrimRight(s, ".!") == "correct" || strings.TrimRight(s, ".!") == "yes, that's correct" || strings.TrimRight(s, ".!") == "that's correct":
		f.Type = "acceptance"
	case strings.HasPrefix(s, "that's incorrect.") || strings.HasPrefix(s, "that is incorrect.") || strings.HasPrefix(s, "correction:"):
		f.Type = "explicit_correction"
		if strings.HasPrefix(s, "correction:") {
			f.Replacement = strings.TrimSpace(message[len("correction:"):])
		} else if i := strings.Index(message, "."); i >= 0 {
			f.Replacement = strings.TrimSpace(message[i+1:])
		}
		f.Temporal = strings.Contains(s, "migrated") || strings.Contains(s, "now ")
		if f.Replacement == "" {
			f.Type = "disagreement"
		}
	case !strings.Contains(s, "?") && (strings.HasPrefix(s, "we now use ") || strings.HasPrefix(s, "we migrated to ") || strings.HasPrefix(s, "we have migrated to ")):
		f.Type = "state_update"
		f.Temporal = true
		f.Replacement = strings.TrimSpace(message)
	case !strings.Contains(s, "?") && strings.HasPrefix(s, "i now prefer "):
		f.Type = "preference_update"
		f.Temporal = true
		f.Replacement = strings.TrimSpace(message)
	case strings.HasPrefix(s, "that's wrong") || strings.HasPrefix(s, "i disagree"):
		f.Type = "disagreement"
		f.Confidence = .75
	case strings.HasPrefix(s, "partially incorrect:"):
		f.Type = "partial_correction"
		f.Replacement = strings.TrimSpace(message[len("partially incorrect:"):])
	case strings.HasPrefix(s, "please explain") || strings.HasPrefix(s, "why "):
		f.Type = "clarification"
	case strings.HasPrefix(s, "regenerate"):
		f.Type = "regenerate"
	}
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
	return f, nil
}
