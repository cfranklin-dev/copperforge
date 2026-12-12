-- Issue #165: agent steps with dev node tools may run commands in throwaway
-- test containers on the project's dev node, when the project opts in.
ALTER TABLE project_deployments ADD COLUMN test_containers INTEGER NOT NULL DEFAULT 0;
