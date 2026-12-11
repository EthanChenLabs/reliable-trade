-- 幂等键请求指纹：同一 Idempotency-Key 携带不同请求体时返回 422，而不是静默返回第一次的订单。
-- Expand 型变更（只加列、带默认值），旧版本代码不受影响。
ALTER TABLE orders
    ADD COLUMN request_hash CHAR(64) NOT NULL DEFAULT '' COMMENT '下单请求体的 SHA-256（规范化后）' AFTER idempotency_key;
