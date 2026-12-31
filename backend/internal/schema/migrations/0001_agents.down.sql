DROP VIEW IF EXISTS agent_effective_tools;
DROP INDEX IF EXISTS idx_tool_audit_agent;
DROP INDEX IF EXISTS idx_tool_audit_occurred;
DROP TABLE IF EXISTS tool_audit_events;
DROP INDEX IF EXISTS idx_agent_mcp_preferences_server;
DROP TABLE IF EXISTS agent_mcp_preferences;
DROP TABLE IF EXISTS agent_disabled_tools;
DROP INDEX IF EXISTS idx_tools_server_id;
DROP TABLE IF EXISTS tools;
DROP TABLE IF EXISTS mcp_servers;
-- Task conversations go while every table they reference still
-- exists: the header first (its thread pointer is a deferred FK), then
-- the task-owned threads, then the tables themselves.
DELETE FROM subagent_task_tool_invocations;
DELETE FROM subagent_task_runs;
DELETE FROM subagent_tasks;
DELETE FROM threads WHERE task_id IS NOT NULL;
DROP TABLE IF EXISTS subagent_task_inbox;
DROP TABLE IF EXISTS subagent_task_tool_invocations;
DROP TABLE IF EXISTS subagent_task_runs;
DROP TABLE IF EXISTS subagent_tasks;
DROP TABLE IF EXISTS subagents;
DROP TABLE IF EXISTS threads;
DROP TABLE IF EXISTS agents;
