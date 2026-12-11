-- 对账扫描用索引（Expand 型变更：只加索引，旧版本代码不受影响）。
-- orders：对账按租户 + 创建时间窗口键集分页；payment_callbacks：按结果 + 接收时间扫描被拒回调。
ALTER TABLE orders ADD KEY idx_orders_tenant_created (tenant_id, created_at);
ALTER TABLE payment_callbacks ADD KEY idx_callbacks_result_received (result, received_at);
