-- 兼容已有 PENDING 退款，迁移后即可领取。PROCESSING 使用同一时间列记录领取到期时间。
ALTER TABLE refunds
    ADD COLUMN attempts TINYINT UNSIGNED NOT NULL DEFAULT 0,
    ADD COLUMN next_attempt_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    ADD KEY idx_refunds_status_due (status, next_attempt_at);
