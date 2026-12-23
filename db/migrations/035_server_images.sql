-- 035_server_images.sql
--
-- APL-1017: the golden images each host reported in its last host_capacity
-- (images[]), replaced on every report. Additive and re-runnable; empty
-- until a host reports images.

CREATE TABLE IF NOT EXISTS server_images (
    server_id   INT          NOT NULL,
    name        VARCHAR(128) NOT NULL,
    version     VARCHAR(64)  NOT NULL,
    os          VARCHAR(64)  NULL,
    path        VARCHAR(512) NULL,
    sha256      CHAR(64)     NULL,
    size_bytes  BIGINT       NOT NULL DEFAULT 0,
    built_at    DATETIME     NULL,
    observed_at DATETIME     NOT NULL,
    PRIMARY KEY (server_id, name, version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
