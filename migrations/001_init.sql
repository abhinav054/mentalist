CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE embedding_models (
 id text PRIMARY KEY, version text NOT NULL, dimensions integer NOT NULL CHECK(dimensions BETWEEN 1 AND 2000), configuration jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE memory_sessions (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, user_id text NOT NULL, agent_id text NOT NULL,
 conversation_id text NOT NULL, metadata jsonb NOT NULL DEFAULT '{}', created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE memory_interactions (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, user_id text NOT NULL, agent_id text NOT NULL,
 session_id uuid NOT NULL REFERENCES memory_sessions(id), conversation_id text NOT NULL,
 prompt text NOT NULL, response text NOT NULL, prompt_embedding vector NOT NULL, response_embedding vector NOT NULL,
 model_id text NOT NULL REFERENCES embedding_models(id), llm_model text NOT NULL,
 context jsonb NOT NULL, retrieved_memory_ids uuid[] NOT NULL DEFAULT '{}', tool_calls jsonb NOT NULL DEFAULT '[]',
 idempotency_key text NOT NULL, request_hash text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(tenant_id,idempotency_key)
);
CREATE TABLE memory_groups (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, user_id text NOT NULL, agent_id text NOT NULL,
 scope text NOT NULL CHECK(scope IN ('session','user','agent','project','workspace','organization')),
 scope_key text NOT NULL, representative_prompt text NOT NULL, embedding vector NOT NULL,
 model_id text NOT NULL REFERENCES embedding_models(id), semantic_key text NOT NULL,
 interaction_count bigint NOT NULL DEFAULT 0, created_at timestamptz NOT NULL DEFAULT now(),
 accessed_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(tenant_id,scope,scope_key,model_id,semantic_key)
);
CREATE TABLE memory_group_interactions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant_id text NOT NULL, group_id uuid NOT NULL REFERENCES memory_groups(id),
 interaction_id uuid NOT NULL REFERENCES memory_interactions(id), UNIQUE(group_id,interaction_id)
);
CREATE TABLE memory_answers (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, group_id uuid NOT NULL REFERENCES memory_groups(id),
 answer text NOT NULL, embedding vector NOT NULL, model_id text NOT NULL REFERENCES embedding_models(id),
 state jsonb NOT NULL CHECK(jsonb_typeof(state)='object')
 CHECK(state->>'status' IN ('provisional','active','reinforced','disputed','downgraded','superseded'))
 CHECK((state->>'confidence')::float8 BETWEEN 0 AND 1)
 CHECK((state->>'positive_evidence')::float8 >= 0 AND (state->>'negative_evidence')::float8 >= 0),
 superseding_answer_id uuid GENERATED ALWAYS AS (NULLIF(state->>'superseding_answer_id','')::uuid) STORED REFERENCES memory_answers(id) DEFERRABLE INITIALLY DEFERRED,
 version bigint NOT NULL DEFAULT 1, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE memory_answer_evidence (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant_id text NOT NULL, answer_id uuid NOT NULL REFERENCES memory_answers(id),
 interaction_id uuid NOT NULL REFERENCES memory_interactions(id), kind text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(answer_id,interaction_id,kind)
);
CREATE TABLE memory_feedback (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, answer_id uuid NOT NULL REFERENCES memory_answers(id),
 interaction_id uuid NOT NULL REFERENCES memory_interactions(id), kind text NOT NULL, payload jsonb NOT NULL,
 idempotency_key text NOT NULL, request_hash text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(tenant_id,idempotency_key)
);
CREATE TABLE memory_events (
 sequence bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, id uuid NOT NULL UNIQUE, tenant_id text NOT NULL,
 answer_id uuid NOT NULL REFERENCES memory_answers(id), interaction_id uuid REFERENCES memory_interactions(id),
 event_type text NOT NULL, reason text NOT NULL, previous_state jsonb, state jsonb NOT NULL,
 idempotency_key text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(tenant_id,idempotency_key)
);
CREATE TABLE memory_retrieval_logs (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, user_id text NOT NULL, agent_id text NOT NULL,
 session_id uuid NOT NULL REFERENCES memory_sessions(id), results jsonb NOT NULL,
 idempotency_key text NOT NULL, request_hash text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(tenant_id,idempotency_key)
);
CREATE TABLE memory_outbox (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, answer_id uuid NOT NULL REFERENCES memory_answers(id),
 interaction_id uuid NOT NULL REFERENCES memory_interactions(id), session_id uuid NOT NULL REFERENCES memory_sessions(id),
 available_at timestamptz NOT NULL, processed_at timestamptz, attempts integer NOT NULL DEFAULT 0, last_error text,
 UNIQUE(interaction_id)
);
CREATE INDEX memory_outbox_pending ON memory_outbox(available_at) WHERE processed_at IS NULL;
CREATE INDEX memory_groups_filter ON memory_groups(tenant_id,scope,scope_key,model_id);
CREATE INDEX memory_interactions_filter ON memory_interactions(tenant_id,user_id,agent_id,session_id,created_at);
CREATE INDEX memory_answers_group ON memory_answers(tenant_id,group_id);
CREATE INDEX memory_events_answer ON memory_events(tenant_id,answer_id,sequence);
CREATE INDEX memory_feedback_target ON memory_feedback(tenant_id,interaction_id);
CREATE INDEX memory_evidence_answer ON memory_answer_evidence(tenant_id,answer_id);
-- A dimension-specific HNSW expression index is installed for each configured model at startup.
CREATE FUNCTION memory_immutable() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 RAISE EXCEPTION 'immutable memory ledger: %', TG_TABLE_NAME; END $$;
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['memory_interactions','memory_feedback','memory_events','memory_answer_evidence','memory_group_interactions','memory_retrieval_logs'] LOOP
 EXECUTE format('CREATE TRIGGER immutable_record BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION memory_immutable()',t);
 END LOOP;
END $$;
CREATE FUNCTION memory_tenant() RETURNS text LANGUAGE sql STABLE AS $$ SELECT current_setting('memory.tenant',true) $$;
CREATE FUNCTION memory_granted(s text,k text) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT COALESCE((current_setting('memory.grants',true)::jsonb -> s) ? k,false)
$$;
DO $$ DECLARE t text; BEGIN
 FOREACH t IN ARRAY ARRAY['memory_sessions','memory_interactions','memory_groups','memory_group_interactions','memory_answers','memory_answer_evidence','memory_feedback','memory_events','memory_retrieval_logs','memory_outbox'] LOOP
 EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY',t);
 EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY',t);
 END LOOP;
END $$;
CREATE POLICY sessions_access ON memory_sessions USING(tenant_id=memory_tenant() AND user_id=current_setting('memory.user',true) AND agent_id=current_setting('memory.agent',true));
CREATE POLICY interactions_access ON memory_interactions USING(tenant_id=memory_tenant() AND user_id=current_setting('memory.user',true) AND agent_id=current_setting('memory.agent',true));
CREATE POLICY groups_access ON memory_groups USING(tenant_id=memory_tenant() AND memory_granted(scope,scope_key) AND (scope<>'session' OR EXISTS(SELECT 1 FROM memory_sessions s WHERE s.id::text=scope_key)));
CREATE POLICY answers_access ON memory_answers USING(tenant_id=memory_tenant() AND EXISTS(SELECT 1 FROM memory_groups g WHERE g.id=group_id));
CREATE POLICY mapping_access ON memory_group_interactions USING(tenant_id=memory_tenant() AND EXISTS(SELECT 1 FROM memory_groups g WHERE g.id=group_id));
CREATE POLICY evidence_access ON memory_answer_evidence USING(tenant_id=memory_tenant() AND EXISTS(SELECT 1 FROM memory_answers a WHERE a.id=answer_id));
CREATE POLICY feedback_access ON memory_feedback USING(tenant_id=memory_tenant() AND EXISTS(SELECT 1 FROM memory_answers a WHERE a.id=answer_id) AND EXISTS(SELECT 1 FROM memory_interactions i WHERE i.id=interaction_id));
CREATE POLICY events_access ON memory_events USING(tenant_id=memory_tenant() AND EXISTS(SELECT 1 FROM memory_answers a WHERE a.id=answer_id));
CREATE POLICY logs_access ON memory_retrieval_logs USING(tenant_id=memory_tenant() AND user_id=current_setting('memory.user',true) AND agent_id=current_setting('memory.agent',true));
CREATE POLICY outbox_access ON memory_outbox USING(tenant_id=memory_tenant() AND EXISTS(SELECT 1 FROM memory_interactions i WHERE i.id=interaction_id));
