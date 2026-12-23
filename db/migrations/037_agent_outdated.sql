-- 037_agent_outdated.sql
--
-- APL-1024: when a server's lattice-host agent was first seen behind the
-- latest lattice-host release (NULL while current or unknown). After 7 days
-- the alert evaluator emits server.agent.outdated. Agent updates and image
-- builds are server_operations rows (kind agent_update, image_build), which
-- need no schema change. Additive and re-runnable.

ALTER TABLE servers ADD COLUMN IF NOT EXISTS agent_outdated_since DATETIME NULL;
