package store

import (
	"context"
	"fmt"
	m "github.com/abhinav054/mentalist/internal/memory"
	"testing"
	"time"
)

func BenchmarkPostgresRetrieval(b *testing.B) {
	s, owner := testStore(b)
	ctx := context.Background()
	p := m.Principal{Tenant: "benchmark", User: "user", Agent: "agent"}
	state := j(m.NewState(s.Config, time.Now().UTC()))
	_, err := owner.Exec(ctx, `INSERT INTO memory_groups(id,tenant_id,user_id,agent_id,scope,scope_key,representative_prompt,embedding,model_id,semantic_key) SELECT gen_random_uuid(),'benchmark','user','agent','user','user','benchmark prompt',ARRAY[sin(i::float8*1.13),cos(i::float8*2.17),sin(i::float8*3.19)]::vector,'test-v1','key-'||i FROM generate_series(1,5000) i`)
	if err != nil {
		b.Fatal(err)
	}
	_, err = owner.Exec(ctx, `INSERT INTO memory_answers(id,tenant_id,group_id,answer,embedding,model_id,state) SELECT gen_random_uuid(),tenant_id,id,'benchmark answer',embedding,model_id,$1::jsonb FROM memory_groups`, state)
	if err != nil {
		b.Fatal(err)
	}
	if _, err = owner.Exec(ctx, `ANALYZE memory_groups; ANALYZE memory_answers`); err != nil {
		b.Fatal(err)
	}
	query := `SELECT id FROM memory_groups WHERE model_id='test-v1' ORDER BY embedding::vector(3) <=> '[1,0,0]'::vector LIMIT 10`
	get := func(exact bool) ([]string, error) {
		tx, e := s.begin(ctx, p, "")
		if e != nil {
			return nil, e
		}
		defer tx.Rollback(ctx)
		if exact {
			if _, e = tx.Exec(ctx, `SET LOCAL enable_indexscan=off; SET LOCAL enable_bitmapscan=off`); e != nil {
				return nil, e
			}
		}
		rows, e := tx.Query(ctx, query)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		ids := []string{}
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return nil, e
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}
	exact, err := get(true)
	if err != nil {
		b.Fatal(err)
	}
	ann, err := get(false)
	if err != nil {
		b.Fatal(err)
	}
	set := map[string]bool{}
	for _, id := range exact {
		set[id] = true
	}
	hits := 0
	for _, id := range ann {
		if set[id] {
			hits++
		}
	}
	recall := float64(hits) / 10
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err = s.Retrieve(ctx, p, m.Request{Key: fmt.Sprintf("benchmark-%d", i), Session: "59fcf1bc-d7bd-4fc0-bdf6-e04a63d2b12a", Conversation: "benchmark", Prompt: "benchmark prompt", K: 10})
		if err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	b.ReportMetric(recall, "recall@10")
	var used int64
	err = owner.QueryRow(ctx, `SELECT pg_total_relation_size('memory_groups')`).Scan(&used)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(used), "group_storage_bytes")
}
