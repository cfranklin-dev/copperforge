-- Per-agent opt-out of the implicit base prompt (issue #44).
-- With skip_base_prompt set, the agent's system prompt is sent on its own
-- instead of filling the "Additional requirements" section of the built-in
-- base prompt (issue #40). Runs snapshot the flag like the other agent
-- settings.
ALTER TABLE agents ADD COLUMN skip_base_prompt INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN skip_base_prompt INTEGER NOT NULL DEFAULT 0;
