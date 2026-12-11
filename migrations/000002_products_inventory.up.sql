-- 商品、库存与库存预占。库存守恒：available + reserved + 已确认扣减 = 入库总量（对账校验）

CREATE TABLE products (
    id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id     BIGINT UNSIGNED NOT NULL,
    sku           VARCHAR(64)     NOT NULL,
    name          VARCHAR(255)    NOT NULL,
    price_amount  BIGINT          NOT NULL COMMENT '最小货币单位（分）',
    currency      CHAR(3)         NOT NULL DEFAULT 'CNY',
    status        VARCHAR(32)     NOT NULL DEFAULT 'ON_SALE' COMMENT 'ON_SALE / OFF_SALE',
    version       INT UNSIGNED    NOT NULL DEFAULT 0,
    created_at    DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at    DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uk_products_tenant_sku (tenant_id, sku),
    KEY idx_products_tenant_status (tenant_id, status),
    CONSTRAINT chk_products_price CHECK (price_amount >= 0)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '商品';

CREATE TABLE inventories (
    id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id   BIGINT UNSIGNED NOT NULL,
    product_id  BIGINT UNSIGNED NOT NULL,
    available   INT             NOT NULL DEFAULT 0 COMMENT '可售',
    reserved    INT             NOT NULL DEFAULT 0 COMMENT '已预占',
    version     INT UNSIGNED    NOT NULL DEFAULT 0,
    created_at  DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at  DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uk_inventories_tenant_product (tenant_id, product_id),
    CONSTRAINT chk_inventories_available CHECK (available >= 0),
    CONSTRAINT chk_inventories_reserved CHECK (reserved >= 0)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '库存';

CREATE TABLE inventory_reservations (
    id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    tenant_id      BIGINT UNSIGNED NOT NULL,
    order_item_id  BIGINT UNSIGNED NOT NULL,
    order_id       BIGINT UNSIGNED NOT NULL,
    product_id     BIGINT UNSIGNED NOT NULL,
    quantity       INT             NOT NULL,
    status         VARCHAR(32)     NOT NULL DEFAULT 'RESERVED' COMMENT 'RESERVED / CONFIRMED / RELEASED / RESTOCKED',
    version        INT UNSIGNED    NOT NULL DEFAULT 0,
    created_at     DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    updated_at     DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY uk_reservations_tenant_item (tenant_id, order_item_id),
    KEY idx_reservations_tenant_order (tenant_id, order_id),
    KEY idx_reservations_tenant_product_status (tenant_id, product_id, status),
    CONSTRAINT chk_reservations_quantity CHECK (quantity > 0)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_0900_ai_ci COMMENT = '库存预占';
