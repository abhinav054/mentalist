-- Task identity is independent of semantic answer groups and immutable turns.
CREATE TABLE memory_tasks (
 id uuid PRIMARY KEY, tenant_id text NOT NULL, user_id text NOT NULL, agent_id text NOT NULL,
 session_id uuid NOT NULL REFERENCES memory_sessions(id),
 model_id text NOT NULL REFERENCES embedding_models(id),
 prompt text NOT NULL, last_prompt text NOT NULL, embedding vector,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX memory_tasks_session ON memory_tasks(tenant_id,user_id,agent_id,session_id,model_id,updated_at DESC);
CREATE TABLE memory_task_turns (
 interaction_id uuid PRIMARY KEY REFERENCES memory_interactions(id),
 task_id uuid NOT NULL REFERENCES memory_tasks(id),
 tenant_id text NOT NULL,
 relation text NOT NULL CHECK(relation IN ('same_task','new_task')),
 confidence double precision NOT NULL CHECK(confidence >= 0 AND confidence <= 1),
 reason text NOT NULL
);
CREATE INDEX memory_task_turns_task ON memory_task_turns(task_id,interaction_id);
CREATE TRIGGER immutable_record BEFORE UPDATE OR DELETE ON memory_task_turns FOR EACH ROW EXECUTE FUNCTION memory_immutable();

-- Preserve receipt IDs already issued to clients. Models without historical
-- prompt vectors are embedded lazily when their task is next selected.
INSERT INTO memory_tasks(id,tenant_id,user_id,agent_id,session_id,model_id,prompt,last_prompt,embedding,created_at,updated_at)
 SELECT DISTINCT ON (l.results->>'task_id') (l.results->>'task_id')::uuid,l.tenant_id,l.user_id,l.agent_id,l.session_id,
 l.results->>'task_model',COALESCE(l.results->>'task_prompt',''),COALESCE(l.results->>'task_message',''),NULL,
 l.created_at,l.created_at
 FROM memory_retrieval_logs l JOIN embedding_models e ON e.id=l.results->>'task_model'
 WHERE l.results->>'task_id' IS NOT NULL
 ORDER BY l.results->>'task_id',l.created_at DESC,l.id DESC;

-- Historical turns without an established task get conservative independent
-- identities. Do not rewrite the immutable interaction ledger to guess links.
INSERT INTO memory_tasks(id,tenant_id,user_id,agent_id,session_id,model_id,prompt,last_prompt,embedding,created_at,updated_at)
 SELECT id,tenant_id,user_id,agent_id,session_id,model_id,prompt,prompt,prompt_embedding,created_at,created_at
 FROM memory_interactions ON CONFLICT(id) DO NOTHING;
INSERT INTO memory_task_turns(interaction_id,task_id,tenant_id,relation,confidence,reason)
 SELECT i.id,COALESCE((SELECT t.id FROM memory_retrieval_logs l JOIN memory_tasks t ON t.id=(l.results->>'task_id')::uuid
 WHERE l.session_id=i.session_id AND l.tenant_id=i.tenant_id AND l.user_id=i.user_id AND l.agent_id=i.agent_id
 AND t.model_id=i.model_id AND l.created_at<=i.created_at AND l.results->>'task_message'=i.prompt
 ORDER BY l.created_at DESC,l.id DESC LIMIT 1),i.id),i.tenant_id,'new_task',1,'legacy task identity'
 FROM memory_interactions i;

-- Remove unused fallback identities when a historical receipt established a link.
DELETE FROM memory_tasks t WHERE EXISTS(SELECT 1 FROM memory_interactions i WHERE i.id=t.id)
 AND NOT EXISTS(SELECT 1 FROM memory_task_turns tt WHERE tt.task_id=t.id)
 AND NOT EXISTS(SELECT 1 FROM memory_retrieval_logs l WHERE l.results->>'task_id'=t.id::text);

ALTER TABLE memory_tasks ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory_tasks FORCE ROW LEVEL SECURITY;
CREATE POLICY tasks_access ON memory_tasks USING (
 tenant_id=memory_tenant() AND user_id=current_setting('memory.user',true) AND agent_id=current_setting('memory.agent',true)
 AND EXISTS(SELECT 1 FROM memory_sessions s WHERE s.id=session_id)
);
ALTER TABLE memory_task_turns ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory_task_turns FORCE ROW LEVEL SECURITY;
CREATE POLICY task_turns_access ON memory_task_turns USING (
 tenant_id=memory_tenant() AND EXISTS(
 SELECT 1 FROM memory_tasks t JOIN memory_interactions i ON i.session_id=t.session_id AND i.model_id=t.model_id
 WHERE t.id=task_id AND i.id=interaction_id AND i.tenant_id=t.tenant_id AND i.user_id=t.user_id AND i.agent_id=t.agent_id)
);
