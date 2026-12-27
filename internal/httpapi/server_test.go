package httpapi

import (
	"context"
	"encoding/json"
	m "github.com/abhinav054/mentalist/internal/memory"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// backend is the deterministic HTTP test implementation of the memory transport contract.
type backend struct{}

func (backend) HealthCheck(context.Context) error { return nil }
func (backend) RetrieveMemories(_ context.Context, p m.Principal, r m.RetrieveRequest) (m.Retrieval, error) {
	if p.Tenant != "trusted" {
		panic("untrusted principal")
	}
	return m.Retrieval{ID: "receipt"}, nil
}
func (backend) Ingest(context.Context, m.Principal, m.IngestRequest) (m.IngestResult, error) {
	return m.IngestResult{InteractionID: "turn", Status: "queued"}, nil
}
func (backend) Read(context.Context, m.Principal, string, string, string, int, int) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func TestPublicAPIHasExactlyTwoOperations(t *testing.T) {
	s := Server{Store: backend{}, Tokens: map[string]m.Principal{"secret": {Tenant: "trusted", User: "user", Agent: "agent"}}, MetricsToken: "metrics", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	handler := s.Handler()
	cases := []struct {
		method, path, token, body string
		want                      int
	}{{"POST", "/v1/memory/ingest", "secret", `{"idempotency_key":"turn"}`, 202}, {"POST", "/v1/memory/ingest", "secret", `{"idempotency_key":"bot-response","retrieval_id":"receipt","response":"answer"}`, 202}, {"POST", "/v1/memory/retrieve", "secret", `{"idempotency_key":"query"}`, 200}, {"POST", "/v1/memory/retrieve", "", `{}`, 401}, {"POST", "/v1/memory/ingest", "secret", `{"idempotency_key":"key","feedback_type":"acceptance"}`, 400}, {"POST", "/v1/memory/retrieve", "secret", `{"tenant":"forged"}`, 400}, {"POST", "/v1/memory/retrieve", "secret", `{} {}`, 400}, {"POST", "/v1/memory/retrieve", "secret", `{}`, 400}, {"GET", "/v1/memory/retrieve", "secret", "", 405}, {"POST", "/v1/memory/interactions", "secret", `{}`, 404}, {"POST", "/v1/memory/feedback", "secret", `{}`, 404}, {"POST", "/v1/memory/correct", "secret", `{}`, 404}, {"POST", "/v1/memory/reinforce", "secret", `{}`, 404}, {"GET", "/v1/memory/groups", "secret", "", 404}, {"GET", "/v1/memory/events", "secret", "", 404}, {"GET", "/health", "", "", 200}, {"GET", "/ready", "", "", 200}, {"GET", "/metrics", "metrics", "", 200}, {"GET", "/metrics", "secret", "", 401}}
	for _, tc := range cases {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d: %s", tc.method, tc.path, w.Code, tc.want, w.Body)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/memory/retrieve", strings.NewReader(`{"idempotency_key":"body"}`))
	r.Header.Set("Authorization", "Bearer secret")
	r.Header.Set("Idempotency-Key", "header")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal("conflicting keys accepted")
	}
}
