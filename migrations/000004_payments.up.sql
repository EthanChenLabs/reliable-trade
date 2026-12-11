-- 支付、退款与渠道回调。payment_no / refund_no 全局唯一（回调无 JWT，靠编号反查租户，见 ADR 0001）

CREATE TABLE payments (
    id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id       BIGINT UNSIGNED NOT NULL,
    payment_no      VARCHAR(32)     NOT NULL,
    order_id        BIGINT UNSIGNED NOT NULL,
    channel         VARCHAR(32)     NOT NULL DEFAULT 'MOCK',
    channel_txn_id  VARCHAR(64)     NULL COMMENT '渠道流水号，发起时为空',
    amount          BIGINT          NOT NULL COMMENT '分',
    currency        CHAR(3)         NOT NULL DEFAULT 'CNY',
    status          VARCHAR(32)     NOT NULL DEFAULT 'PENDING' COMMENT 'PENDING / SUCCEEDED / FAILED / CLOSED / REFUNDED',
    version         INT UNSIGNED    NOT NULL DEFAULT 0,
    succeeded_at    DATETIME(3)     NULL,
    created_at      DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at      DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uk_payments_payment_no (payment_no),
    UNIQUE KEY uk_payments_channel_txn (channel, channel_txn_id),
    KEY idx_payments_tenant_order (tenant_id, order_id),
    -- 系统任务专用跨租户索引（支付过期扫描），见 ADR 0001“系统任务例外”
    KEY idx_payments_status_created (status, created_at),
    CONSTRAINT chk_payments_amount CHECK (amount > 0)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '支付单';

CREATE TABLE refunds (
    id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id        BIGINT UNSIGNED NOT NULL,
    refund_no        VARCHAR(32)     NOT NULL,
    idempotency_key  VARCHAR(64)     NOT NULL,
    payment_id       BIGINT UNSIGNED NOT NULL,
    order_id         BIGINT UNSIGNED NOT NULL,
    amount           BIGINT          NOT NULL COMMENT '分，MVP = 支付金额',
    reason           VARCHAR(32)     NOT NULL COMMENT 'USER_REQUEST / LATE_PAYMENT',
    status           VARCHAR(32)     NOT NULL DEFAULT 'PENDING' COMMENT 'PENDING / SUCCEEDED / FAILED',
    version          INT UNSIGNED    NOT NULL DEFAULT 0,
    created_at       DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at       DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uk_refunds_refund_no (refund_no),
    UNIQUE KEY uk_refunds_tenant_idem (tenant_id, idempotency_key),
    KEY idx_refunds_tenant_payment (tenant_id, payment_id),
    CONSTRAINT chk_refunds_amount CHECK (amount > 0)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '退款单';

CREATE TABLE payment_callbacks (
    id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    channel         VARCHAR(32)     NOT NULL,
    channel_txn_id  VARCHAR(64)     NOT NULL,
    kind            VARCHAR(16)     NOT NULL COMMENT 'PAYMENT / REFUND',
    ref_no          VARCHAR(32)     NOT NULL COMMENT 'payment_no 或 refund_no',
    tenant_id       BIGINT UNSIGNED NULL COMMENT '按 ref_no 反查后回填',
    payload         JSON            NOT NULL COMMENT '原始报文',
    result          VARCHAR(16)     NOT NULL COMMENT 'APPLIED / DUPLICATE / REJECTED',
    received_at     DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    created_at      DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at      DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uk_callbacks_channel_txn_kind (channel, channel_txn_id, kind),
    KEY idx_callbacks_ref_no (ref_no)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '支付渠道回调（无租户上下文入口）';
