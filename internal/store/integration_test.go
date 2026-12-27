package store

import (
	"context"
	"encoding/json"
	"fmt"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/abhinav054/mentalist/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fixture provider isolates database semantics; the embedding package separately exercises real ONNX inference.
type fixture struct{}

func (fixture) Dimensions() int                   { return 3 }
func (fixture) ModelVersion() string              { return "test-v1" }
func (fixture) HealthCheck(context.Context) error { return nil }
func (fixture) Embed(_ context.Context, s string) ([]float32, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "aws":
		return []float32{0, 1, 0}, nil
	case "azure":
		return []float32{0, 0, 1}, nil
	}
	return []float32{1, 0, 0}, nil
}
func (f fixture) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := [][]float32{}
	for _, text := range texts {
		v, e := f.Embed(ctx, text)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, nil
}
func testStore(t testing.TB) (*Store, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to a PostgreSQL administrator URL; tests create an isolated database")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	name := "memory_test_" + suffix
	role := "memory_test_role_" + suffix
	password := uuid.NewString()
	if _, err = admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Exec(ctx, `CREATE ROLE `+role+` LOGIN PASSWORD '`+password+`' NOSUPERUSER NOBYPASSRLS`); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	owner, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = owner.Exec(ctx, migrations.Initial+migrations.Ingestion+migrations.UserPrompts+migrations.AsyncIngestion+migrations.Tasks); err != nil {
		t.Fatal(err)
	}
	if _, err = owner.Exec(ctx, `INSERT INTO embedding_models(id,version,dimensions,configuration) VALUES('test-v1','test-v1',3,'{}'); CREATE INDEX test_hnsw ON memory_groups USING hnsw ((embedding::vector(3)) vector_cosine_ops) WHERE model_id='test-v1'`); err != nil {
		t.Fatal(err)
	}
	if _, err = owner.Exec(ctx, `GRANT USAGE ON SCHEMA public TO `+role+`; GRANT SELECT,INSERT,UPDATE ON ALL TABLES IN SCHEMA public TO `+role+`; GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO `+role); err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	c := m.DefaultConfig()
	c.SessionCap = 1000
	c.WindowCap = 1000
	c.FeedbackWindow = time.Millisecond
	s, err := New(ctx, u.String(), fixture{}, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Pool.Close()
		owner.Close()
		admin.Exec(ctx, `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Exec(ctx, `DROP ROLE `+role)
		admin.Close()
	})
	return s, owner
}
func TestPostgresLifecycle(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "tenant-a", User: "alice", Agent: "agent-a"}
	r := m.Request{Key: "first", Session: uuid.NewString(), Conversation: "conversation", Prompt: "Which cloud?", Response: "AWS", LLMModel: "test-llm", Semantics: m.Semantics{Intent: "cloud", Entities: map[string]string{"project": "a"}}}
	first, err := s.Record(ctx, p, r)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Record(ctx, p, r)
	if err != nil || again["interaction_id"] != first["interaction_id"] {
		t.Fatal("idempotency", again, err)
	}
	changed := r
	changed.Response = "Azure"
	if _, err = s.Record(ctx, p, changed); err != m.ErrConflict {
		t.Fatal("idempotency conflict", err)
	}
	t.Run("grouping_and_independent_scores", func(t *testing.T) {
		r2 := r
		r2.Key = "paraphrase"
		r2.Prompt = "What cloud platform hosts us?"
		r2.Session = uuid.NewString()
		r2.Response = r.Response
		second, e := s.Record(ctx, p, r2)
		if e != nil || second["group_id"] != first["group_id"] || second["answer_id"] != first["answer_id"] {
			t.Fatal(second, e)
		}
		st, e := s.Replay(ctx, p, r.Session, first["answer_id"], time.Now())
		if e != nil || st.Positive <= 0 || st.Status != "provisional" {
			t.Fatal(st, e)
		}
		other := r
		other.Key = "different-context"
		other.Semantics.Constraints = map[string]string{"region": "eu"}
		different, e := s.Record(ctx, p, other)
		if e != nil || different["group_id"] == first["group_id"] {
			t.Fatal("constraints merged", different, e)
		}
	})
	t.Run("retrieval_and_loop_protection", func(t *testing.T) {
		req := r
		req.Key = "retrieve"
		ret, e := s.Retrieve(ctx, p, req)
		if e != nil || len(ret.Matches) == 0 {
			t.Fatal(ret, e)
		}
		before, e := s.Replay(ctx, p, r.Session, first["answer_id"], time.Now())
		if e != nil {
			t.Fatal(e)
		}
		req.Key = "receipt-response"
		req.RetrievalID = ret.ID
		req.Retrieved = []string{first["answer_id"]}
		if _, e = s.Record(ctx, p, req); e != nil {
			t.Fatal(e)
		}
		after, _ := s.Replay(ctx, p, r.Session, first["answer_id"], time.Now())
		if after.Positive-before.Positive > .051 {
			t.Fatal("memory loop", before, after)
		}
		req.Key = "forged-receipt"
		req.Retrieved = []string{uuid.NewString()}
		if _, e = s.Record(ctx, p, req); e != m.ErrForbidden {
			t.Fatal("forged memory usage accepted", e)
		}
	})
	t.Run("late_correction_and_history", func(t *testing.T) {
		time.Sleep(2 * time.Millisecond)
		if _, e := s.Drain(ctx, p, r.Session); e != nil {
			t.Fatal(e)
		}
		before, _ := s.Replay(ctx, p, r.Session, first["answer_id"], time.Now())
		if before.ImplicitCount == 0 {
			t.Fatal("outbox did not record implicit evidence")
		}
		f := m.Feedback{Key: "positive", Session: r.Session, Interaction: first["interaction_id"], Answer: first["answer_id"], Type: "acceptance", Confidence: 1}
		a, e := s.Feedback(ctx, p, f)
		if e != nil || a.State.Status != "active" {
			t.Fatal(a, e)
		}
		duplicate, e := s.Feedback(ctx, p, f)
		if e != nil || duplicate.State.Positive != a.State.Positive {
			t.Fatal("duplicate feedback", e)
		}
		f.Key = "correction"
		f.Type = "explicit_correction"
		f.Message = "That's incorrect. We migrated to Azure."
		f.Replacement = "Azure"
		f.Temporal = true
		corrected, e := s.Feedback(ctx, p, f)
		if e != nil || corrected.State.Status != "superseded" || corrected.State.SupersededBy == "" || corrected.State.ImplicitCount >= before.ImplicitCount {
			t.Fatal(corrected, e)
		}
		ret, e := s.Retrieve(ctx, p, m.Request{Key: "after-correction", Session: r.Session, Conversation: r.Conversation, Prompt: r.Prompt, Semantics: r.Semantics})
		if e != nil || len(ret.Matches) == 0 || ret.Matches[0].Answer.Text != "Azure" {
			t.Fatal(ret, e)
		}
		for _, hit := range ret.Matches {
			if hit.Answer.ID == first["answer_id"] {
				t.Fatal("superseded memory retrieved")
			}
		}
		raw, e := s.Read(ctx, p, r.Session, "history", first["answer_id"], 100, 0)
		if e != nil || !strings.Contains(string(raw), "MEMORY_SUPERSEDED") {
			t.Fatal(string(raw), e)
		}
		st, e := s.Replay(ctx, p, r.Session, first["answer_id"], time.Now())
		if e != nil || st.Status != corrected.State.Status || st.Positive != corrected.State.Positive {
			t.Fatal("ledger replay mismatch", e)
		}
		resurrect := r
		resurrect.Key = "stale-generated-answer"
		out, e := s.Record(ctx, p, resurrect)
		if e != nil || out["answer_id"] != first["answer_id"] {
			t.Fatal("known correction duplicated", out, e)
		}
		st, _ = s.Replay(ctx, p, r.Session, first["answer_id"], time.Now())
		if st.Status != "superseded" {
			t.Fatal("stale answer reactivated")
		}
	})
	t.Run("tenant_and_user_isolation", func(t *testing.T) {
		for _, other := range []m.Principal{{Tenant: "tenant-b", User: p.User, Agent: p.Agent}, {Tenant: p.Tenant, User: "bob", Agent: p.Agent}} {
			ret, e := s.Retrieve(ctx, other, m.Request{Key: uuid.NewString(), Session: uuid.NewString(), Prompt: r.Prompt, Semantics: r.Semantics})
			if e != nil || len(ret.Matches) != 0 {
				t.Fatal("cross identity leak", ret, e)
			}
			if _, e = s.Read(ctx, other, "", "answer", first["answer_id"], 1, 0); e != m.ErrNotFound {
				t.Fatal("answer leak", e)
			}
		}
		raw, e := s.Read(ctx, p, "", "statistics", "", 1, 0)
		if e != nil || !json.Valid(raw) {
			t.Fatal(e)
		}
		tx, e := s.begin(ctx, p, r.Session)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		_, e = tx.Exec(ctx, `UPDATE memory_interactions SET response='poisoned' WHERE id=$1`, first["interaction_id"])
		if e == nil {
			t.Fatal("immutable interaction updated")
		}
	})
	t.Run("session_scope_cannot_be_guessed", func(t *testing.T) {
		req := r
		req.Key = "session-private"
		req.Scope = "session"
		req.ScopeKey = req.Session
		out, e := s.Record(ctx, p, req)
		if e != nil {
			t.Fatal(e)
		}
		other := m.Principal{Tenant: p.Tenant, User: "mallory", Agent: p.Agent}
		if _, e = s.Read(ctx, other, req.Session, "answer", out["answer_id"], 1, 0); e != m.ErrNotFound {
			t.Fatal("guessed session leaked", e)
		}
		if _, e = s.Replay(ctx, other, req.Session, out["answer_id"], time.Now()); e != m.ErrNotFound {
			t.Fatal("guessed session ledger leaked", e)
		}
	})
	t.Run("concurrent_reinforcement", func(t *testing.T) {
		const count = 12
		var wg sync.WaitGroup
		errors := make(chan error, count)
		ids := make(chan string, count)
		for i := 0; i < count; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				req := r
				req.Key = fmt.Sprint("concurrent-", i)
				req.Session = uuid.NewString()
				req.Semantics = m.Semantics{Intent: "concurrency"}
				out, e := s.Record(ctx, p, req)
				if e != nil {
					errors <- e
					return
				}
				a, e := s.Feedback(ctx, p, m.Feedback{Key: req.Key + ":confirm", Session: req.Session, Interaction: out["interaction_id"], Answer: out["answer_id"], Type: "acceptance", Confidence: 1})
				if e != nil {
					errors <- e
					return
				}
				ids <- a.ID
			}(i)
		}
		wg.Wait()
		close(errors)
		close(ids)
		for e := range errors {
			t.Error(e)
		}
		id := ""
		for v := range ids {
			if id != "" && v != id {
				t.Fatal("duplicate answer variant")
			}
			id = v
		}
		if id == "" {
			t.FailNow()
		}
		st, e := s.Replay(ctx, p, r.Session, id, time.Now())
		if e != nil || st.PositiveCount != count {
			t.Fatal("lost updates", st, e)
		}
	})
	t.Run("non_corrections_and_partial", func(t *testing.T) {
		req := r
		req.Key = "partial-source"
		req.Semantics = m.Semantics{Intent: "partial"}
		out, e := s.Record(ctx, p, req)
		if e != nil {
			t.Fatal(e)
		}
		f := m.Feedback{Key: "followup", Session: req.Session, Interaction: out["interaction_id"], Answer: out["answer_id"], Message: "Why did you choose this?"}
		a, e := s.Feedback(ctx, p, f)
		if e != nil || a.State.Corrections != 0 {
			t.Fatal(a, e)
		}
		f.Key = "partial"
		f.Type = "partial_correction"
		f.Replacement = "The region is Europe"
		f.Confidence = 1
		a, e = s.Feedback(ctx, p, f)
		if e != nil || a.State.Status != "disputed" || a.State.SupersededBy != "" || len(a.State.PartialCorrections) != 1 {
			t.Fatal(a, e)
		}
	})
	t.Run("restart_and_reclassification", func(t *testing.T) {
		var payload []byte
		var feedbackID string
		if e := owner.QueryRow(ctx, `SELECT id,payload FROM memory_feedback WHERE idempotency_key='correction'`).Scan(&feedbackID, &payload); e != nil {
			t.Fatal(e)
		}
		f := m.Feedback{Key: "reverse-correction", Session: r.Session, Interaction: first["interaction_id"], Answer: first["answer_id"], Type: "reclassify", Reverses: feedbackID, Confidence: 1}
		a, e := s.Feedback(ctx, p, f)
		if e != nil || a.State.Status != "active" || a.State.SupersededBy != "" {
			t.Fatal(a, e)
		}
		reopened, e := New(ctx, s.Pool.Config().ConnString(), fixture{}, s.Config)
		if e != nil {
			t.Fatal(e)
		}
		defer reopened.Pool.Close()
		st, e := reopened.Replay(ctx, p, r.Session, first["answer_id"], time.Now())
		if e != nil || st.Status != a.State.Status || st.Positive != a.State.Positive {
			t.Fatal("restart mismatch", st, e)
		}
	})
}

// versionTwo reuses fixture vectors under a distinct model identity to test upgrades.
type versionTwo struct{ fixture }

func (versionTwo) ModelVersion() string { return "test-v2" }
func TestModelUpgradeAndWorkerConcurrency(t *testing.T) {
	s, owner := testStore(t)
	ctx := context.Background()
	p := m.Principal{Tenant: "concurrent-worker", User: "owner", Agent: "agent"}
	session := uuid.NewString()
	targets := []map[string]string{}
	for i := 0; i < 4; i++ {
		out, err := s.Record(ctx, p, m.Request{Key: fmt.Sprint("seed-", i), Session: session, Conversation: "worker", Prompt: "cloud?", Response: "AWS", LLMModel: "test", Semantics: m.Semantics{Intent: fmt.Sprint("topic-", i%2)}})
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, out)
	}
	time.Sleep(2 * time.Millisecond)
	var wg sync.WaitGroup
	errs := make(chan error, 21)
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_, err := s.Drain(ctx, p, session)
			if err != nil {
				errs <- err
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			_, err := s.Retrieve(ctx, p, m.Request{Key: fmt.Sprint("parallel-retrieve-", i), Session: session, Conversation: "worker", Prompt: "cloud?"})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := s.Feedback(ctx, p, m.Feedback{Key: "concurrent-correction", Session: session, Interaction: targets[0]["interaction_id"], Answer: targets[0]["answer_id"], Type: "explicit_correction", Replacement: "Azure", Confidence: 1})
		if err != nil {
			errs <- err
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	if _, err := owner.Exec(ctx, `INSERT INTO embedding_models(id,version,dimensions,configuration) VALUES('test-v2','test-v2',3,'{}')`); err != nil {
		t.Fatal(err)
	}
	upgraded := *s
	upgraded.Embed = versionTwo{}
	if err := upgraded.Reembed(ctx, p, "test-v1"); err != nil {
		t.Fatal(err)
	}
	ret, err := upgraded.Retrieve(ctx, p, m.Request{Key: "upgraded", Session: session, Conversation: "worker", Prompt: "cloud?"})
	if err != nil || len(ret.Matches) == 0 {
		t.Fatal(ret, err)
	}
	for _, hit := range ret.Matches {
		if hit.Answer.Model != "test-v2" {
			t.Fatal("mixed embedding versions")
		}
	}
	if err := upgraded.Reembed(ctx, p, "test-v1"); err != nil {
		t.Fatal("restartable reembedding", err)
	}
}
