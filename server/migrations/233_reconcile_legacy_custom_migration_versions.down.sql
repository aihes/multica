-- Deliberately keep the official upstream columns on rollback. They may have
-- been created by upstream migrations 224-226 or by this compatibility repair,
-- and later upstream code depends on them.
SELECT 1;
