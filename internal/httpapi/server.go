package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	m "github.com/abhinav054/mentalist/internal/memory"

	"github.com/abhinav054/mentalist/internal/telemetry"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Backend provides the consumer lifecycle and operational queries used by the HTTP transport.
type Backend interface {
	// Ingest durably queues a bot response and acknowledges it before inference.
	Ingest(context.Context, m.Principal, m.IngestRequest) (m.IngestResult, error)
	// RetrieveMemories returns memories and durably queues the user prompt for background recording.
	RetrieveMemories(context.Context, m.Principal, m.RetrieveRequest) (m.Retrieval, error)
	// HealthCheck verifies database and embedding-provider readiness.
	HealthCheck(context.Context) error
	// Read supplies internal authorized statistics for metrics; it is not an inspection HTTP endpoint.
	Read(context.Context, m.Principal, string, string, string, int, int) (json.RawMessage, error)
}

// Server serves the two memory APIs plus health, readiness, and protected metrics.
type Server struct {
	// Store implements memory operations and operational reads.
	Store Backend
	// Tokens maps bearer secrets to server-trusted principals; configure before serving.
	Tokens map[string]m.Principal
	// Logger records operational request metadata without raw prompts or responses.
	Logger *slog.Logger
	// Requests counts requests through the handler, including operational and unknown routes.
	Requests atomic.Uint64
	// Failures counts errors processed by fail, rather than every non-2xx HTTP response.
	Failures atomic.Uint64
	// Denied counts tracked bearer-authentication failures and recognized access denials.
	Denied atomic.Uint64
	// Latency accumulates handler durations in nanoseconds.
	Latency atomic.Uint64
	// MetricsToken is the separate bearer secret required by GET /metrics.
	MetricsToken string
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/memory/ingest", s.serve)
	mux.HandleFunc("POST /v1/memory/retrieve", s.serve)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { write(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second*3)
		defer cancel()
		if err := s.Store.HealthCheck(ctx); err != nil {
			write(w, 503, map[string]string{"status": "unavailable"})
			return
		}
		write(w, 200, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("GET /metrics", s.metrics)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx, done := telemetry.Span(otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header)), "memory_http")
		defer done()
		r = r.WithContext(ctx)
		s.Requests.Add(1)
		trace := uuid.NewString()
		w.Header().Set("X-Request-ID", trace)
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
		s.Latency.Add(uint64(time.Since(start)))
		s.Logger.Info("http_request", "request_id", trace, "method", r.Method, "trace_id", telemetry.TraceID(ctx), "duration_ms", time.Since(start).Milliseconds())
	})
}

func (s *Server) principal(r *http.Request) (m.Principal, bool) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	h := sha256.Sum256([]byte(token))
	for expected, p := range s.Tokens {
		x := sha256.Sum256([]byte(expected))
		if subtle.ConstantTimeCompare(h[:], x[:]) == 1 {
			return p, true
		}
	}
	return m.Principal{}, false
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errors.New("invalid JSON request")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("request must contain one JSON value")
	}
	return nil
}
func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func (s *Server) fail(w http.ResponseWriter, err error) {
	s.Failures.Add(1)
	status := 400
	message := err.Error()
	switch {
	case errors.Is(err, m.ErrForbidden):
		status = 403
		s.Denied.Add(1)
	case errors.Is(err, m.ErrNotFound):
		status = 404
	case errors.Is(err, m.ErrConflict):
		status = 409
	default: // Never expose SQL, prompt contents, or infrastructure details.
		if strings.Contains(message, "SQLSTATE") || strings.Contains(message, "conn") || strings.Contains(message, "timeout") || strings.Contains(message, "context canceled") {
			status = 503
			message = "operation unavailable"
		}
	}
	write(w, status, map[string]string{"error": message})
}
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	p, ok := s.principal(r)
	if !ok {
		s.Denied.Add(1)
		write(w, 401, map[string]string{"error": "valid bearer token required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if r.URL.Path == "/v1/memory/ingest" {
		var input m.IngestRequest
		if err := decode(w, r, &input); err != nil {
			s.fail(w, err)
			return
		}
		if err := idempotency(r, &input.Key); err != nil {
			s.fail(w, err)
			return
		}
		out, err := s.Store.Ingest(ctx, p, input)
		if err != nil {
			s.fail(w, err)
			return
		}
		write(w, http.StatusAccepted, out)
		return
	}
	var input m.RetrieveRequest
	if err := decode(w, r, &input); err != nil {
		s.fail(w, err)
		return
	}
	if err := idempotency(r, &input.Key); err != nil {
		s.fail(w, err)
		return
	}
	out, err := s.Store.RetrieveMemories(ctx, p, input)
	if err != nil {
		s.fail(w, err)
		return
	}
	write(w, 200, out)
}
func idempotency(r *http.Request, key *string) error {
	if header := r.Header.Get("Idempotency-Key"); header != "" {
		if *key != "" && *key != header {
			return errors.New("idempotency key mismatch")
		}
		*key = header
	}
	if *key == "" || len(*key) > 200 {
		return errors.New("idempotency key required (maximum 200 characters)")
	}
	return nil
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	if s.MetricsToken == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.MetricsToken)) != 1 {
		w.WriteHeader(401)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# TYPE memory_http_requests_total counter\nmemory_http_requests_total %d\n# TYPE memory_http_failures_total counter\nmemory_http_failures_total %d\n# TYPE memory_access_denied_total counter\nmemory_access_denied_total %d\n# TYPE memory_http_duration_seconds_total counter\nmemory_http_duration_seconds_total %g\n", s.Requests.Load(), s.Failures.Load(), s.Denied.Load(), float64(s.Latency.Load())/1e9)
	telemetry.Write(w)
	telemetry.WriteQuality(w)
	// Separate labeled authorized views avoid accidentally aggregating overlapping grants.
	seen := map[string]bool{}
	for _, p := range s.Tokens {
		identity := sha256.Sum256([]byte(p.Tenant + "\x00" + p.User + "\x00" + p.Agent))
		label := fmt.Sprintf("%x", identity[:8])
		if seen[label] {
			continue
		}
		seen[label] = true
		ctx, cancel := context.WithTimeout(r.Context(), time.Second*3)
		raw, err := s.Store.Read(ctx, p, "", "statistics", "", 1, 0)
		cancel()
		if err != nil {
			telemetry.Add("memory_metrics_collection_failures_total", 1)
			continue
		}
		var values map[string]float64
		if json.Unmarshal(raw, &values) != nil {
			continue
		}
		for _, name := range []string{"interactions", "groups", "answers", "superseded", "average_confidence", "corrections", "retrievals", "retrieval_hits", "contradictions", "reinforcement_events", "downgrading_events"} {
			fmt.Fprintf(w, "memory_persistent_%s{principal=%q} %g\n", name, label, values[name])
		}
	}
}
