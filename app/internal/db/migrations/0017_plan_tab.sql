-- Issue #64: the project Plan tab. Plan conversations ('plan') belong to the
-- project's Plan tab and are kept off the chat page ('chat'). plan_form is
-- the JSON of the latest form the planning agent asked the person to fill
-- in ('' = none); it is rendered by server templates, never as model HTML.
ALTER TABLE chats ADD COLUMN kind TEXT NOT NULL DEFAULT 'chat';
ALTER TABLE chats ADD COLUMN plan_form TEXT NOT NULL DEFAULT '';
CREATE INDEX chats_project_kind ON chats(project_id, kind, updated_at);
