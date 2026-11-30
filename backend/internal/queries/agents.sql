-- name: GetAgents :many
-- The navigation list: user-created agents in creation order, system
-- rows (the "_" prefix) excluded. Clients render the seeded entries
-- from their own constants. Detail and membership reads never use
-- this filter.
SELECT id, name, icon
FROM agents
WHERE substr(id, 1, 1) != '_'
ORDER BY created_at ASC, id ASC;
