-- 032_vms.sql
--
-- APL-930: Lattice-created VMs on servers. A VM is planned (vm_plans, 10
-- minutes), created from its plan, built by lattice-host (vm_create) and
-- becomes a worker when its runner first registers with the worker token
-- minted for it. Additive and re-runnable; inert until someone plans a VM.

CREATE TABLE IF NOT EXISTS vms (
    id                  INT           NOT NULL AUTO_INCREMENT,
    server_id           INT           NOT NULL,
    worker_id           INT           NULL,
    worker_token_id     INT           NULL,
    name                VARCHAR(63)   NOT NULL,
    image               VARCHAR(128)  NOT NULL,
    vcpu                INT           NOT NULL,
    ram_mb              INT           NOT NULL,
    disk_gb             INT           NOT NULL,
    mac                 CHAR(17)      NOT NULL,
    ip                  VARCHAR(45)   NULL,
    unifi_reservation   VARCHAR(64)   NULL,
    hv_id               VARCHAR(64)   NULL,
    status              VARCHAR(16)   NOT NULL DEFAULT 'pending',
    step                VARCHAR(32)   NULL,
    steps               JSON          NULL,
    job_id              VARCHAR(64)   NULL,
    attempt             INT           NOT NULL DEFAULT 1,
    error               VARCHAR(1024) NULL,
    drift               VARCHAR(255)  NULL,
    console_tail        MEDIUMTEXT    NULL,
    pending_spec        JSON          NULL,
    created_by_user_id  INT           NULL,
    created_by_token_id INT           NULL,
    agent_session       VARCHAR(128)  NULL,
    reason              VARCHAR(512)  NULL,
    ref                 VARCHAR(255)  NULL,
    plan_id             CHAR(36)      NOT NULL,
    provisioning_at     DATETIME      NULL,
    online_at           DATETIME      NULL,
    destroyed_at        DATETIME      NULL,
    updated_at          DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    created_at          DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_vms_plan (plan_id),
    UNIQUE KEY uq_vms_mac (mac),
    KEY idx_vms_server (server_id, status),
    KEY idx_vms_worker (worker_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS vm_plans (
    plan_id             CHAR(36)     NOT NULL,
    spec_hash           CHAR(64)     NOT NULL,
    spec                JSON         NOT NULL,
    server_id           INT          NOT NULL,
    fit                 VARCHAR(16)  NOT NULL,
    created_by_user_id  INT          NULL,
    created_by_token_id INT          NULL,
    expires_at          DATETIME     NOT NULL,
    created_at          DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (plan_id),
    KEY idx_vm_plans_expires (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
