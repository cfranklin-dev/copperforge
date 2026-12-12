-- Issue #161: 0059 started the wait of already-resolved tickets at their
-- last update, so the first auto-close pass would have closed every ticket
-- resolved more than a week ago at once. Clear it instead: the auto-close
-- loop gives resolved tickets without a time a full week from its next run.
UPDATE tickets SET resolved_at = NULL WHERE status = 'resolved';
