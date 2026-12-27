-- Immutable submitted turns are acknowledged before inference begins.
CREATE TABLE memory_ingest_turns (
 sequence bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
 id uuid PRIMARY KEY, tenant_id text NOT NULL, user_id text NOT NULL, agent_id text NOT NULL,
 session_id uuid NOT NULL REFERENCES memory_sessions(id),
 idempotency_key text NOT NULL, request_hash text NOT NULL,
 submitted jsonb NOT NULL, payload jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 UNIQUE(tenant_id,idempotency_key)
);
CREATE TABLE memory_ingest_jobs (
 turn_id uuid PRIMARY KEY REFERENCES memory_ingest_turns(id),
 tenant_id text NOT NULL, processed_at timestamptz,
 attempts integer NOT NULL DEFAULT 0, last_error text
);
CREATE INDEX memory_ingest_turns_session ON memory_ingest_turns(tenant_id,user_id,agent_id,session_id,sequence);
CREATE INDEX memory_ingest_jobs_pending ON memory_ingest_jobs(turn_id) WHERE processed_at IS NULL;
CREATE TRIGGER immutable_record BEFORE UPDATE OR DELETE ON memory_ingest_turns FOR EACH ROW EXECUTE FUNCTION memory_immutable();
ALTER TABLE memory_ingest_turns ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory_ingest_turns FORCE ROW LEVEL SECURITY;
CREATE POLICY ingest_turns_access ON memory_ingest_turns USING (
 tenant_id=memory_tenant() AND user_id=current_setting('memory.user',true) AND agent_id=current_setting('memory.agent',true)
 AND EXISTS(SELECT 1 FROM memory_sessions s WHERE s.id=session_id)
);
ALTER TABLE memory_ingest_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE memory_ingest_jobs FORCE ROW LEVEL SECURITY;
CREATE POLICY ingest_jobs_access ON memory_ingest_jobs USING (
 tenant_id=memory_tenant() AND EXISTS(SELECT 1 FROM memory_ingest_turns t WHERE t.id=turn_id)
);
