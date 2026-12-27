package memory

import (
	"encoding/json"
	"time"
)

// IngestRequest records an agent response paired with a prompt or retrieval receipt.
// Learning signals are derived internally from the associated user message.
type IngestRequest struct {
	// Key is a stable tenant-wide idempotency key, also accepted through the HTTP Idempotency-Key header.
	Key string `json:"idempotency_key"`
	// Session is the required UUID grouping chronologically ingested turns.
	Session string `json:"session_id"`
	// Conversation optionally labels the session with an external conversation ID.
	Conversation string `json:"conversation_id,omitempty"`
	// Prompt is the user message; omit it when RetrievalID identifies its saved retrieval.
	Prompt string `json:"prompt,omitempty"`
	// RetrievalID links the bot response to an authorized user-prompt retrieval.
	RetrievalID string `json:"retrieval_id,omitempty"`
	// Response is the required actual agent reply; it is retained unchanged in raw history.
	Response string `json:"response"`
	// LLMModel optionally labels the generating model; omission becomes unspecified.
	LLMModel string `json:"llm_model,omitempty"`
	// Context is optional JSON metadata and also contributes to internal grouping identity.
	Context json.RawMessage `json:"context,omitempty"`
	// Tools optionally records tool calls and their results as JSON.
	Tools json.RawMessage `json:"tool_calls,omitempty"`
	// Scope optionally selects memory visibility; omission defaults to the authenticated user.
	Scope string `json:"scope,omitempty"`
	// ScopeKey identifies the selected scope owner/resource and must be authorized.
	ScopeKey string `json:"scope_key,omitempty"`
}

// RetrieveRequest asks for prompt-related evidence or, when Prompt is empty, session-supported memories.
type RetrieveRequest struct {
	// Key makes an identical retrieval retry return its original stored result.
	Key string `json:"idempotency_key"`
	// Session is the required owned session UUID for session memory and examples.
	Session string `json:"session_id"`
	// Conversation optionally validates the session's external conversation identity.
	Conversation string `json:"conversation_id,omitempty"`
	// Prompt enables semantic search and is queued for background recording.
	// Omission selects session-supported memories without recording a user message.
	Prompt string `json:"prompt"`
	// Context is optional JSON metadata used when inferring semantic relevance.
	Context json.RawMessage `json:"context,omitempty"`
	// K is the requested maximum matches: 1–100, with zero defaulting to 10.
	K int `json:"top_k,omitempty"`
	// TokenBudget limits packed context conservatively by bytes: 128–16384, default 2048.
	TokenBudget int `json:"token_budget,omitempty"`
}

// IngestResult acknowledges a durably saved turn awaiting background learning.
type IngestResult struct {
	// InteractionID is the stable submission UUID, also used by the processed interaction.
	InteractionID string `json:"interaction_id"`
	// Status is queued once the raw turn and background job commit together.
	Status string `json:"status"`
}

// Example is a raw historical turn returned as session context, including any original mistakes.
type Example struct {
	// InteractionID identifies the original immutable turn.
	InteractionID string `json:"interaction_id"`
	// SessionID identifies the owned session containing that turn.
	SessionID string `json:"session_id"`
	// Prompt is the original user text.
	Prompt string `json:"prompt"`
	// Response is the actual original agent output, which may be historically incorrect.
	Response string `json:"response"`
	// CreatedAt is the database-recorded time of ingestion.
	CreatedAt time.Time `json:"created_at"`
}

// InferSemantics preserves context and uses literal prompt identity by default.
// It does not infer domain-specific equivalence from words or vector similarity.
// Trusted internal callers may supply explicit intent and qualifiers through Request.
func InferSemantics(_ string, context json.RawMessage) Semantics {
	s := Semantics{}
	if len(context) > 0 && string(context) != "null" && string(context) != "{}" {
		s.Context = string(context)
	}
	return s
}
func (r IngestRequest) Internal() Request {
	model := r.LLMModel
	if model == "" {
		model = "unspecified"
	}
	return Request{Key: r.Key, Session: r.Session, Conversation: r.Conversation, Prompt: r.Prompt, Response: r.Response, LLMModel: model, Context: r.Context, Tools: r.Tools, Scope: r.Scope, ScopeKey: r.ScopeKey, RetrievalID: r.RetrievalID, Semantics: InferSemantics(r.Prompt, r.Context)}
}
func (r RetrieveRequest) Internal() Request {
	return Request{Key: r.Key, Session: r.Session, Conversation: r.Conversation, Prompt: r.Prompt, Context: r.Context, K: r.K, TokenBudget: r.TokenBudget, Semantics: InferSemantics(r.Prompt, r.Context)}
}
