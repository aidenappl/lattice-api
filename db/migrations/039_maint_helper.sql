-- 039_maint_helper.sql
--
-- APL-931: how windows.* maintenance can run on a host, from host_capacity.
-- maint_helper is not_needed (the agent is elevated), present (the
-- LatticeHostMaint SYSTEM helper task is installed) or missing (patch and
-- rearm runs are blocked: run lattice-host service install-helper);
-- maint_helper_version is the release of the helper's protected copy. NULL
-- while unknown (an agent older than v0.0.15). Additive and re-runnable.

ALTER TABLE servers ADD COLUMN IF NOT EXISTS maint_helper VARCHAR(16) NULL;
ALTER TABLE servers ADD COLUMN IF NOT EXISTS maint_helper_version VARCHAR(32) NULL;
