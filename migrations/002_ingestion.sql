-- Receipts are associated with an ingested turn internally rather than supplied by callers.
ALTER TABLE memory_retrieval_logs ADD COLUMN prompt_fingerprint text;
CREATE INDEX memory_retrieval_session_prompt ON memory_retrieval_logs(tenant_id,user_id,agent_id,session_id,prompt_fingerprint,created_at DESC);
CREATE INDEX memory_interactions_session_order ON memory_interactions(tenant_id,user_id,agent_id,session_id,created_at DESC,id DESC);

ALTER TABLE memory_interactions ALTER COLUMN created_at SET DEFAULT clock_timestamp();
ALTER TABLE memory_retrieval_logs ALTER COLUMN created_at SET DEFAULT clock_timestamp();

ALTER TABLE memory_interactions ADD COLUMN memory_influenced boolean NOT NULL DEFAULT false;
