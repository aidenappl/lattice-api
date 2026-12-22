-- 034_server_operations.sql
--
-- APL-931: server patch and licence-rearm operations. A row is a plan
-- (status planned, 15 minutes) and then the run it becomes, with its step
-- log. Additive and re-runnable; inert until a session admin plans one.

CREATE TABLE IF NOT EXISTS server_operations (
    id                 INT           NOT NULL AUTO_INCREMENT,
    plan_id            CHAR(36)      NOT NULL,
    kind               VARCHAR(16)   NOT NULL,
    server_id          INT           NOT NULL,
    rolling_id         CHAR(36)      NULL,
    rolling_index      INT           NULL,
    status             VARCHAR(32)   NOT NULL DEFAULT 'planned',
    step               VARCHAR(32)   NULL,
    steps              JSON          NULL,
    plan               JSON          NOT NULL,
    report             JSON          NULL,
    error              VARCHAR(1024) NULL,
    job_id             VARCHAR(64)   NULL,
    ack_unmanaged_vms  TINYINT(1)    NOT NULL DEFAULT 0,
    created_by_user_id INT           NULL,
    expires_at         DATETIME      NOT NULL,
    started_at         DATETIME      NULL,
    finished_at        DATETIME      NULL,
    updated_at         DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    created_at         DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_server_operations_plan (plan_id),
    KEY idx_server_operations_server (server_id, status),
    KEY idx_server_operations_status (status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- APL-930 follow-up: why a VM was destroyed (DELETE /admin/vms/{id}?reason=).
ALTER TABLE vms ADD COLUMN IF NOT EXISTS destroy_reason VARCHAR(512) NULL;
