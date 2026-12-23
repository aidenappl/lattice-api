-- 038_vm_token_rotation.sql
--
-- APL-930 follow-up: after a VM's runner joins on its seed-ISO token,
-- lattice-api rotates it to a fresh worker token (token_rotate) and revokes
-- the seed once the runner reconnects on the new one. token_rotation is the
-- state (pending, rotated, unsupported, failed), token_rotated_at when the
-- seed was revoked, rotated_token_id the minted worker_tokens row. Additive
-- and re-runnable.

ALTER TABLE vms ADD COLUMN IF NOT EXISTS token_rotation VARCHAR(16) NULL;
ALTER TABLE vms ADD COLUMN IF NOT EXISTS token_rotated_at DATETIME NULL;
ALTER TABLE vms ADD COLUMN IF NOT EXISTS rotated_token_id INT NULL;
