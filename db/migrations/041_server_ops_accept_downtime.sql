-- 041_server_ops_accept_downtime.sql
--
-- APL-1388: a patch or rearm plan made with accept_stateful_downtime lets
-- what stays on the server (stacks that won't move, managed databases) go
-- down with it instead of blocking. The flag is stored when the plan is
-- made, so a run can't add it without planning again (a run must pass the
-- same value). Additive and re-runnable.

ALTER TABLE server_operations ADD COLUMN IF NOT EXISTS accept_stateful_downtime TINYINT(1) NOT NULL DEFAULT 0;
