package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/abhinav054/mentalist/internal/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"math"
	"sort"
	"strings"
	"time"
)

// Store coordinates persistent memory learning and retrieval in PostgreSQL transactions.
type Store struct {
	// Pool owns the runtime database connections; each transaction receives fresh RLS claims.
	Pool *pgxpool.Pool
	// Embed generates normalized vectors under the configured model identity.
	Embed m.EmbeddingProvider
	// Config controls scoring, classification thresholds, search, and feedback timing.
	Config m.Config
	// Classifier interprets session user messages; set during composition before serving concurrent requests.
	Classifier m.Classifier
}

func New(ctx context.Context, url string, e m.EmbeddingProvider, c m.Config) (*Store, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 20
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "15000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "20000"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var unsafe bool
	err = pool.QueryRow(ctx, "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user").Scan(&unsafe)
	if err != nil || unsafe {
		pool.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("runtime database role must not be superuser or BYPASSRLS")
	}
	var dim int
	var metadata []byte
	err = pool.QueryRow(ctx, "SELECT dimensions,configuration FROM embedding_models WHERE id=$1", e.ModelVersion()).Scan(&dim, &metadata)
	if err != nil || dim != e.Dimensions() {
		pool.Close()
		return nil, errors.New("embedding model not registered or dimension mismatch; run prepare")
	}
	if verifier, ok := e.(interface{ ValidateModelMetadata([]byte) error }); ok {
		if err = verifier.ValidateModelMetadata(metadata); err != nil {
			pool.Close()
			return nil, err
		}
	}
	classifier := m.NewSemanticClassifier(e)
	if err = classifier.Warm(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("prepare feedback classifier: %w", err)
	}
	return &Store{pool, e, c, classifier}, nil
}
func (s *Store) begin(ctx context.Context, p m.Principal, session string) (pgx.Tx, error) {
	if p.Tenant == "" || p.User == "" || p.Agent == "" {
		return nil, m.ErrForbidden
	}
	if session != "" {
		if _, err := uuid.Parse(session); err != nil {
			return nil, errors.New("invalid session UUID")
		}
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	g, _ := json.Marshal(p.AllGrants(session))
	_, err = tx.Exec(ctx, `SELECT set_config('memory.tenant',$1,true),set_config('memory.user',$2,true),set_config('memory.agent',$3,true),set_config('memory.grants',$4,true),set_config('hnsw.ef_search',$5,true),set_config('hnsw.iterative_scan','strict_order',true)`, p.Tenant, p.User, p.Agent, string(g), fmt.Sprint(s.Config.EFSearch))
	if err != nil {
		tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}
func lock(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", key)
	return err
}
func hash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func j(v any) string { b, _ := json.Marshal(v); return string(b) }
func vector(v []float32) string {
	b := strings.Builder{}
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%g", x)
	}
	b.WriteByte(']')
	return b.String()
}
func (s *Store) embed(ctx context.Context, text string) ([]float32, error) {
	v, err := s.Embed.Embed(ctx, text)
	if err != nil {
		return nil, err
	}
	if len(v) != s.Embed.Dimensions() {
		return nil, errors.New("embedding dimension mismatch")
	}
	var norm float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil, errors.New("invalid embedding")
		}
		norm += float64(x) * float64(x)
	}
	if math.Abs(norm-1) > .001 {
		return nil, errors.New("embedding provider must normalize output")
	}
	return v, nil
}
func session(ctx context.Context, tx pgx.Tx, p m.Principal, r m.Request) error {
	if _, err := uuid.Parse(r.Session); err != nil {
		return errors.New("session_id must be a UUID")
	}
	_, err := tx.Exec(ctx, `INSERT INTO memory_sessions(id,tenant_id,user_id,agent_id,conversation_id) VALUES($1,$2,$3,$4,$5) ON CONFLICT(id) DO NOTHING`, r.Session, p.Tenant, p.User, p.Agent, r.Conversation)
	if err != nil {
		return err
	}
	var conv string
	err = tx.QueryRow(ctx, `SELECT conversation_id FROM memory_sessions WHERE id=$1 AND tenant_id=$2 AND user_id=$3 AND agent_id=$4`, r.Session, p.Tenant, p.User, p.Agent).Scan(&conv)
	if errors.Is(err, pgx.ErrNoRows) {
		return m.ErrForbidden
	}
	if err == nil && r.Conversation != "" && conv != r.Conversation {
		return errors.New("session conversation mismatch")
	}
	return err
}
func answer(ctx context.Context, tx pgx.Tx, id string, locked bool) (m.Answer, error) {
	a := m.Answer{}
	var raw []byte
	q := `SELECT id,group_id,answer,state,model_id,version FROM memory_answers WHERE id=$1`
	if locked {
		q += " FOR UPDATE"
	}
	err := tx.QueryRow(ctx, q, id).Scan(&a.ID, &a.GroupID, &a.Text, &raw, &a.Model, &a.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, m.ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal(raw, &a.State)
	}
	return a, err
}
func save(ctx context.Context, tx pgx.Tx, p m.Principal, a *m.Answer, before any, event, reason, interaction, key string) error {
	if event == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE memory_answers SET state=$2,version=version+1,updated_at=now() WHERE id=$1`, a.ID, j(a.State))
	if err != nil {
		return err
	}
	var previous any
	if before != nil {
		previous = j(before)
	}
	_, err = tx.Exec(ctx, `INSERT INTO memory_events(id,tenant_id,answer_id,interaction_id,event_type,reason,previous_state,state,idempotency_key) VALUES($1,$2,$3,NULLIF($4,'')::uuid,$5,$6,$7::jsonb,$8::jsonb,$9)`, uuid.NewString(), p.Tenant, a.ID, interaction, event, reason, previous, j(a.State), key)
	a.Version++
	return err
}
func newAnswer(ctx context.Context, tx pgx.Tx, p m.Principal, group, text, model string, v []float32, c m.Config, interaction, key string) (m.Answer, error) {
	a := m.Answer{ID: uuid.NewString(), GroupID: group, Text: text, Model: model, State: m.NewState(c, time.Now().UTC()), Version: 1}
	_, err := tx.Exec(ctx, `INSERT INTO memory_answers(id,tenant_id,group_id,answer,embedding,model_id,state) VALUES($1,$2,$3,$4,$5::vector,$6,$7)`, a.ID, p.Tenant, group, text, vector(v), model, j(a.State))
	if err != nil {
		return a, err
	}
	err = save(ctx, tx, p, &a, nil, "ANSWER_VARIANT_CREATED", "new answer variant", interaction, key)
	return a, err
}
func (s *Store) Record(ctx context.Context, p m.Principal, r m.Request) (map[string]string, error) {
	if r.Prompt == "" && r.RetrievalID != "" {
		input, err := s.resolveResponsePrompt(ctx, p, m.IngestRequest{Session: r.Session, RetrievalID: r.RetrievalID, Context: r.Context})
		if err != nil {
			return nil, err
		}
		r.Prompt, r.Context = input.Prompt, input.Context
		if r.Semantics.Context == "" {
			r.Semantics.Context = m.InferSemantics(r.Prompt, r.Context).Context
		}
	}
	return s.record(ctx, p, r, false)
}
func (s *Store) record(ctx context.Context, p m.Principal, r m.Request, automatic bool) (map[string]string, error) {
	ctx, done := telemetry.Span(ctx, "memory_record")
	defer done()
	if r.Key == "" || len(r.Key) > 200 || r.Prompt == "" || r.Response == "" || r.LLMModel == "" {
		return nil, errors.New("key, prompt, response and llm_model required")
	}
	if r.Scope == "" {
		r.Scope = "user"
		r.ScopeKey = p.User
	}
	if !p.Authorized(r.Scope, r.ScopeKey, r.Session) {
		return nil, m.ErrForbidden
	}
	// Hash the scoped request before receipt lookup and storage defaults mutate it,
	// so retries are compared against the caller's original payload.
	requestHash := hash(r)
	// Generate both embeddings before opening a transaction to avoid holding
	// database locks while waiting for the embedding provider.
	vs, err := s.Embed.EmbedBatch(ctx, []string{r.Prompt, r.Response})
	if err != nil {
		return nil, err
	}
	if len(vs) != 2 || len(vs[0]) != s.Embed.Dimensions() || len(vs[1]) != s.Embed.Dimensions() {
		return nil, errors.New("invalid batch embeddings")
	}
	for _, v := range vs {
		if err = checkVector(v, s.Embed.Dimensions()); err != nil {
			return nil, err
		}
	}
	tx, err := s.begin(ctx, p, r.Session)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Serialize requests sharing a tenant and idempotency key. An identical retry
	// returns the original IDs; reusing the key for another payload is a conflict.
	if err = lock(ctx, tx, p.Tenant+":record:"+r.Key); err != nil {
		return nil, err
	}
	var existing, rhash string
	err = tx.QueryRow(ctx, `SELECT id,request_hash FROM memory_interactions WHERE tenant_id=$1 AND idempotency_key=$2`, p.Tenant, r.Key).Scan(&existing, &rhash)
	if err == nil {
		if rhash != requestHash {
			return nil, m.ErrConflict
		}
		var group, aid, taskID string
		err = tx.QueryRow(ctx, `SELECT e.answer_id,a.group_id FROM memory_answer_evidence e JOIN memory_answers a ON a.id=e.answer_id WHERE e.interaction_id=$1 AND e.kind IN ('generated','feedback_turn') AND a.model_id=(SELECT model_id FROM memory_interactions WHERE id=$1)`, existing).Scan(&aid, &group)
		if err != nil {
			return nil, err
		}
		if err = tx.QueryRow(ctx, `SELECT task_id FROM memory_task_turns WHERE interaction_id=$1`, existing).Scan(&taskID); err != nil {
			return nil, err
		}
		return map[string]string{"interaction_id": existing, "group_id": group, "answer_id": aid, "task_id": taskID}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	// Keep session updates ordered, including retrieval attribution and feedback
	// detection that depend on which interaction came immediately before this one.
	if err = lock(ctx, tx, "session:"+p.Tenant+":"+r.Session); err != nil {
		return nil, err
	}
	if err = session(ctx, tx, p, r); err != nil {
		return nil, err
	}
	if r.Conversation == "" {
		if err = tx.QueryRow(ctx, `SELECT conversation_id FROM memory_sessions WHERE id=$1`, r.Session).Scan(&r.Conversation); err != nil {
			return nil, err
		}
	}
	memoryInfluenced := false
	// A matching retrieval in this session automatically marks the resulting response as memory-influenced.
	if automatic && !r.RetrievalResolved && r.RetrievalID == "" {
		var receipt string
		err = tx.QueryRow(ctx, `SELECT id FROM memory_retrieval_logs WHERE session_id=$1 AND (prompt_fingerprint=$2 OR prompt_fingerprint=$3) AND created_at>COALESCE((SELECT max(created_at) FROM memory_interactions WHERE session_id=$1),'-infinity'::timestamptz) ORDER BY created_at DESC,id DESC LIMIT 1`, r.Session, hash(m.Canonical(r.Prompt)), hash(m.Canonical(""))).Scan(&receipt)
		if err == nil {
			r.RetrievalID = receipt
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	// Usage is accepted only from a prior authorized retrieval receipt.
	if len(r.Retrieved) > 0 || r.RetrievalID != "" {
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT results FROM memory_retrieval_logs WHERE id=$1 AND session_id=$2`, r.RetrievalID, r.Session).Scan(&raw)
		if err != nil {
			return nil, errors.New("valid retrieval receipt required")
		}
		var ret m.Retrieval
		if err = json.Unmarshal(raw, &ret); err != nil {
			return nil, err
		}
		memoryInfluenced = ret.Context != ""
		allowed := map[string]bool{}
		for _, hit := range ret.Matches {
			allowed[hit.Answer.ID] = true
		}
		// References in a task receipt still represent memory available to the
		// model, even though its content was delivered by an earlier retrieval.
		for _, attached := range ret.AlreadyAttached {
			allowed[attached.AnswerID] = true
		}
		if len(r.Retrieved) == 0 {
			for id := range allowed {
				r.Retrieved = append(r.Retrieved, id)
			}
			sort.Strings(r.Retrieved)
		}
		for _, id := range r.Retrieved {
			if !allowed[id] {
				return nil, m.ErrForbidden
			}
		}
	}
	task, err := s.resolveTask(ctx, tx, p, r, vs[0])
	if err != nil {
		return nil, err
	}
	var detected *m.Feedback
	var replacement []float32
	// Automatic ingestion may interpret this turn as feedback on a previous answer.
	if automatic {
		detected, replacement, err = s.previousFeedback(ctx, tx, r, task)
		if err != nil {
			return nil, err
		}
	}
	id := r.InteractionID
	if id == "" {
		id = uuid.NewString()
	}
	if r.Retrieved == nil {
		r.Retrieved = []string{}
	}
	if len(r.Context) == 0 {
		r.Context = json.RawMessage(`{}`)
	}
	if len(r.Tools) == 0 {
		r.Tools = json.RawMessage(`[]`)
	}
	var taskMetadata map[string]json.RawMessage
	if err = json.Unmarshal(r.Context, &taskMetadata); err != nil {
		return nil, err
	}
	if taskMetadata == nil {
		taskMetadata = make(map[string]json.RawMessage)
	}
	taskMetadata["task"] = json.RawMessage(j(task))
	r.Context = json.RawMessage(j(taskMetadata))
	if detected != nil {
		// Preserve neutral follow-up relationships while still learning the new
		// generated answer. Classification metadata is store-owned.
		var metadata map[string]json.RawMessage
		if err = json.Unmarshal(r.Context, &metadata); err != nil {
			return nil, err
		}
		if metadata == nil {
			metadata = make(map[string]json.RawMessage)
		}
		metadata["feedback_relation"] = json.RawMessage(j(detected))
		r.Context = json.RawMessage(j(metadata))
	}
	_, err = tx.Exec(ctx, `INSERT INTO memory_interactions(id,tenant_id,user_id,agent_id,session_id,conversation_id,prompt,response,prompt_embedding,response_embedding,model_id,llm_model,context,tool_calls,retrieved_memory_ids,idempotency_key,request_hash,memory_influenced) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::vector,$10::vector,$11,$12,$13,$14,$15,$16,$17,$18)`, id, p.Tenant, p.User, p.Agent, r.Session, r.Conversation, r.Prompt, r.Response, vector(vs[0]), vector(vs[1]), s.Embed.ModelVersion(), r.LLMModel, r.Context, r.Tools, r.Retrieved, r.Key, requestHash, memoryInfluenced)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO memory_task_turns(interaction_id,task_id,tenant_id,relation,confidence,reason) VALUES($1,$2,$3,$4,$5,$6)`, id, task.ID, p.Tenant, task.Relation, task.Confidence, task.Reason); err != nil {
		return nil, err
	}
	if err = touchTask(ctx, tx, task.ID, r.Prompt); err != nil {
		return nil, err
	}
	if detected != nil && detected.Type != "additional_context" && detected.Type != "clarification" && detected.Type != "formatting" && detected.Type != "regenerate" {
		// Attach feedback turns to the affected answer (or its replacement) instead
		// of learning the current response as a separate generated answer.
		detected.Key = "auto:" + id
		a, e := s.applyFeedbackTx(ctx, tx, p, *detected, id, replacement)
		if e != nil {
			return nil, e
		}
		if a.State.SupersededBy != "" {
			a, e = answer(ctx, tx, a.State.SupersededBy, true)
			if e != nil {
				return nil, e
			}
		}
		_, e = tx.Exec(ctx, `INSERT INTO memory_group_interactions(tenant_id,group_id,interaction_id) VALUES($1,$2,$3)`, p.Tenant, a.GroupID, id)
		if e != nil {
			return nil, e
		}
		_, e = tx.Exec(ctx, `INSERT INTO memory_answer_evidence(tenant_id,answer_id,interaction_id,kind) VALUES($1,$2,$3,'feedback_turn')`, p.Tenant, a.ID, id)
		if e != nil {
			return nil, e
		}
		_, e = tx.Exec(ctx, `UPDATE memory_groups SET interaction_count=interaction_count+1,updated_at=now(),accessed_at=now() WHERE id=$1`, a.GroupID)
		if e != nil {
			return nil, e
		}
		if e = tx.Commit(ctx); e != nil {
			return nil, e
		}
		return map[string]string{"interaction_id": id, "group_id": a.GroupID, "answer_id": a.ID, "task_id": task.ID}, nil
	}
	// Structured semantics select the group; embedding similarity guards against
	// assigning unrelated prompts to the same intent and constraints.
	semantic := r.Semantics.Key(r.Prompt)
	if err = lock(ctx, tx, strings.Join([]string{p.Tenant, r.Scope, r.ScopeKey, s.Embed.ModelVersion(), semantic}, ":")); err != nil {
		return nil, err
	}
	var group string
	var sim float64
	err = tx.QueryRow(ctx, `SELECT id,1-(embedding <=> $6::vector) FROM memory_groups WHERE tenant_id=$1 AND scope=$2 AND scope_key=$3 AND model_id=$4 AND semantic_key=$5`, p.Tenant, r.Scope, r.ScopeKey, s.Embed.ModelVersion(), semantic, vector(vs[0])).Scan(&group, &sim)
	created := false
	if errors.Is(err, pgx.ErrNoRows) {
		created = true
		group = uuid.NewString()
		_, err = tx.Exec(ctx, `INSERT INTO memory_groups(id,tenant_id,user_id,agent_id,scope,scope_key,representative_prompt,embedding,model_id,semantic_key) VALUES($1,$2,$3,$4,$5,$6,$7,$8::vector,$9,$10)`, group, p.Tenant, p.User, p.Agent, r.Scope, r.ScopeKey, r.Prompt, vector(vs[0]), s.Embed.ModelVersion(), semantic)
	} else if err == nil && sim < s.Config.MatchSimilarity {
		return nil, errors.New("structured semantics conflict with embedding; supply a distinct intent or constraints")
	}
	if err != nil {
		return nil, err
	}
	if err = lock(ctx, tx, "group:"+group); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO memory_group_interactions(tenant_id,group_id,interaction_id) VALUES($1,$2,$3)`, p.Tenant, group, id)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE memory_groups SET interaction_count=interaction_count+1,updated_at=now(),accessed_at=now() WHERE id=$1`, group)
	if err != nil {
		return nil, err
	}
	// Match exact text first, then validate Unicode and surrounding whitespace in Go.
	var aid string
	err = tx.QueryRow(ctx, `SELECT id FROM memory_answers WHERE group_id=$1 AND model_id=$2 AND answer=$3 AND 1-(embedding <=> $4::vector)>=$5 ORDER BY created_at LIMIT 1`, group, s.Embed.ModelVersion(), r.Response, vector(vs[1]), s.Config.AnswerSimilarity).Scan(&aid)
	var a m.Answer
	if errors.Is(err, pgx.ErrNoRows) { // SQL equality does not normalize Unicode or whitespace.
		rows, e := tx.Query(ctx, `SELECT id,answer FROM memory_answers WHERE group_id=$1 AND model_id=$2 ORDER BY created_at LIMIT $3`, group, s.Embed.ModelVersion(), s.Config.Candidates)
		if e != nil {
			return nil, e
		}
		for rows.Next() {
			var candidate, text string
			if e = rows.Scan(&candidate, &text); e != nil {
				rows.Close()
				return nil, e
			}
			if m.Canonical(text) == m.Canonical(r.Response) {
				aid = candidate
				break
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return nil, e
		}
		if aid == "" {
			a, err = newAnswer(ctx, tx, p, group, r.Response, s.Embed.ModelVersion(), vs[1], s.Config, id, r.Key+":variant")
		} else {
			err = nil
		}
	}
	if err != nil {
		return nil, err
	}
	if aid != "" {
		// Repeated generated text is weak consistency evidence. Pass retrieval usage
		// into scoring so a memory-influenced response is not treated as independent.
		a, err = answer(ctx, tx, aid, true)
		if err != nil {
			return nil, err
		}
		if err = s.disputeConflict(ctx, tx, p, &a, id, r.Key); err != nil {
			return nil, err
		}
		before := j(a.State)
		f := m.Feedback{Type: "consistent", Session: r.Session, Interaction: id}
		event, e := a.State.Apply(s.Config, f, time.Now().UTC(), memoryInfluenced || len(r.Retrieved) > 0)
		if e != nil {
			return nil, e
		}
		if e = save(ctx, tx, p, &a, json.RawMessage(before), event, "semantically consistent generated answer (weak evidence)", id, r.Key+":consistent"); e != nil {
			return nil, e
		}
	}
	if aid == "" {
		if err = s.disputeConflict(ctx, tx, p, &a, id, r.Key); err != nil {
			return nil, err
		}
	}
	event := "ANSWER_MATCHED"
	if created {
		event = "MEMORY_CREATED"
	} else {
		event = "SEMANTIC_MATCH_FOUND"
	}
	before := json.RawMessage(j(a.State))
	if a.State.Sessions == nil {
		a.State.Sessions = map[string]bool{}
	}
	a.State.Sessions[r.Session] = true
	if err = save(ctx, tx, p, &a, before, event, "intent and contextual constraints validated", id, r.Key+":group"); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO memory_answer_evidence(tenant_id,answer_id,interaction_id,kind) VALUES($1,$2,$3,'generated')`, p.Tenant, a.ID, id)
	if err != nil {
		return nil, err
	}
	// Schedule delayed processing after the feedback window, atomically with the
	// interaction, answer state, and evidence written above.
	_, err = tx.Exec(ctx, `INSERT INTO memory_outbox(id,tenant_id,answer_id,interaction_id,session_id,available_at) VALUES($1,$2,$3,$4,$5,$6)`, uuid.NewString(), p.Tenant, a.ID, id, r.Session, time.Now().Add(s.Config.FeedbackWindow))
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return map[string]string{"interaction_id": id, "group_id": group, "answer_id": a.ID, "task_id": task.ID}, nil
}

func (s *Store) disputeConflict(ctx context.Context, tx pgx.Tx, p m.Principal, a *m.Answer, interaction, key string) error {
	if a.State.Status == "superseded" || a.State.Status == "downgraded" || a.State.Status == "disputed" || a.State.UserCorrected {
		return nil
	}
	var conflict bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_answers WHERE group_id=$1 AND id<>$2 AND state->>'user_corrected'='true' AND state->>'status' IN ('active','reinforced'))`, a.GroupID, a.ID).Scan(&conflict)
	if err != nil {
		return err
	}
	if !conflict {
		return nil
	}
	before := json.RawMessage(j(a.State))
	a.State.Status = "disputed"
	return save(ctx, tx, p, a, before, "MEMORY_DOWNGRADED", "generated answer conflicts with explicit user correction", interaction, key+":conflict")
}

func (s *Store) HealthCheck(ctx context.Context) error {
	if err := s.Pool.Ping(ctx); err != nil {
		return err
	}
	return s.Embed.HealthCheck(ctx)
}

func checkVector(v []float32, dims int) error {
	if len(v) != dims {
		return errors.New("embedding dimension mismatch")
	}
	norm := 0.
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return errors.New("non-finite embedding")
		}
		norm += float64(x) * float64(x)
	}
	if math.Abs(norm-1) > .001 {
		return errors.New("embedding provider must normalize output")
	}
	return nil
}
