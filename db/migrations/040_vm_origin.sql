-- 040_vm_origin.sql
--
-- APL-1369: a VM is either one Lattice built (created, the default, every
-- VM before this) or an existing Hyper-V VM Lattice adopted by writing its
-- lattice-vm:<id> marker (adopted). Adopted VMs can be started, stopped and
-- released, never resized or destroyed (409, error_code 4115 vm_adopted).
-- Additive and re-runnable.

ALTER TABLE vms ADD COLUMN IF NOT EXISTS origin ENUM('created','adopted') NOT NULL DEFAULT 'created';
