package store

import (
	"context"
	"errors"
	m "github.com/abhinav054/mentalist/internal/memory"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Reembed creates version-isolated projections. Raw historical embeddings remain immutable.
// Run as a background CLI job for each authorized principal. It is restartable and bounded by one group per transaction.
func (s *Store) Reembed(ctx context.Context, p m.Principal, old string) error {
	tx, err := s.begin(ctx, p, "")
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, "SELECT id FROM memory_sessions ORDER BY id")
	if err != nil {
		tx.Rollback(ctx)
		return err
	}
	sessions := []string{""}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			tx.Rollback(ctx)
			return err
		}
		sessions = append(sessions, id)
	}
	err = rows.Err()
	rows.Close()
	tx.Rollback(ctx)
	if err != nil {
		return err
	}
	for _, session := range sessions {
		if err = s.reembedSession(ctx, p, session, old); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) reembedSession(ctx context.Context, p m.Principal, session, old string) error {
	if old == s.Embed.ModelVersion() {
		return errors.New("old and new model versions must differ")
	}
	for {
		tx, err := s.begin(ctx, p, session)
		if err != nil {
			return err
		}
		var id, prompt, scope, key, semantic, user, agent string
		err = tx.QueryRow(ctx, `SELECT g.id,g.representative_prompt,g.scope,g.scope_key,g.semantic_key,g.user_id,g.agent_id FROM memory_groups g WHERE g.model_id=$1 AND NOT EXISTS(SELECT 1 FROM memory_groups n WHERE n.model_id=$2 AND n.tenant_id=g.tenant_id AND n.scope=g.scope AND n.scope_key=g.scope_key AND n.semantic_key=g.semantic_key) ORDER BY g.id LIMIT 1`, old, s.Embed.ModelVersion()).Scan(&id, &prompt, &scope, &key, &semantic, &user, &agent)
		if errors.Is(err, pgx.ErrNoRows) {
			tx.Rollback(ctx)
			return nil
		}
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err = lock(ctx, tx, p.Tenant+":reembed:"+id+":"+s.Embed.ModelVersion()); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err = lock(ctx, tx, "group:"+id); err != nil {
			tx.Rollback(ctx)
			return err
		}
		v, err := s.embed(ctx, prompt)
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		newID := uuid.NewString()
		tag, err := tx.Exec(ctx, `INSERT INTO memory_groups(id,tenant_id,user_id,agent_id,scope,scope_key,representative_prompt,embedding,model_id,semantic_key,interaction_count) SELECT $1,tenant_id,user_id,agent_id,scope,scope_key,representative_prompt,$2::vector,$3,semantic_key,interaction_count FROM memory_groups WHERE id=$4 ON CONFLICT(tenant_id,scope,scope_key,model_id,semantic_key) DO NOTHING`, newID, vector(v), s.Embed.ModelVersion(), id)
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		if tag.RowsAffected() == 0 {
			tx.Rollback(ctx)
			continue
		}
		rows, err := tx.Query(ctx, `SELECT id FROM memory_answers WHERE group_id=$1 ORDER BY id`, id)
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		ids := []string{}
		for rows.Next() {
			var aid string
			if err = rows.Scan(&aid); err != nil {
				rows.Close()
				tx.Rollback(ctx)
				return err
			}
			ids = append(ids, aid)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		mapping := map[string]string{}
		for _, aid := range ids {
			mapping[aid] = uuid.NewString()
		}
		for _, aid := range ids {
			a, err := answer(ctx, tx, aid, true)
			if err != nil {
				tx.Rollback(ctx)
				return err
			}
			av, err := s.embed(ctx, a.Text)
			if err != nil {
				tx.Rollback(ctx)
				return err
			}
			a.ID = mapping[aid]
			a.GroupID = newID
			a.Model = s.Embed.ModelVersion()
			if replacement, ok := mapping[a.State.SupersededBy]; ok {
				a.State.SupersededBy = replacement
			}
			_, err = tx.Exec(ctx, `INSERT INTO memory_answers(id,tenant_id,group_id,answer,embedding,model_id,state) VALUES($1,$2,$3,$4,$5::vector,$6,$7)`, a.ID, p.Tenant, newID, a.Text, vector(av), a.Model, j(a.State))
			if err == nil {
				err = save(ctx, tx, p, &a, nil, "MEMORY_CREATED", "re-embedded projection; provenance answer "+aid, "", "reembed:"+a.ID)
			}
			if err == nil {
				_, err = tx.Exec(ctx, `INSERT INTO memory_answer_evidence(tenant_id,answer_id,interaction_id,kind) SELECT tenant_id,$1,interaction_id,kind FROM memory_answer_evidence WHERE answer_id=$2 ON CONFLICT DO NOTHING`, a.ID, aid)
			}
			if err != nil {
				tx.Rollback(ctx)
				return err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO memory_group_interactions(tenant_id,group_id,interaction_id) SELECT tenant_id,$1,interaction_id FROM memory_group_interactions WHERE group_id=$2 ON CONFLICT DO NOTHING`, newID, id)
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err = tx.Commit(ctx); err != nil {
			return err
		}
	}
}
