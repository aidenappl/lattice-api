-- 040_vm_origin.sql
--
-- APL-1369: a VM is either one Lattice built (created, the default, every
-- VM before this) or an existing Hyper-V VM Lattice adopted by writing its
-- lattice-vm:<id> marker (adopted). Adopted VMs can be started, stopped and
-- released, never resized, retried or destroyed (409, error_code 4115
-- vm_adopted).
--
-- server_vms_observed keeps each VM's guest IPs (KVP) and NIC MACs when the
-- host reports them (host_capacity vms[].ips / .macs, newer lattice-host;
-- NULL otherwise): adopt matches a worker by IP and takes the MAC from them.
-- Additive and re-runnable.

ALTER TABLE vms ADD COLUMN IF NOT EXISTS origin ENUM('created','adopted') NOT NULL DEFAULT 'created';
ALTER TABLE server_vms_observed ADD COLUMN IF NOT EXISTS ips JSON NULL;
ALTER TABLE server_vms_observed ADD COLUMN IF NOT EXISTS macs JSON NULL;
