-- Issue #161: a resolved ticket waits for its submitter to confirm the fix;
-- resolved_at is when it became resolved, so unanswered tickets close after
-- a week. Tickets already resolved count from their last update.
ALTER TABLE tickets ADD COLUMN resolved_at TIMESTAMP;
UPDATE tickets SET resolved_at = updated_at WHERE status = 'resolved';
