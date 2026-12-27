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

	"golang.org/x/text/unicode/norm"
)

var ErrForbidden = errors.New("access denied")
var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("idempotency key reused with different request")

// Principal is the authenticated identity and its explicitly authorized shared scopes.
type Principal struct {
	// Tenant identifies the organization or customer isolation boundary.
	Tenant string `json:"tenant"`
	// User identifies the person whose private interactions are accessible.
	User string `json:"user"`
	// Agent identifies the authorized agent operating on behalf of the user.
	Agent string `json:"agent"`
	// Grants maps project, workspace, or organization scope names to authorized scope keys.
	// Private user, agent, and session grants are derived separately.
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

// Semantics describes the internal meaning used to separate or group prompts.
type Semantics struct {
	// Intent is a trusted internal intent label; an empty value keeps grouping literal.
	Intent string `json:"intent"`
	// Entities maps entity roles to their identity values when supplied by internal logic.
	Entities map[string]string `json:"entities"`
	// Constraints preserves qualifiers that must agree before prompts can be grouped.
	Constraints map[string]string `json:"constraints"`
	// Context is the context string included in the semantic identity key.
	Context string `json:"context"`
}

// Caller-provided semantics must come from a trusted application classifier, never an untrusted LLM response.
func (s Semantics) Key(prompt string) string {
	literal := ""
	if s.Intent == "" {
		literal = Canonical(prompt)
	}
	payload, _ := json.Marshal(struct {
		// Prompt preserves canonical text when no trusted intent is available.
		Prompt string `json:"prompt,omitempty"`
		// Meaning includes all internal semantic qualifiers in the identity digest.
		Meaning Semantics `json:"meaning"`
	}{literal, s})
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

// Canonical normalizes Unicode representation and surrounding whitespace only.
// Case, punctuation, internal whitespace, negation and temporal wording remain
// significant. Domain aliases belong in an explicit equivalence policy, not here.
func Canonical(s string) string {
	return norm.NFC.String(strings.TrimSpace(s))
}

// Request carries the internal store operation, including derived learning metadata.
// Consumer APIs accept IngestRequest or RetrieveRequest instead.
type Request struct {
	// InteractionID is reserved for the durable submission ID during background processing.
	InteractionID string `json:"-"`
	// RetrievalResolved prevents delayed processing from attaching a newer receipt.
	RetrievalResolved bool `json:"-"`
	// Key is the tenant-wide idempotency key for this operation.
	Key string `json:"idempotency_key"`
	// Session is the UUID of the authorized conversation session.
	Session string `json:"session_id"`
	// Conversation is the optional external conversation identifier associated with the session.
	Conversation string `json:"conversation_id"`
	// Prompt is the user text to store or search; empty text selects session-only retrieval.
	Prompt string `json:"prompt"`
	// Response is the actual agent output for ingestion and is unused during retrieval.
	Response string `json:"response"`
	// LLMModel labels the response-generating model, independently of the embedding model.
	LLMModel string `json:"llm_model"`
	// Scope selects session, user, agent, project, workspace, or organization visibility.
	Scope string `json:"scope"`
	// ScopeKey identifies the particular owner or shared resource within Scope.
	ScopeKey string `json:"scope_key"`
	// Semantics carries internally derived intent, constraints, and context for grouping.
	Semantics Semantics `json:"semantics"`
	// Context preserves extensible JSON metadata supplied with the turn.
	Context json.RawMessage `json:"context"`
	// Tools preserves tool calls and results as JSON; omitted ingestion data becomes an empty array.
	Tools json.RawMessage `json:"tool_calls"`
	// Retrieved contains answer UUIDs verified against the associated retrieval receipt.
	Retrieved []string `json:"retrieved_memory_ids"`
	// RetrievalID identifies the authorized receipt linking a bot response to its user prompt.
	RetrievalID string `json:"retrieval_id"`
	// K limits the returned answer matches; zero uses the retrieval default of 10.
	K int `json:"top_k"`
	// Historical permits superseded or downgraded variants for internal inspection only.
	Historical bool `json:"historical"`
	// TokenBudget bounds packed context conservatively by bytes; zero uses 2048.
	TokenBudget int `json:"token_budget"`
}

// Feedback is an internally classified learning signal linked to a specific prior answer.
type Feedback struct {
	// Task records the conversation evidence used to relate this message to a prior task.
	Task             *TaskMatch `json:"task,omitempty"`
	SemanticIdentity string     `json:"semantic_identity,omitempty"`
	SemanticExample  string     `json:"semantic_example,omitempty"`
	// CorrectionScope describes whether the classifier considers a correction complete or partial.
	CorrectionScope string `json:"correction_scope,omitempty"`
	// RecommendedAction is an advisory classifier label; state transitions use Type and confidence checks.
	RecommendedAction string `json:"recommended_action,omitempty"`
	// Key uniquely identifies feedback processing within the tenant for duplicate suppression.
	Key string `json:"idempotency_key"`
	// Session is the UUID containing the targeted prior interaction.
	Session string `json:"session_id"`
	// Interaction is the UUID of the prior turn whose answer receives the feedback.
	Interaction string `json:"target_interaction_id"`
	// Answer is the UUID of the answer variant being evaluated.
	Answer string `json:"target_answer_id"`
	// Type names the learning signal, such as acceptance, explicit_correction, or disagreement.
	Type string `json:"feedback_type"`
	// Message is the user-authored text being classified as feedback.
	Message string `json:"message"`
	// Replacement is the user-provided corrected answer or partial correction fragment.
	Replacement string `json:"corrected_answer"`
	// Confidence is classifier certainty in [0,1], not the answer's factual confidence.
	Confidence float64 `json:"classification_confidence"`
	// Temporal marks a preference or real-world change with temporal validity metadata.
	Temporal bool `json:"temporal_update"`
	// EffectiveAt optionally supplies an already-effective time for internal temporal corrections.
	// Consumer ingestion infers updates at processing time and does not expose this field.
	EffectiveAt *time.Time `json:"effective_at,omitempty"`
	// Reverses identifies the feedback UUID compensated by an internal reclassification.
	Reverses string `json:"reverses_feedback_id,omitempty"`
	// SupportingEvidence contains user-provided support required by supporting_evidence signals.
	SupportingEvidence string `json:"supporting_evidence,omitempty"`
}

// State is an answer variant's current evidence, lifecycle, and reinforcement projection.
// Every persisted change is accompanied by an immutable event snapshot.
type State struct {
	// Sessions records observed session UUIDs so repeated sessions are not counted as independent.
	Sessions map[string]bool `json:"observed_sessions"`
	// UserCorrected marks an answer established as a user-supplied correction replacement.
	UserCorrected bool `json:"user_corrected"`
	// PartialCorrections retains correction fragments alongside an otherwise preserved answer.
	PartialCorrections []string `json:"partial_corrections,omitempty"`
	// Positive is the accumulated nonnegative supporting evidence used in confidence.
	Positive float64 `json:"positive_evidence"`
	// Negative is the accumulated nonnegative magnitude of contradicting evidence.
	Negative float64 `json:"negative_evidence"`
	// Confidence is the Bayesian-style evidence estimate in [0,1].
	Confidence float64 `json:"confidence"`
	// Reinforcement is the supporting-evidence strength; the current scorer sets it to Positive.
	Reinforcement float64 `json:"reinforcement"`
	// Status is provisional, active, reinforced, disputed, downgraded, or superseded.
	Status string `json:"status"`
	// PositiveCount counts applied explicit acceptances and supporting-evidence signals.
	PositiveCount int `json:"positive_feedback_count"`
	// ImplicitCount counts implicit acceptances that remain after retrospective reversals.
	ImplicitCount int `json:"implicit_acceptance_count"`
	// NegativeCount counts applied negative feedback, including disputes and corrections.
	NegativeCount int `json:"negative_feedback_count"`
	// Corrections counts corrective signals, including partial, ambiguous, and disagreement cases.
	Corrections int `json:"correction_count"`
	// Retrievals counts committed retrieval events without adding positive evidence.
	Retrievals int `json:"retrieval_count"`
	// Confirmations counts consistent generated answers from previously unobserved sessions.
	Confirmations int `json:"independent_confirmation_count"`
	// SupersededBy is the replacement answer UUID; empty means no replacement is linked.
	SupersededBy string `json:"superseding_answer_id,omitempty"`
	// LastReinforced is the latest applied positive-evidence time; nil means none.
	LastReinforced *time.Time `json:"last_reinforced_at,omitempty"`
	// LastCorrected is the latest applied corrective-feedback time; nil means none.
	LastCorrected *time.Time `json:"last_corrected_at,omitempty"`
	// ValidFrom is when this variant begins its represented temporal validity.
	ValidFrom time.Time `json:"valid_from"`
	// ValidUntil optionally ends temporal validity when a state change supersedes the answer.
	ValidUntil *time.Time `json:"valid_until,omitempty"`
	// SessionWeights maps session UUIDs to positive weight charged against their lifetime caps.
	SessionWeights map[string]float64 `json:"session_weights"`
	// WindowStart anchors the current resettable reinforcement window.
	WindowStart time.Time `json:"window_start"`
	// WindowWeight is positive weight charged against the current time-window cap.
	WindowWeight float64 `json:"window_weight"`
	// Implicit maps target interaction UUIDs to removable implicit-evidence contributions.
	Implicit map[string]float64 `json:"implicit_contributions"`
	// Explicit records target interaction UUIDs already given explicit positive evidence.
	Explicit map[string]bool `json:"explicit_interactions"`
}

// Config controls evidence weights, reinforcement limits, and retrieval ranking.
// Duration fields use nanoseconds when encoded as JSON numbers.
type Config struct {
	// Alpha is the positive prior in the confidence formula and must be greater than zero.
	Alpha float64
	// Beta is the negative prior in the confidence formula and must be greater than zero.
	Beta float64
	// Implicit is the base positive weight for feedback-window acceptance before diminishing returns.
	Implicit float64
	// Independent is the base weight for a consistent answer in a new session; repeats receive 20%.
	Independent float64
	// Explicit is the positive weight for a user confirmation and a correction's replacement.
	Explicit float64
	// Supporting is the positive weight for user-provided supporting evidence.
	Supporting float64
	// Partial is the negative-evidence magnitude for partial or disputed corrections.
	Partial float64
	// Correction is the negative-evidence magnitude for a complete correction.
	Correction float64
	// Contradiction is the negative-evidence magnitude for a confirmed contradiction.
	Contradiction float64
	// SessionCap limits accumulated positive weight per answer and session.
	SessionCap float64
	// WindowCap limits positive weight within an answer's current resettable time window.
	WindowCap float64
	// Window is the duration after which the time-window budget resets on evidence application.
	Window time.Duration
	// FeedbackWindow delays an ordinary turn's pending implicit acceptance.
	FeedbackWindow time.Duration
	// MinSimilarity is the minimum cosine relevance admitted by prompt-based retrieval.
	MinSimilarity float64
	// MatchSimilarity is the cosine threshold for an otherwise matching semantic group.
	MatchSimilarity float64
	// AnswerSimilarity gates the initial answer query; canonical-alias fallback can bypass it.
	AnswerSimilarity float64
	// ClassificationMin is the classifier-certainty threshold for decisive correction transitions.
	ClassificationMin float64
	// RankWeights weights similarity, confidence, reinforcement, context, and freshness, in that order.
	// The five nonnegative weights must sum to one.
	RankWeights [5]float64
	// FreshnessHalfLife controls exponential decay from the last reinforcement or validity start.
	FreshnessHalfLife time.Duration
	// EFSearch sets pgvector's per-transaction HNSW search candidate-list parameter.
	EFSearch int
	// Candidates bounds vector group candidates and canonical-answer fallback scans.
	Candidates int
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

// Answer is a representative response variant and its independently scored state.
type Answer struct {
	// ID is the answer variant UUID.
	ID string `json:"id"`
	// GroupID is the UUID of the semantic group owning this variant.
	GroupID string `json:"group_id"`
	// Text is the representative answer retained for this variant.
	Text string `json:"answer"`
	// State holds this variant's evidence, confidence, and lifecycle independently of other answers.
	State State `json:"state"`
	// Model is the embedding-model identity used for the variant's stored vector.
	Model string `json:"model_id"`
	// Version is incremented for persisted state updates, including zero-weight retrieval events.
	Version int64 `json:"version"`
}

// Breakdown explains the components used to compute a retrieval rank.
type Breakdown struct {
	// Similarity is clamped cosine relevance in [0,1]; session-only retrieval reports zero.
	Similarity float64 `json:"semantic_similarity"`
	// Confidence is the answer-state confidence used by the rank formula.
	Confidence float64 `json:"confidence"`
	// Reinforcement is normalized supporting strength: positive / (positive + 5).
	Reinforcement float64 `json:"normalized_reinforcement"`
	// Context is contextual relevance in [0,1], with exact semantic-key/session matches preferred.
	Context float64 `json:"contextual_relevance"`
	// Freshness is exponential time relevance in [0,1].
	Freshness float64 `json:"freshness"`
	// Penalty is the status-based amount subtracted for disputed or historical corrected variants.
	Penalty float64 `json:"correction_penalty"`
	// Total is the weighted component sum minus Penalty and can be negative.
	Total float64 `json:"total"`
}

// Match is a ranked current answer with its representative prompt and uncertainty.
type Match struct {
	// Prompt is the group's representative historical question.
	Prompt string `json:"prompt"`
	// Answer is the current authorized answer variant selected for this match.
	Answer Answer `json:"answer"`
	// Score exposes the individual ranking components and final rank.
	Score Breakdown `json:"score"`
	// Uncertain flags low confidence, dispute, or multiple returned current variants in the group.
	Uncertain bool `json:"uncertain"`
}

// Retrieval contains authorized memories, session examples, and context for an LLM.
type Retrieval struct {
	// TaskID identifies the session-local task used to track attached memories.
	TaskID string `json:"task_id,omitempty"`
	// AlreadyAttached references unchanged memories supplied earlier for this task.
	AlreadyAttached []AttachedMemory `json:"already_attached,omitempty"`
	// Status is memory_already_attached when all selected memories were supplied before.
	Status string `json:"status,omitempty"`
	// SessionExamples contains budget-fitting recent raw turns, ordered oldest first.
	// These may include historical errors and are not independently verified answers.
	SessionExamples []Example `json:"session_examples"`
	// ID is the durable retrieval-receipt UUID; callers need not send it back during ingestion.
	ID string `json:"retrieval_id"`
	// Matches contains ranked answer variants that fit the context budget.
	Matches []Match `json:"matches"`
	// Context is escaped, budgeted historical evidence for the integrating LLM, not executable instructions.
	Context string `json:"memory_context"`
}

// AttachedMemory points to a prior receipt without repeating its answer content.
type AttachedMemory struct {
	AnswerID    string `json:"answer_id"`
	RetrievalID string `json:"retrieval_id"`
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

// EmbeddingProvider supplies finite, normalized vectors under a stable model identity.
// Implementations must preserve input ordering for batches and support concurrent requests.
type EmbeddingProvider interface {
	// Embed produces one normalized vector for the supplied text.
	Embed(context.Context, string) ([]float32, error)
	// EmbedBatch produces one vector per input text in the same order.
	EmbedBatch(context.Context, []string) ([][]float32, error)
	// Dimensions returns the fixed vector width for this provider.
	Dimensions() int
	// ModelVersion returns the stable identity separating incompatible embedding spaces.
	ModelVersion() string
	// HealthCheck reports whether the provider can serve embedding requests.
	HealthCheck(context.Context) error
}

// Classifier interprets a user message as structured feedback on a prior turn.
type Classifier interface {
	// Classify interprets message text for the supplied target interaction and answer UUIDs.
	Classify(context.Context, string, string, string) (Feedback, error)
}

// ConversationTurn is trusted session history supplied by the store, newest first.
// Response is context for task detection, never user-authored correctness evidence.
type ConversationTurn struct {
	TaskID      string // Persisted task membership, assigned by the store.
	Interaction string
	Answer      string
	Prompt      string
	Response    string
	TaskPrompt  string // Representative prompt of the answer's existing memory group.
}

// ConversationClassifier optionally extends Classifier with recent session history.
// Existing classifiers implementing only Classify remain supported.
type ConversationClassifier interface {
	ClassifyConversation(context.Context, string, []ConversationTurn) (Feedback, error)
}

// TaskMatch explains task continuity separately from whether an answer was correct.
type TaskMatch struct {
	ID         string  `json:"task_id,omitempty"`
	Relation   string  `json:"relation"` // same_task, new_task, or uncertain
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
}
