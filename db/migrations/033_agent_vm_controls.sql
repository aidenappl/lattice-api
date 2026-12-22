-- 033_agent_vm_controls.sql
--
-- APL-929: agent (API token) controls for VM provisioning. Additive and
-- re-runnable. Agent provisioning stays off until a session admin turns the
-- global switch on (settings vm.agent_provisioning_enabled, default off).

CREATE TABLE IF NOT EXISTS api_token_vm_quotas (
    token_id         INT         NOT NULL,
    max_vms          INT         NOT NULL DEFAULT 1,
    max_vcpu         INT         NOT NULL DEFAULT 2,
    max_ram_mb       INT         NOT NULL DEFAULT 4096,
    max_disk_gb      INT         NOT NULL DEFAULT 40,
    allowed_images   JSON        NULL,
    allow_overcommit TINYINT(1)  NOT NULL DEFAULT 0,
    updated_by       INT         NULL,
    updated_at       DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    created_at       DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (token_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Create attempts per token, for the 3/hour rate limit (denied ones count).
CREATE TABLE IF NOT EXISTS vm_agent_attempts (
    id         BIGINT   NOT NULL AUTO_INCREMENT,
    token_id   INT      NOT NULL,
    at         DATETIME NOT NULL,
    PRIMARY KEY (id),
    KEY idx_vm_agent_attempts (token_id, at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

ALTER TABLE vms ADD COLUMN IF NOT EXISTS failed_at DATETIME NULL;
ALTER TABLE servers ADD COLUMN IF NOT EXISTS agent_provisioning_enabled TINYINT(1) NOT NULL DEFAULT 1;
