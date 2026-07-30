ALTER TABLE chat_session
ADD COLUMN IF NOT EXISTS skill_bundle_fingerprint TEXT;

ALTER TABLE agent_task_queue
ADD COLUMN IF NOT EXISTS skill_bundle_fingerprint TEXT;
