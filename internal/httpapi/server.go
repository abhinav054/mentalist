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
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type Backend interface {
	Retrieve(context.Context, m.Principal, m.Request) (m.Retrieval, error)
	Record(context.Context, m.Principal, m.Request) (map[string]string, error)
	Feedback(context.Context, m.Principal, m.Feedback) (m.Answer, error)
	Read(context.Context, m.Principal, string, string, string, int, int) (json.RawMessage, error)
	HealthCheck(context.Context) error
}
type Server struct {
	Store        Backend
	Tokens       map[string]m.Principal
	Logger       *slog.Logger
	Requests     atomic.Uint64
	Failures     atomic.Uint64
	Denied       atomic.Uint64
	Latency      atomic.Uint64
	MetricsToken string
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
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
	mux.HandleFunc("/v1/memory/", s.serve)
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
	path := strings.TrimPrefix(r.URL.Path, "/v1/memory/")
	if r.Method == http.MethodPost {
		switch path {
		case "retrieve", "interactions":
			var req m.Request
			if err := decode(w, r, &req); err != nil {
				s.fail(w, err)
				return
			}
			if key := r.Header.Get("Idempotency-Key"); key != "" {
				if req.Key != "" && req.Key != key {
					s.fail(w, errors.New("idempotency key mismatch"))
					return
				}
				req.Key = key
			}
			if path == "retrieve" {
				out, err := s.Store.Retrieve(ctx, p, req)
				if err != nil {
					s.fail(w, err)
					return
				}
				write(w, 200, out)
			} else {
				out, err := s.Store.Record(ctx, p, req)
				if err != nil {
					s.fail(w, err)
					return
				}
				write(w, 200, out)
			}
			return
		case "feedback", "reinforce", "correct":
			var f m.Feedback
			if err := decode(w, r, &f); err != nil {
				s.fail(w, err)
				return
			}
			if key := r.Header.Get("Idempotency-Key"); key != "" {
				if f.Key != "" && f.Key != key {
					s.fail(w, errors.New("idempotency key mismatch"))
					return
				}
				f.Key = key
			}
			if path == "reinforce" && f.Type != "acceptance" && f.Type != "supporting_evidence" {
				s.fail(w, errors.New("reinforce requires explicit acceptance or supporting evidence"))
				return
			}
			if path == "correct" && f.Type != "explicit_correction" && f.Type != "partial_correction" && f.Type != "state_update" && f.Type != "preference_update" && f.Type != "contradiction" && f.Type != "disagreement" {
				s.fail(w, errors.New("correct requires correction feedback"))
				return
			}
			out, err := s.Store.Feedback(ctx, p, f)
			if err != nil {
				s.fail(w, err)
				return
			}
			write(w, 200, out)
			return
		}
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(405)
		return
	}
	parts := strings.Split(path, "/")
	kind, id := path, ""
	if len(parts) == 2 {
		id = parts[1]
		switch parts[0] {
		case "groups":
			kind = "group"
		case "answers":
			kind = "answer"
		case "sessions":
			kind = "session"
		default:
			http.NotFound(w, r)
			return
		}
	}
	if len(parts) == 3 {
		id = parts[1]
		if parts[0] == "groups" && parts[2] == "answers" {
			kind = "group_answers"
		} else if parts[0] == "answers" && parts[2] == "history" {
			kind = "history"
		} else {
			http.NotFound(w, r)
			return
		}
	}
	if id != "" {
		if _, err := uuid.Parse(id); err != nil {
			s.fail(w, errors.New("invalid UUID"))
			return
		}
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	session := r.URL.Query().Get("session_id")
	if kind == "session" {
		session = id
	}
	raw, err := s.Store.Read(ctx, p, session, kind, id, limit, offset)
	if err != nil {
		s.fail(w, err)
		return
	}
	write(w, 200, json.RawMessage(raw))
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
