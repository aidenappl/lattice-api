-- 030_servers.sql
--
-- APL-923 (APL-921 phase 1): Servers — physical hosts (Hyper-V on Windows
-- Server first) that run the read-only lattice-host agent. A server enrols with
-- a single-use join token and then streams inventory, health, updates and
-- capacity over /ws/host. Nothing here touches existing tables except the
-- nullable workers.server_id, so the feature is inert until a host enrols.
--
-- Re-runnable: every statement is IF NOT EXISTS.

CREATE TABLE IF NOT EXISTS servers (
    id                   INT          NOT NULL AUTO_INCREMENT,
    name                 VARCHAR(255) NOT NULL,
    hostname             VARCHAR(255) NOT NULL,
    os_family            VARCHAR(32)  NULL,
    os_version           VARCHAR(128) NULL,
    build                VARCHAR(64)  NULL,
    ubr                  INT          NULL,
    edition              VARCHAR(128) NULL,
    hypervisor           VARCHAR(32)  NULL,
    agent_version        VARCHAR(64)  NULL,
    capabilities         JSON         NULL,
    writable_modules     JSON         NULL,
    status               VARCHAR(16)  NOT NULL DEFAULT 'offline',
    last_seen_at         DATETIME     NULL,
    cpu_overcommit_ratio DECIMAL(5,2) NOT NULL DEFAULT 4.00,
    ram_reserve_mb       INT          NOT NULL DEFAULT 6144,
    vm_storage_path      VARCHAR(512) NULL,
    vm_vswitch           VARCHAR(255) NULL,
    maintenance_until    DATETIME     NULL,
    active               TINYINT(1)   NOT NULL DEFAULT 1,
    updated_at           DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    created_at           DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    KEY idx_servers_active (active)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- A host's long-lived credential, SHA-256 at rest. Revoked on server delete.
CREATE TABLE IF NOT EXISTS host_tokens (
    id           INT         NOT NULL AUTO_INCREMENT,
    server_id    INT         NOT NULL,
    token_hash   CHAR(64)    NOT NULL,
    active       TINYINT(1)  NOT NULL DEFAULT 1,
    last_used_at DATETIME    NULL,
    revoked_at   DATETIME    NULL,
    created_at   DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_host_tokens_hash (token_hash),
    KEY idx_host_tokens_server (server_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Single-use enrolment tokens (30 min), SHA-256 at rest, minted by a
-- session-authenticated admin. used_at/server_id record the consume.
CREATE TABLE IF NOT EXISTS host_join_tokens (
    id         INT       NOT NULL AUTO_INCREMENT,
    token_hash CHAR(64)  NOT NULL,
    created_by INT       NULL,
    expires_at DATETIME  NOT NULL,
    used_at    DATETIME  NULL,
    server_id  INT       NULL,
    created_at DATETIME  NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_host_join_tokens_hash (token_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Latest host_inventory, whole.
CREATE TABLE IF NOT EXISTS server_inventory (
    server_id    INT      NOT NULL,
    data         JSON     NOT NULL,
    collected_at DATETIME NOT NULL,
    PRIMARY KEY (server_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Latest result per health check key.
CREATE TABLE IF NOT EXISTS server_health_checks (
    server_id   INT          NOT NULL,
    check_key   VARCHAR(64)  NOT NULL,
    status      VARCHAR(16)  NOT NULL,
    summary     VARCHAR(1024) NULL,
    evidence    JSON         NULL,
    observed_at DATETIME     NOT NULL,
    PRIMARY KEY (server_id, check_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Updates, pending and history, for a server (Windows Update) or a worker
-- (apt, from lattice-runner later). Exactly one of server_id / worker_id.
CREATE TABLE IF NOT EXISTS server_updates (
    id              BIGINT        NOT NULL AUTO_INCREMENT,
    server_id       INT           NULL,
    worker_id       INT           NULL,
    source          VARCHAR(32)   NOT NULL,
    update_id       VARCHAR(128)  NOT NULL,
    title           VARCHAR(1024) NULL,
    classification  VARCHAR(128)  NULL,
    severity        VARCHAR(64)   NULL,
    size_bytes      BIGINT        NULL,
    released_at     DATETIME      NULL,
    reboot_required TINYINT(1)    NOT NULL DEFAULT 0,
    state           VARCHAR(16)   NOT NULL,
    hresult         VARCHAR(32)   NULL,
    installed_at    DATETIME      NULL,
    first_seen_at   DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    KEY idx_server_updates_server (server_id, state),
    KEY idx_server_updates_worker (worker_id, state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Latest update check per server or worker.
CREATE TABLE IF NOT EXISTS server_update_status (
    id                   INT           NOT NULL AUTO_INCREMENT,
    server_id            INT           NULL,
    worker_id            INT           NULL,
    checked_at           DATETIME      NULL,
    check_ok             TINYINT(1)    NOT NULL DEFAULT 0,
    check_error          VARCHAR(1024) NULL,
    reboot_pending       TINYINT(1)    NOT NULL DEFAULT 0,
    reboot_pending_since DATETIME      NULL,
    reboot_reasons       JSON          NULL,
    licence              JSON          NULL,
    defender             JSON          NULL,
    updated_at           DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_server_update_status_server (server_id),
    UNIQUE KEY uq_server_update_status_worker (worker_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Latest host_capacity, whole.
CREATE TABLE IF NOT EXISTS server_capacity (
    server_id    INT      NOT NULL,
    data         JSON     NOT NULL,
    collected_at DATETIME NOT NULL,
    PRIMARY KEY (server_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- VMs the host reported in its last host_capacity. Replaced wholesale per
-- report. managed = Notes carried "lattice-vm:<id>".
CREATE TABLE IF NOT EXISTS server_vms_observed (
    server_id     INT          NOT NULL,
    hv_id         VARCHAR(64)  NOT NULL,
    name          VARCHAR(255) NOT NULL,
    state         VARCHAR(32)  NULL,
    vcpus         INT          NOT NULL DEFAULT 0,
    startup_mb    BIGINT       NOT NULL DEFAULT 0,
    assigned_mb   BIGINT       NOT NULL DEFAULT 0,
    lattice_vm_id INT          NULL,
    managed       TINYINT(1)   NOT NULL DEFAULT 0,
    observed_at   DATETIME     NOT NULL,
    PRIMARY KEY (server_id, hv_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- A worker running as a VM on a server (phase 3 fills it in).
ALTER TABLE workers
    ADD COLUMN IF NOT EXISTS server_id INT NULL;
