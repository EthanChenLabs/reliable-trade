-- 订单、订单明细与状态迁移日志。状态机见 docs/architecture/state-machines.md

CREATE TABLE orders (
    id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id        BIGINT UNSIGNED NOT NULL,
    order_no         VARCHAR(32)     NOT NULL,
    idempotency_key  VARCHAR(64)     NOT NULL,
    user_id          BIGINT UNSIGNED NOT NULL,
    status           VARCHAR(32)     NOT NULL COMMENT 'PENDING_PAYMENT / PAID / CANCELLED / CLOSED / REFUNDING / REFUNDED',
    total_amount     BIGINT          NOT NULL COMMENT '分',
    currency         CHAR(3)         NOT NULL DEFAULT 'CNY',
    version          INT UNSIGNED    NOT NULL DEFAULT 0,
    expires_at       DATETIME(3)     NOT NULL COMMENT '支付截止',
    paid_at          DATETIME(3)     NULL,
    created_at       DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at       DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uk_orders_tenant_order_no (tenant_id, order_no),
    UNIQUE KEY uk_orders_tenant_idem (tenant_id, idempotency_key),
    KEY idx_orders_tenant_user_created (tenant_id, user_id, created_at),
    -- 系统任务专用跨租户索引（超时关闭扫描），见 ADR 0001“系统任务例外”
    KEY idx_orders_status_expires (status, expires_at),
    CONSTRAINT chk_orders_total CHECK (total_amount >= 0)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '订单';

CREATE TABLE order_items (
    id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id    BIGINT UNSIGNED NOT NULL,
    order_id     BIGINT UNSIGNED NOT NULL,
    product_id   BIGINT UNSIGNED NOT NULL,
    sku          VARCHAR(64)     NOT NULL COMMENT '下单时快照',
    unit_price   BIGINT          NOT NULL COMMENT '下单时快照（分）',
    quantity     INT             NOT NULL,
    line_amount  BIGINT          NOT NULL,
    created_at   DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at   DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY idx_order_items_tenant_order (tenant_id, order_id),
    CONSTRAINT chk_order_items_quantity CHECK (quantity > 0),
    CONSTRAINT chk_order_items_amount CHECK (line_amount = unit_price * quantity)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '订单明细';

CREATE TABLE order_status_logs (
    id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id    BIGINT UNSIGNED NOT NULL,
    order_id     BIGINT UNSIGNED NOT NULL,
    from_status  VARCHAR(32)     NULL COMMENT '创建时为空',
    to_status    VARCHAR(32)     NOT NULL,
    event        VARCHAR(64)     NOT NULL COMMENT 'CREATE / PAY_SUCCEEDED / CANCEL / TIMEOUT ...',
    operator     VARCHAR(64)     NOT NULL COMMENT 'user:123 / system:closer',
    request_id   VARCHAR(64)     NULL,
    created_at   DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at   DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY idx_order_status_logs_tenant_order (tenant_id, order_id, created_at)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '订单状态迁移日志';
