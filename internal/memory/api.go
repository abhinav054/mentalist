package memory

import (
	"encoding/json"
	"strings"
	"time"
)

// IngestRequest is a completed agent turn. Learning signals are derived internally.
type IngestRequest struct {
	Key          string          `json:"idempotency_key"`
	Session      string          `json:"session_id"`
	Conversation string          `json:"conversation_id,omitempty"`
	Prompt       string          `json:"prompt"`
	Response     string          `json:"response"`
	LLMModel     string          `json:"llm_model,omitempty"`
	Context      json.RawMessage `json:"context,omitempty"`
	Tools        json.RawMessage `json:"tool_calls,omitempty"`
	Scope        string          `json:"scope,omitempty"`
	ScopeKey     string          `json:"scope_key,omitempty"`
}
type RetrieveRequest struct {
	Key          string          `json:"idempotency_key"`
	Session      string          `json:"session_id"`
	Conversation string          `json:"conversation_id,omitempty"`
	Prompt       string          `json:"prompt"`
	Context      json.RawMessage `json:"context,omitempty"`
	K            int             `json:"top_k,omitempty"`
	TokenBudget  int             `json:"token_budget,omitempty"`
}
type IngestResult struct {
	InteractionID string `json:"interaction_id"`
	Status        string `json:"status"`
}
type Example struct {
	InteractionID string    `json:"interaction_id"`
	SessionID     string    `json:"session_id"`
	Prompt        string    `json:"prompt"`
	Response      string    `json:"response"`
	CreatedAt     time.Time `json:"created_at"`
}

// InferSemantics recognizes narrowly equivalent question forms. Unknown language stays literal;
// vector similarity alone never merges prompts. Context remains part of the equivalence key.
func InferSemantics(prompt string, context json.RawMessage) Semantics {
	s := Semantics{}
	if len(context) > 0 && string(context) != "null" && string(context) != "{}" {
		s.Context = string(context)
	}
	text := Canonical(prompt)
	for _, form := range []string{"which cloud provider do we use", "what cloud provider do we use", "what cloud platform do we use", "which cloud platform do we use", "which cloud provider are we using", "what cloud platform are we using", "what cloud platform is our infrastructure hosted on", "where is our infrastructure hosted"} {
		if text == form {
			s.Intent = "cloud-provider"
			return s
		}
		for _, suffix := range []string{" for ", " in "} {
			if strings.HasPrefix(text, form+suffix) {
				s.Intent = "cloud-provider"
				s.Constraints = map[string]string{"qualifier": strings.TrimPrefix(text, form)}
				return s
			}
		}
	}
	return s
}
func (r IngestRequest) Internal() Request {
	model := r.LLMModel
	if model == "" {
		model = "unspecified"
	}
	return Request{Key: r.Key, Session: r.Session, Conversation: r.Conversation, Prompt: r.Prompt, Response: r.Response, LLMModel: model, Context: r.Context, Tools: r.Tools, Scope: r.Scope, ScopeKey: r.ScopeKey, Semantics: InferSemantics(r.Prompt, r.Context)}
}
func (r RetrieveRequest) Internal() Request {
	return Request{Key: r.Key, Session: r.Session, Conversation: r.Conversation, Prompt: r.Prompt, Context: r.Context, K: r.K, TokenBudget: r.TokenBudget, Semantics: InferSemantics(r.Prompt, r.Context)}
}
