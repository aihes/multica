ALTER TABLE autopilot
    DROP CONSTRAINT IF EXISTS autopilot_notification_config_object,
    DROP COLUMN IF EXISTS notification_config;
