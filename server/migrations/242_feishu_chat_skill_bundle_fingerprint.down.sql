ALTER TABLE agent_task_queue
DROP COLUMN IF EXISTS skill_bundle_fingerprint;

ALTER TABLE chat_session
DROP COLUMN IF EXISTS skill_bundle_fingerprint;
