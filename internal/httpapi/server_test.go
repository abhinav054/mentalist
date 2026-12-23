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

type backend struct{}

func (backend) HealthCheck(context.Context) error { return nil }
func (backend) Retrieve(_ context.Context, p m.Principal, r m.Request) (m.Retrieval, error) {
	if p.Tenant != "trusted" {
		panic("untrusted principal")
	}
	return m.Retrieval{ID: "receipt"}, nil
}
func (backend) Record(context.Context, m.Principal, m.Request) (map[string]string, error) {
	return nil, m.ErrForbidden
}
func (backend) Feedback(context.Context, m.Principal, m.Feedback) (m.Answer, error) {
	return m.Answer{}, nil
}
func (backend) Read(context.Context, m.Principal, string, string, string, int, int) (json.RawMessage, error) {
	return json.RawMessage(`[]`), nil
}
func TestHTTPBoundaries(t *testing.T) {
	s := Server{Store: backend{}, Tokens: map[string]m.Principal{"secret": {Tenant: "trusted", User: "user", Agent: "agent"}}, MetricsToken: "metrics", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	handler := s.Handler()
	for _, tc := range []struct {
		method, path, token, body string
		want                      int
	}{{"GET", "/health", "", "", 200}, {"GET", "/ready", "", "", 200}, {"POST", "/v1/memory/retrieve", "", `{}`, 401}, {"POST", "/v1/memory/retrieve", "secret", `{"tenant":"forged"}`, 400}, {"POST", "/v1/memory/retrieve", "secret", `{} {}`, 400}, {"POST", "/v1/memory/retrieve", "secret", `{}`, 200}, {"POST", "/v1/memory/interactions", "secret", `{}`, 403}, {"POST", "/v1/memory/reinforce", "secret", `{"feedback_type":"implicit"}`, 400}, {"GET", "/metrics", "secret", "", 401}, {"GET", "/metrics", "metrics", "", 200}, {"DELETE", "/v1/memory/groups", "secret", "", 405}} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s %s: %d want %d: %s", tc.method, tc.path, w.Code, tc.want, w.Body)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/memory/retrieve", strings.NewReader(`{"idempotency_key":"body"}`))
	r.Header.Set("Authorization", "Bearer secret")
	r.Header.Set("Idempotency-Key", "header")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal("conflicting idempotency headers accepted")
	}
}
