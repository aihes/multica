ALTER TABLE autopilot
    ADD COLUMN notification_config JSONB NOT NULL DEFAULT '{}'::jsonb,
    ADD CONSTRAINT autopilot_notification_config_object
        CHECK (jsonb_typeof(notification_config) = 'object');
