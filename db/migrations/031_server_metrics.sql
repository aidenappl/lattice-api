-- 031_server_metrics.sql
--
-- APL-925: stored server metrics, alert snoozes and worker update reports.
--
-- Metrics come from lattice-host's 15 s host_metrics, averaged in memory into
-- 1-minute rows; a rollup loop folds them into 5-minute and 1-hour rows. One
-- table per subject (host, VM, volume), one `resolution` column per table, so
-- rollup and retention are the same code for all three:
--   1m kept 30 days, 5m kept 180 days, 1h kept 2 years.
--
-- Additive and re-runnable: every statement is IF NOT EXISTS.

CREATE TABLE IF NOT EXISTS server_metrics (
    server_id             INT        NOT NULL,
    resolution            CHAR(2)    NOT NULL,
    bucket                DATETIME   NOT NULL,
    samples               INT        NOT NULL DEFAULT 0,
    cpu_run_pct           DOUBLE     NULL,
    cpu_hypervisor_pct    DOUBLE     NULL,
    cpu_parent_pct        DOUBLE     NULL,
    cpu_wait_ns           DOUBLE     NULL,
    mem_total_mb          BIGINT     NULL,
    mem_available_mb      DOUBLE     NULL,
    mem_committed_mb      DOUBLE     NULL,
    disk_read_iops        DOUBLE     NULL,
    disk_write_iops       DOUBLE     NULL,
    disk_read_bps         DOUBLE     NULL,
    disk_write_bps        DOUBLE     NULL,
    disk_latency_ms       DOUBLE     NULL,
    disk_latency_max_ms   DOUBLE     NULL,
    net_rx_bps            DOUBLE     NULL,
    net_tx_bps            DOUBLE     NULL,
    agent_cpu_pct         DOUBLE     NULL,
    agent_rss_mb          DOUBLE     NULL,
    PRIMARY KEY (server_id, resolution, bucket),
    KEY idx_server_metrics_bucket (resolution, bucket)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS server_vm_metrics (
    server_id         INT          NOT NULL,
    hv_id             VARCHAR(64)  NOT NULL,
    resolution        CHAR(2)      NOT NULL,
    bucket            DATETIME     NOT NULL,
    samples           INT          NOT NULL DEFAULT 0,
    name              VARCHAR(255) NULL,
    cpu_guest_pct     DOUBLE       NULL,
    mem_assigned_mb   DOUBLE       NULL,
    mem_demand_mb     DOUBLE       NULL,
    mem_pressure      DOUBLE       NULL,
    disk_read_bps     DOUBLE       NULL,
    disk_write_bps    DOUBLE       NULL,
    net_rx_bps        DOUBLE       NULL,
    net_tx_bps        DOUBLE       NULL,
    PRIMARY KEY (server_id, hv_id, resolution, bucket),
    KEY idx_server_vm_metrics_bucket (resolution, bucket)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Free space per volume; the disk-full forecast reads it.
CREATE TABLE IF NOT EXISTS server_volume_metrics (
    server_id    INT          NOT NULL,
    path         VARCHAR(255) NOT NULL,
    resolution   CHAR(2)      NOT NULL,
    bucket       DATETIME     NOT NULL,
    samples      INT          NOT NULL DEFAULT 0,
    total_bytes  BIGINT       NOT NULL DEFAULT 0,
    free_bytes   BIGINT       NOT NULL DEFAULT 0,
    PRIMARY KEY (server_id, path, resolution, bucket),
    KEY idx_server_volume_metrics_bucket (resolution, bucket)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- A snoozed alert: the evaluator does not emit `event` for the server until
-- `until`. server_id 0 never occurs; worker alerts snooze per worker_id.
CREATE TABLE IF NOT EXISTS server_alert_snoozes (
    id          INT           NOT NULL AUTO_INCREMENT,
    server_id   INT           NULL,
    worker_id   INT           NULL,
    event       VARCHAR(64)   NOT NULL,
    until       DATETIME      NOT NULL,
    reason      VARCHAR(512)  NULL,
    created_by  INT           NULL,
    created_at  DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id),
    UNIQUE KEY uq_server_alert_snoozes_server (server_id, event),
    UNIQUE KEY uq_server_alert_snoozes_worker (worker_id, event)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- lattice-runner's worker_updates carries when apt last upgraded.
ALTER TABLE server_update_status
    ADD COLUMN IF NOT EXISTS last_upgrade_at DATETIME NULL;
