-- Retrieval receipts durably queue user prompts; workers copy them into this
-- immutable ledger independently of whether the bot ever produces a response.
CREATE TABLE memory_user_prompts (
 retrieval_id uuid PRIMARY KEY REFERENCES memory_retrieval_logs(id),
 tenant_id text NOT NULL, user_id text NOT NULL, agent_id text NOT NULL,
 session_id uuid NOT NULL REFERENCES memory_sessions(id), task_id uuid NOT NULL,
 prompt text NOT NULL, context jsonb NOT NULL DEFAULT '{}',
 created_at timestamptz NOT NULL,
 recorded_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX memory_user_prompts_session ON memory_user_prompts(tenant_id,user_id,agent_id,session_id,created_at DESC);
CREATE TRIGGER immutable_record BEFORE UPDATE OR DELETE ON memory_user_prompts FOR EACH ROW EXECUTE FUNCTION memory_immutable();
ALTER TABLE memory_user_prompts ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory_user_prompts FORCE ROW LEVEL SECURITY;
CREATE POLICY user_prompts_access ON memory_user_prompts USING (
 tenant_id=memory_tenant() AND user_id=current_setting('memory.user',true) AND agent_id=current_setting('memory.agent',true)
 AND EXISTS(SELECT 1 FROM memory_sessions s WHERE s.id=session_id)
);
