-- Who acted (issue #96): actor_id is the user (NULL for the built-in
-- administrator and for automatic events), actor a snapshot of the name
-- ('' = automatic: engine, webhooks, schedules).
ALTER TABLE events ADD COLUMN actor_id INTEGER;
ALTER TABLE events ADD COLUMN actor TEXT NOT NULL DEFAULT '';
CREATE INDEX events_actor ON events(actor_id, actor);
