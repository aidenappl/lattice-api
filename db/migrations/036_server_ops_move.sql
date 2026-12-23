-- 036_server_ops_move.sql
--
-- APL-931 follow-up: a patch or rearm run started with move_stateless moves
-- the stateless stacks off the server's workers before maintenance. The flag
-- is stored on the operation so a queued server of a rolling run keeps it.
-- Additive and re-runnable.

ALTER TABLE server_operations ADD COLUMN IF NOT EXISTS move_stateless TINYINT(1) NOT NULL DEFAULT 0;
