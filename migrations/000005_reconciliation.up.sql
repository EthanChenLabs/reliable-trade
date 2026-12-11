-- 对账运行记录与问题清单

CREATE TABLE reconciliation_runs (
    id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id     BIGINT UNSIGNED NULL COMMENT '为空 = 全租户',
    window_start  DATETIME(3)     NOT NULL,
    window_end    DATETIME(3)     NOT NULL,
    status        VARCHAR(32)     NOT NULL DEFAULT 'RUNNING' COMMENT 'RUNNING / DONE / FAILED',
    issue_count   INT             NOT NULL DEFAULT 0,
    created_at    DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at    DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY idx_recon_runs_created (created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '对账运行';

CREATE TABLE reconciliation_issues (
    id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    run_id      BIGINT UNSIGNED NOT NULL,
    tenant_id   BIGINT UNSIGNED NOT NULL,
    type        VARCHAR(32)     NOT NULL COMMENT 'LATE_PAYMENT / AMOUNT_MISMATCH / STOCK_DRIFT ...',
    ref_no      VARCHAR(32)     NOT NULL,
    detail      JSON            NULL,
    status      VARCHAR(16)     NOT NULL DEFAULT 'OPEN' COMMENT 'OPEN / RESOLVED',
    created_at  DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at  DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY idx_recon_issues_run (run_id),
    KEY idx_recon_issues_tenant_status (tenant_id, status)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '对账问题';
