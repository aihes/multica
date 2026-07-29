-- KnowFlow deployments before the upstream media-ingest release used
-- migration versions 224-226 for a private Lark delivery queue. The upstream
-- project later assigned the same versions to these columns. Existing
-- databases therefore report 224-226 as applied even though the official
-- columns are absent. Reconcile those databases after all upstream migrations.
--
-- Fresh databases already have all three columns, so this migration is a no-op.
ALTER TABLE agent_task_queue
    ADD COLUMN IF NOT EXISTS session_rollout_missing BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE chat_message
    ADD COLUMN IF NOT EXISTS channel_media_pending_until TIMESTAMPTZ;

ALTER TABLE chat_message
    ADD COLUMN IF NOT EXISTS channel_ingested BOOLEAN NOT NULL DEFAULT FALSE;
