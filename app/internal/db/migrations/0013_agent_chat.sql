-- Direct chat with agents (issue #37).
-- An agent with chat_enabled is offered on the chat page next to the
-- claude.ai models, for any project (or none). A chat with an agent replies
-- with the agent's model, effort, output cap and system prompt. Deleting an
-- agent keeps its chats; they fall back to the plain model.
ALTER TABLE agents ADD COLUMN chat_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chats ADD COLUMN agent_id INTEGER REFERENCES agents(id) ON DELETE SET NULL; -- NULL = a claude.ai model
ALTER TABLE chat_messages ADD COLUMN agent TEXT NOT NULL DEFAULT '';                    -- name of the agent that wrote an assistant message
