package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"sort"
	"strings"
	"time"
)

// Feedback is an internal maintenance operation. Consumers ingest complete turns instead.
func (s *Store) Feedback(ctx context.Context, p m.Principal, f m.Feedback) (m.Answer, error) {
	var empty m.Answer
	if f.Key == "" || f.Interaction == "" || f.Answer == "" || f.Session == "" {
		return empty, errors.New("key, target interaction, target answer and session required")
	}
	if f.EffectiveAt != nil && f.EffectiveAt.After(time.Now()) {
		return empty, errors.New("effective_at cannot be in the future")
	}
	if f.Confidence < 0 || f.Confidence > 1 {
		return empty, errors.New("invalid classification confidence")
	}
	if f.Type == "" {
		classified, err := s.Classifier.Classify(ctx, f.Message, f.Interaction, f.Answer)
		if err != nil {
			return empty, err
		}
		classified.Key = f.Key
		classified.Session = f.Session
		f = classified
	}
	if f.Type == "implicit" || f.Type == "consistent" || f.Type == "retrieval" {
		return empty, errors.New("internal evidence type cannot be submitted")
	}
	var replacement []float32
	var err error
	if f.Replacement != "" {
		replacement, err = s.embed(ctx, f.Replacement)
		if err != nil {
			return empty, err
		}
	}
	message := f.Message
	if message == "" {
		message = f.Type
	}
	msgv, err := s.embed(ctx, message)
	if err != nil {
		return empty, err
	}
	tx, err := s.begin(ctx, p, f.Session)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback(ctx)
	if err = lock(ctx, tx, p.Tenant+":feedback:"+f.Key); err != nil {
		return empty, err
	}
	var oldID, oldHash string
	err = tx.QueryRow(ctx, `SELECT answer_id,request_hash FROM memory_feedback WHERE tenant_id=$1 AND idempotency_key=$2`, p.Tenant, f.Key).Scan(&oldID, &oldHash)
	if err == nil {
		if oldHash != hash(f) {
			return empty, m.ErrConflict
		}
		return answer(ctx, tx, oldID, false)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return empty, err
	}
	var conversation string
	err = tx.QueryRow(ctx, `SELECT i.conversation_id FROM memory_interactions i JOIN memory_answer_evidence e ON e.interaction_id=i.id WHERE i.id=$1 AND e.answer_id=$2 AND e.kind='generated' AND i.session_id=$3`, f.Interaction, f.Answer, f.Session).Scan(&conversation)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, m.ErrNotFound
	}
	if err != nil {
		return empty, err
	}
	correctionID := uuid.NewString()
	rv := msgv
	if replacement != nil {
		rv = replacement
	}
	_, err = tx.Exec(ctx, `INSERT INTO memory_interactions(id,tenant_id,user_id,agent_id,session_id,conversation_id,prompt,response,prompt_embedding,response_embedding,model_id,llm_model,context,tool_calls,idempotency_key,request_hash) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::vector,$10::vector,$11,'user-feedback',$12,'[]',$13,$14)`, correctionID, p.Tenant, p.User, p.Agent, f.Session, conversation, message, f.Replacement, vector(msgv), vector(rv), s.Embed.ModelVersion(), j(map[string]string{"target_interaction_id": f.Interaction, "target_answer_id": f.Answer}), "feedback:"+f.Key, hash(f))
	if err != nil {
		return empty, err
	}
	// Explicit feedback inherits its validated target's task identity.
	_, err = tx.Exec(ctx, `INSERT INTO memory_task_turns(interaction_id,task_id,tenant_id,relation,confidence,reason) SELECT $1,task_id,$2,'same_task',1,'explicit feedback target' FROM memory_task_turns WHERE interaction_id=$3`, correctionID, p.Tenant, f.Interaction)
	if err != nil {
		return empty, err
	}
	a, err := s.applyFeedbackTx(ctx, tx, p, f, correctionID, replacement)
	if err != nil {
		return empty, err
	}
	return a, tx.Commit(ctx)
}

func (s *Store) applyFeedbackTx(ctx context.Context, tx pgx.Tx, p m.Principal, f m.Feedback, correctionID string, replacement []float32) (m.Answer, error) {
	var empty m.Answer
	var err error
	// Lock the semantic group first, establishing a common lock order with Record and correction variant updates.
	var group string
	err = tx.QueryRow(ctx, `SELECT group_id FROM memory_answers WHERE id=$1`, f.Answer).Scan(&group)
	if err != nil {
		return empty, m.ErrNotFound
	}
	var scope, key, model, semantic string
	err = tx.QueryRow(ctx, `SELECT scope,scope_key,model_id,semantic_key FROM memory_groups WHERE id=$1`, group).Scan(&scope, &key, &model, &semantic)
	if err != nil {
		return empty, err
	}
	if err = lock(ctx, tx, strings.Join([]string{p.Tenant, scope, key, model, semantic}, ":")); err != nil {
		return empty, err
	}
	if err = lock(ctx, tx, "group:"+group); err != nil {
		return empty, err
	}
	a, err := answer(ctx, tx, f.Answer, true)
	if err != nil {
		return empty, err
	}
	var dependent bool
	if err = tx.QueryRow(ctx, `SELECT (cardinality(retrieved_memory_ids)>0 OR memory_influenced) FROM memory_interactions WHERE id=$1 AND session_id=$2`, f.Interaction, f.Session).Scan(&dependent); err != nil {
		return empty, err
	}
	requestHash := hash(f)
	before := a.State
	beforeRaw := json.RawMessage(j(before))
	now := time.Now().UTC()
	event := ""
	if f.Type == "reclassify" {
		if err = s.reverse(ctx, tx, p, &a, f); err != nil {
			return empty, err
		}
		event = "FEEDBACK_RECLASSIFIED"
	} else {
		event, err = a.State.Apply(s.Config, f, now, dependent)
		if err != nil {
			return empty, err
		}
	}
	feedbackID := uuid.NewString()
	_, err = tx.Exec(ctx, `INSERT INTO memory_feedback(id,tenant_id,answer_id,interaction_id,kind,payload,idempotency_key,request_hash) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, feedbackID, p.Tenant, f.Answer, f.Interaction, f.Type, j(f), f.Key, requestHash)
	if err != nil {
		return empty, err
	}
	correction := f.Type == "explicit_correction" || f.Type == "preference_update" || f.Type == "state_update" || f.Type == "contradiction"
	if correction && f.Confidence >= s.Config.ClassificationMin && f.Replacement != "" && m.Canonical(f.Replacement) != m.Canonical(a.Text) {
		var replacementID string
		err = tx.QueryRow(ctx, `SELECT id FROM memory_answers WHERE group_id=$1 AND model_id=$2 AND answer=$3 AND id<>$4 AND state->>'status'<>'superseded' ORDER BY created_at LIMIT 1`, a.GroupID, s.Embed.ModelVersion(), f.Replacement, a.ID).Scan(&replacementID)
		var next m.Answer
		if errors.Is(err, pgx.ErrNoRows) {
			next, err = newAnswer(ctx, tx, p, a.GroupID, f.Replacement, s.Embed.ModelVersion(), replacement, s.Config, correctionID, f.Key+":replacement")
		} else if err == nil {
			next, err = answer(ctx, tx, replacementID, true)
		}
		if err != nil {
			return empty, err
		}
		nextBefore := json.RawMessage(j(next.State))
		next.State.UserCorrected = true
		next.State.Status = "active"
		next.State.SupersededBy = ""
		next.State.ValidUntil = nil
		next.State.Positive += s.Config.Explicit
		next.State.PositiveCount++
		next.State.LastReinforced = &now
		next.State.Score(s.Config)
		if f.Temporal && f.EffectiveAt != nil {
			next.State.ValidFrom = *f.EffectiveAt
		}
		if err = save(ctx, tx, p, &next, nextBefore, "MEMORY_REINFORCED", "user supplied replacement answer", correctionID, f.Key+":replacement_evidence"); err != nil {
			return empty, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO memory_answer_evidence(tenant_id,answer_id,interaction_id,kind) VALUES($1,$2,$3,'user_correction')`, p.Tenant, next.ID, correctionID)
		if err != nil {
			return empty, err
		}
		a.State.SupersededBy = next.ID
		a.State.Status = "superseded"
		if f.Temporal {
			until := now
			if f.EffectiveAt != nil {
				until = *f.EffectiveAt
			}
			a.State.ValidUntil = &until
		}
		event = "MEMORY_SUPERSEDED"
	}
	if event != "" {
		if err = save(ctx, tx, p, &a, beforeRaw, event, "feedback "+feedbackID+": "+f.Type, correctionID, f.Key+":apply"); err != nil {
			return empty, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE memory_outbox SET processed_at=now() WHERE interaction_id=$1 AND processed_at IS NULL`, f.Interaction)
	if err != nil {
		return empty, err
	}
	return a, nil
}

func (s *Store) reverse(ctx context.Context, tx pgx.Tx, p m.Principal, a *m.Answer, f m.Feedback) error {
	if f.Reverses == "" {
		return errors.New("reverses_feedback_id required")
	}
	var key string
	err := tx.QueryRow(ctx, `SELECT idempotency_key FROM memory_feedback WHERE id=$1 AND answer_id=$2 AND kind<>'reclassify'`, f.Reverses, a.ID).Scan(&key)
	if err != nil {
		return m.ErrNotFound
	}
	var already bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_feedback WHERE answer_id=$1 AND kind='reclassify' AND payload->>'reverses_feedback_id'=$2)`, a.ID, f.Reverses).Scan(&already)
	if err != nil {
		return err
	}
	if already {
		return errors.New("feedback already reversed")
	}
	var pre, post []byte
	var seq int64
	err = tx.QueryRow(ctx, `SELECT previous_state,state,sequence FROM memory_events WHERE answer_id=$1 AND idempotency_key=$2`, a.ID, key+":apply").Scan(&pre, &post, &seq)
	if err != nil {
		return errors.New("feedback has no state transition")
	}
	var later bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_events WHERE answer_id=$1 AND sequence>$2 AND event_type NOT IN ('MEMORY_RETRIEVED','SEMANTIC_MATCH_FOUND','ANSWER_MATCHED'))`, a.ID, seq).Scan(&later)
	if err != nil {
		return err
	}
	if later {
		return errors.New("later evidence exists; reclassify newest feedback first")
	}
	var previous, updated m.State
	if err = json.Unmarshal(pre, &previous); err != nil {
		return err
	}
	if err = json.Unmarshal(post, &updated); err != nil {
		return err
	}
	retrievals := a.State.Retrievals
	previous.Retrievals = retrievals
	if updated.SupersededBy != "" && updated.SupersededBy != previous.SupersededBy {
		next, err := answer(ctx, tx, updated.SupersededBy, true)
		if err != nil {
			return err
		}
		nb := json.RawMessage(j(next.State))
		next.State.Status = "disputed"
		if err = save(ctx, tx, p, &next, nb, "MEMORY_DOWNGRADED", "replacement from reversed feedback requires review", f.Interaction, f.Key+":replacement_reversed"); err != nil {
			return err
		}
	}
	a.State = previous
	a.State.Score(s.Config)
	return nil
}

// Drain processes a bounded batch for a known principal/session. The API never accepts internal implicit evidence.
func (s *Store) Drain(ctx context.Context, p m.Principal, sessionID string) (int, error) {
	tx, err := s.begin(ctx, p, sessionID)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	// A queued correction must be processed before absence of feedback can be
	// interpreted as implicit acceptance for an earlier answer in this session.
	if err = lock(ctx, tx, "session:"+p.Tenant+":"+sessionID); err != nil {
		return 0, err
	}
	var pending bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_ingest_turns t JOIN memory_ingest_jobs j ON j.turn_id=t.id WHERE t.session_id=$1 AND j.processed_at IS NULL)`, sessionID).Scan(&pending); err != nil {
		return 0, err
	}
	if pending {
		return 0, nil
	}
	rows, err := tx.Query(ctx, `SELECT o.id,o.answer_id,o.interaction_id,o.session_id,a.group_id FROM memory_outbox o JOIN memory_answers a ON a.id=o.answer_id WHERE o.processed_at IS NULL AND o.available_at<=now() AND o.session_id=$1 ORDER BY o.available_at LIMIT 50`, sessionID)
	if err != nil {
		return 0, err
	}

	// job identifies a due implicit-feedback item and the resources needed to process it.
	type job struct {
		// id is the outbox UUID used for claiming and idempotent event keys.
		// answer is the answer-variant UUID receiving implicit evidence.
		// interaction is the original turn UUID whose feedback window elapsed.
		// session is the owner session UUID used for caps and authorization.
		// group is the semantic-group UUID used to acquire locks in stable order.
		id, answer, interaction, session, group string
	}
	jobs := []job{}
	for rows.Next() {
		var job job
		if err = rows.Scan(&job.id, &job.answer, &job.interaction, &job.session, &job.group); err != nil {
			rows.Close()
			return 0, err
		}
		jobs = append(jobs, job)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	groups := []string{}
	seen := map[string]bool{}
	for _, job := range jobs {
		if !seen[job.group] {
			seen[job.group] = true
			groups = append(groups, job.group)
		}
	}
	sort.Strings(groups)
	for _, group := range groups {
		if err = lock(ctx, tx, "group:"+group); err != nil {
			return 0, err
		}
	}
	processed := 0
	for _, job := range jobs {
		var claimed string
		e := tx.QueryRow(ctx, `SELECT id FROM memory_outbox WHERE id=$1 AND processed_at IS NULL FOR UPDATE SKIP LOCKED`, job.id).Scan(&claimed)
		if errors.Is(e, pgx.ErrNoRows) {
			continue
		}
		if e != nil {
			return 0, e
		}
		processed++
		a, e := answer(ctx, tx, job.answer, true)
		if e != nil {
			return 0, e
		}
		var exists, dependent bool
		e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memory_feedback WHERE interaction_id=$1),(cardinality(retrieved_memory_ids)>0 OR memory_influenced) FROM memory_interactions WHERE id=$1`, job.interaction).Scan(&exists, &dependent)
		if e != nil {
			return 0, e
		}
		if !exists {
			before := json.RawMessage(j(a.State))
			event, e := a.State.Apply(s.Config, m.Feedback{Type: "implicit", Session: job.session, Interaction: job.interaction}, time.Now().UTC(), dependent)
			if e != nil {
				return 0, e
			}
			if e = save(ctx, tx, p, &a, before, event, "feedback window elapsed; absence of correction is weak evidence", job.interaction, "implicit:"+job.id); e != nil {
				return 0, e
			}
			if event != "" {
				_, e = tx.Exec(ctx, `INSERT INTO memory_feedback(id,tenant_id,answer_id,interaction_id,kind,payload,idempotency_key,request_hash) VALUES($1,$2,$3,$4,'implicit',$5,$6,$7)`, uuid.NewString(), p.Tenant, a.ID, job.interaction, j(map[string]string{"session": job.session}), "implicit:"+job.id, "internal")
				if e != nil {
					return 0, e
				}
			}
		}
		_, e = tx.Exec(ctx, `UPDATE memory_outbox SET processed_at=now(),attempts=attempts+1 WHERE id=$1`, job.id)
		if e != nil {
			return 0, e
		}
	}
	return processed, tx.Commit(ctx)
}
func (s *Store) Replay(ctx context.Context, p m.Principal, sessionID, answerID string, at time.Time) (m.State, error) {
	tx, err := s.begin(ctx, p, sessionID)
	if err != nil {
		return m.State{}, err
	}
	defer tx.Rollback(ctx)
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT state FROM memory_events WHERE answer_id=$1 AND created_at<=$2 ORDER BY sequence DESC LIMIT 1`, answerID, at).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return m.State{}, m.ErrNotFound
	}
	var st m.State
	if err == nil {
		err = json.Unmarshal(raw, &st)
	}
	return st, err
}
func (s *Store) Worker(ctx context.Context, principals []m.Principal, onError func(error)) {
	ticker := time.NewTicker(time.Second * 5)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, p := range principals {
				if _, err := s.DrainUserPrompts(ctx, p); err != nil {
					onError(fmt.Errorf("user prompt recording: %w", err))
				}
				pendingSessions, err := s.PendingTurnSessions(ctx, p)
				if err != nil {
					onError(fmt.Errorf("pending turns: %w", err))
				} else {
					for _, id := range pendingSessions {
						if _, err = s.DrainIngest(ctx, p, id); err != nil {
							onError(fmt.Errorf("turn processing: %w", err))
						}
					}
				}
				sessions, err := s.SessionIDs(ctx, p)
				if err != nil {
					onError(err)
					continue
				}
				for _, id := range sessions {
					if _, err = s.Drain(ctx, p, id); err != nil {
						onError(fmt.Errorf("outbox processing: %w", err))
					}
				}
			}
		}
	}
}
func (s *Store) SessionIDs(ctx context.Context, p m.Principal) ([]string, error) {
	tx, err := s.begin(ctx, p, "")
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT DISTINCT session_id FROM memory_outbox WHERE processed_at IS NULL AND available_at<=now()`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
