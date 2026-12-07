DELETE FROM heartbeat WHERE agent_id = '_superagent';
DELETE FROM agents WHERE id = '_superagent';
-- Kept so this file also runs with foreign keys off; under enforcement
-- the agent delete above already cascades.
DELETE FROM threads WHERE id = '8198f7a6-6791-4cb4-8a32-f4834a775a05';
