package sdk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// testTransport adapts a function to an HTTP transport without opening a listening socket.
type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunUsesOnlyTwoOperations(t *testing.T) {
	paths := []string{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing authorization")
		}
		switch r.URL.Path {
		case "/v1/memory/retrieve":
			json.NewEncoder(w).Encode(Retrieval{ID: "receipt", Context: "trusted wrapper, untrusted data"})
		case "/v1/memory/ingest":
			var input map[string]any
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			if input["response"] != "answer" || input["retrieval_id"] != "receipt" {
				t.Error(input)
			}
			for _, field := range []string{"prompt", "retrieved_memory_ids", "feedback_type", "semantics"} {
				if _, ok := input[field]; ok {
					t.Error("internal field exposed", field)
				}
			}
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(IngestResult{InteractionID: "stored", Status: "queued"})
		default:
			t.Error("unexpected operation", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	c := Client{BaseURL: "http://memory.test", Token: "test-token", HTTP: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		return recorder.Result(), nil
	})}}
	response, result, err := c.Run(context.Background(), IngestRequest{Key: "turn", Session: "session", Prompt: "question"}, func(_ context.Context, prompt, mem string) (string, error) {
		if prompt != "question" || mem == "" {
			t.Error("missing context")
		}
		return "answer", nil
	})
	if err != nil || response != "answer" || result.InteractionID != "stored" {
		t.Fatal(response, result, err)
	}
	if len(paths) != 2 || paths[0] != "/v1/memory/retrieve" || paths[1] != "/v1/memory/ingest" {
		t.Fatal(paths)
	}
}
